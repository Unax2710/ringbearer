package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for n, c := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(c))
	}
	zw.Close()
	return b.Bytes()
}

func tarGzOf(t *testing.T, files map[string]string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for n, c := range files {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(c)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(c))
	}
	tw.Close()
	gz.Close()
	return b.Bytes()
}

func TestExtractBinary(t *testing.T) {
	files := map[string]string{"README.md": "readme", binaryName(): "new binary", "LICENSE": "mit"}
	for name, data := range map[string][]byte{"a.zip": zipOf(t, files), "a.tar.gz": tarGzOf(t, files)} {
		bin, err := extractBinary(name, data)
		if err != nil || string(bin) != "new binary" {
			t.Errorf("%s: %q, %v", name, bin, err)
		}
	}
	if _, err := extractBinary("a.zip", zipOf(t, map[string]string{"README.md": "x"})); err == nil {
		t.Error("an archive without the binary must fail")
	}
	empty := map[string]string{binaryName(): ""}
	for name, data := range map[string][]byte{"a.zip": zipOf(t, empty), "a.tar.gz": tarGzOf(t, empty)} {
		if _, err := extractBinary(name, data); err == nil {
			t.Errorf("%s: an empty binary must fail", name)
		}
	}
}

// newBinary is the content of the released binary: the test binary itself, which runs as ringbearer
// with RINGBEARER_TEST_MAIN=1 and reports RINGBEARER_TEST_VERSION to `version`.
func newBinary(t *testing.T) string {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RINGBEARER_TEST_MAIN", "1")
	t.Setenv("RINGBEARER_TEST_VERSION", "9.9.9")
	return string(b)
}

// fakeReleases serves a GitHub-like release API for tag v9.9.9 (also as latest) with the native archive.
func fakeReleases(t *testing.T, sums func(name string, archive []byte) string) (downloads *atomic.Int32) {
	files := map[string]string{binaryName(): newBinary(t)}
	name := assetName("9.9.9")
	archive := tarGzOf(t, files)
	if runtime.GOOS == "windows" {
		archive = zipOf(t, files)
	}
	downloads = &atomic.Int32{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest", "/tags/v9.9.9":
			fmt.Fprintf(w, `{"tag_name":"v9.9.9","assets":[{"name":%q,"browser_download_url":%q},{"name":"checksums.txt","browser_download_url":%q}]}`,
				name, srv.URL+"/dl/"+name, srv.URL+"/dl/checksums.txt")
		case "/dl/" + name:
			downloads.Add(1)
			w.Write(archive)
		case "/dl/checksums.txt":
			fmt.Fprint(w, sums(name, archive))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := releasesURL
	releasesURL = srv.URL
	t.Cleanup(func() { releasesURL = old })
	return downloads
}

func goodSums(name string, archive []byte) string {
	s := sha256.Sum256(archive)
	return "0000  other.zip\n" + hex.EncodeToString(s[:]) + "  " + name + "\n"
}

func fakeExe(t *testing.T) string {
	exe := filepath.Join(t.TempDir(), binaryName())
	if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestUpdateDownloadsNewExe(t *testing.T) {
	fakeReleases(t, goodSums)
	want := newBinary(t)
	for _, tag := range []string{"", "v9.9.9"} {
		exe := fakeExe(t)
		ver, newExe, err := downloadUpdate(exe, tag)
		if err != nil || ver != "9.9.9" || filepath.Dir(newExe) != filepath.Dir(exe) {
			t.Fatalf("tag %q: %q, %q, %v", tag, ver, newExe, err)
		}
		if b, _ := os.ReadFile(newExe); string(b) != want {
			t.Errorf("%s is not the new binary (%d bytes)", newExe, len(b))
		}
		if b, _ := os.ReadFile(exe); string(b) != "old binary" {
			t.Error("the exe itself is only replaced by updateCmd")
		}
	}
}

func TestUpdateBadChecksum(t *testing.T) {
	for _, sums := range []func(string, []byte) string{
		func(name string, _ []byte) string { return strings.Repeat("ab", 32) + "  " + name + "\n" },
		func(string, []byte) string { return "0000  other.zip\n" },
	} {
		fakeReleases(t, sums)
		exe := fakeExe(t)
		if _, _, err := downloadUpdate(exe, ""); err == nil {
			t.Fatal("a bad or missing checksum must abort")
		}
		entries, _ := os.ReadDir(filepath.Dir(exe))
		if b, _ := os.ReadFile(exe); string(b) != "old binary" || len(entries) != 1 {
			t.Errorf("exe changed to %q or extra files left (%d entries)", b, len(entries))
		}
	}
}

// Before the first stable release, GitHub's /releases/latest is a 404: the error must point at -tag.
func TestUpdateNoStableRelease(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	old := releasesURL
	releasesURL = srv.URL
	t.Cleanup(func() { releasesURL = old })
	if _, _, err := downloadUpdate(fakeExe(t), ""); err == nil || !strings.Contains(err.Error(), "no stable release yet; use -tag") {
		t.Errorf("latest: %v", err)
	}
	if _, _, err := downloadUpdate(fakeExe(t), "v1.0.0"); err == nil || strings.Contains(err.Error(), "stable") {
		t.Errorf("-tag: %v", err)
	}
}

func TestUpdateAlreadyCurrent(t *testing.T) {
	downloads := fakeReleases(t, goodSums)
	old := version
	version = "9.9.9"
	defer func() { version = old }()
	exe := fakeExe(t)
	ver, newExe, err := downloadUpdate(exe, "")
	if err != nil || ver != "9.9.9" || newExe != "" || downloads.Load() != 0 {
		t.Errorf("got %q, %q, %v, %d downloads; want nothing done", ver, newExe, err, downloads.Load())
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Errorf("exe changed to %q", b)
	}
}

// Without -tag, a latest release older than this binary (a newer pre-release, say) is not installed; with -tag it is.
func TestUpdateLatestNotNewer(t *testing.T) {
	downloads := fakeReleases(t, goodSums)
	old := version
	version = "10.0.0-rc1"
	defer func() { version = old }()
	exe := fakeExe(t)
	if _, newExe, err := downloadUpdate(exe, ""); err != nil || newExe != "" || downloads.Load() != 0 {
		t.Fatalf("latest 9.9.9 over 10.0.0-rc1: %q, %v, %d downloads", newExe, err, downloads.Load())
	}
	if _, newExe, err := downloadUpdate(exe, "v9.9.9"); err != nil || newExe == "" {
		t.Errorf("-tag v9.9.9: %q, %v; want it downloaded", newExe, err)
	}
}

func TestSwapInKeepsOld(t *testing.T) {
	exe := fakeExe(t)
	newExe := exe + ".new"
	if err := os.WriteFile(newExe, []byte("new binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(oldExe(exe), []byte("older backup"), 0o755) // replaced, not kept
	if err := swapIn(exe, newExe); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{exe: "new binary", oldExe(exe): "old binary"} {
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s: %q, want %q", p, b, want)
		}
	}
	if _, err := os.Stat(newExe); !os.IsNotExist(err) {
		t.Errorf("%s left behind: %v", newExe, err)
	}

	// No backup possible (here: no current binary): the update stops, and the existing backup stays.
	os.Remove(exe)
	os.WriteFile(newExe, []byte("newer binary"), 0o755)
	if err := swapIn(exe, newExe); err == nil {
		t.Fatal("no error without a binary to keep")
	}
	if b, _ := os.ReadFile(oldExe(exe)); string(b) != "old binary" {
		t.Errorf("backup changed to %q", b)
	}
}

// The restarted relay must answer with the new version; otherwise the error says where to look and how to go back.
func TestCheckRestarted(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close() // nothing answers there
	relay := strings.TrimPrefix(guardedRelay(t, newGuard(defaultAddr, nil, "")), "http://")
	exe, dir := fakeExe(t), t.TempDir()
	logs := filepath.Join(dir, "logs")
	reg := func(addr string) []string {
		return []string{exe, "run", "--supervise", "-addr", addr, "-config", filepath.Join(dir, "relay.json"), "-logs", logs}
	}
	if err := checkRestarted(exe, reg(relay), version, 5*time.Second); err != nil {
		t.Errorf("the relay answers with version %s: %v", version, err)
	}
	for addr, seen := range map[string]string{closed: "nothing answers", relay: fmt.Sprintf("version %q", version)} {
		err := checkRestarted(exe, reg(addr), "9.9.9", 600*time.Millisecond)
		if err == nil {
			t.Fatalf("%s: no error", addr)
		}
		for _, want := range []string{addr, seen, "watch.log", logs, oldExe(exe)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error lacks %q: %v", want, err)
			}
		}
	}
}

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.2.0", "1.1.9", true}, {"1.10.0", "1.9.0", true}, {"1.2.0", "1.2.0", false}, {"1.1.0", "1.2.0", false},
		{"1.2.0", "1.2.0-rc1", true}, {"1.2.0-rc1", "1.2.0", false}, {"1.2.0-rc2", "1.2.0-rc1", true},
		{"1.2.0-rc.10", "1.2.0-rc.9", true}, {"1.2.0-rc.1", "1.2.0-rc", true}, {"1.2.0-beta", "1.2.0-1", true},
		{"v1.2.0", "1.1.0", true}, {"1.2.0", "dev", true}, {"dev", "1.2.0", false},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
