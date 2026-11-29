package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// releasesURL is a variable so that tests can point it at a local server.
var releasesURL = "https://api.github.com/repos/Unax2710/ringbearer/releases"

var updateClient = &http.Client{Timeout: 5 * time.Minute}

func updateCmd(args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	tag := fs.String("tag", "", "release tag to install, e.g. v0.2.0 (pre-releases allowed); default: the latest stable release")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: ringbearer update [-tag vX.Y.Z]")
		return 2
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe) // replace the real file, not a symlink to it
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer update:", err)
		return 1
	}
	ver, err := updateExe(exe, *tag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer update:", err, "(nothing was changed)")
		return 1
	}
	reg, _, ok := autostartStatus()
	ours := ok && len(reg) > 0 && sameFile(reg[0], exe)
	if ver == "" {
		fmt.Printf("this binary is already version %s: it was not replaced.\n", version)
		if ours {
			// The binary may have been replaced without a restart (a failed one, or by hand).
			fmt.Println("If the autostart still runs an older version, restart it with `ringbearer install` and the registered flags (`ringbearer status` shows them).")
		}
		return 0
	}
	fmt.Printf("replaced %s: version %s -> %s.\n", exe, version, ver)
	switch {
	case !ok || len(reg) == 0:
		fmt.Println("no autostart installed: nothing restarted. Restart your own `ringbearer run` to use the new version.")
	case !ours:
		fmt.Printf("the autostart runs %s, not this file: not restarted.\n", reg[0])
	default:
		if err := restartAutostart(reg); err != nil {
			fmt.Fprintln(os.Stderr, "ringbearer update: the new version is in place but the restart failed:", err)
			return 1
		}
		fmt.Println("restarted the autostart on the new version; check it with `ringbearer status`.")
		if _, o, err := parseArgs(reg[1:]); err == nil {
			warnTokenEnv(o)
		}
	}
	return 0
}

func sameFile(a, b string) bool {
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// updateExe replaces exe with the release binary for this OS and architecture, after checking its sha256.
// It returns the new version, or "" if that version is already the running one.
func updateExe(exe, tag string) (string, error) {
	u := releasesURL + "/latest"
	if tag != "" {
		u = releasesURL + "/tags/" + url.PathEscape(tag)
	}
	raw, err := fetch(u)
	if err != nil {
		return "", err
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &rel); err != nil {
		return "", fmt.Errorf("%s: %w", u, err)
	}
	ver := strings.TrimPrefix(rel.TagName, "v") // goreleaser's version, as in -X main.version
	if ver == version {
		return "", nil
	}
	name := assetName(ver)
	urls := map[string]string{}
	for _, a := range rel.Assets {
		urls[a.Name] = a.URL
	}
	for _, k := range []string{name, "checksums.txt"} {
		if urls[k] == "" {
			return "", fmt.Errorf("release %s has no %s", rel.TagName, k)
		}
		// Plain http only when the API itself is (tests).
		if !strings.HasPrefix(urls[k], "https://") && strings.HasPrefix(releasesURL, "https://") {
			return "", fmt.Errorf("%s: not an https URL", urls[k])
		}
	}
	archive, err := fetch(urls[name])
	if err != nil {
		return "", err
	}
	sums, err := fetch(urls["checksums.txt"])
	if err != nil {
		return "", err
	}
	if err := checkSum(sums, name, archive); err != nil {
		return "", err
	}
	bin, err := extractBinary(name, archive)
	if err != nil {
		return "", err
	}
	return ver, replaceExe(exe, bin, ver)
}

// assetName is goreleaser's archive name (.goreleaser.yaml).
func assetName(ver string) string {
	ext := "tar.gz"
	if runtime.GOOS == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("ringbearer_%s_%s_%s.%s", ver, runtime.GOOS, runtime.GOARCH, ext)
}

func fetch(u string) ([]byte, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ringbearer/"+version) // the GitHub API refuses requests without one
	resp, err := updateClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s: not found (no such release, or the repository is private)", u)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", u, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 256<<20))
}

// checkSum verifies data against its line in a goreleaser checksums.txt ("<sha256>  <file name>").
func checkSum(sums []byte, name string, data []byte) error {
	sum := sha256.Sum256(data)
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[1] == name {
			if !strings.EqualFold(f[0], hex.EncodeToString(sum[:])) {
				return fmt.Errorf("%s: sha256 does not match checksums.txt", name)
			}
			return nil
		}
	}
	return fmt.Errorf("checksums.txt has no line for %s", name)
}

func binaryName() string {
	if runtime.GOOS == "windows" {
		return "ringbearer.exe"
	}
	return "ringbearer"
}

// extractBinary returns the ringbearer binary inside a .zip or .tar.gz archive.
func extractBinary(name string, data []byte) ([]byte, error) {
	want := binaryName()
	if strings.HasSuffix(name, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if path.Base(f.Name) == want && f.Mode().IsRegular() {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return nonEmpty(io.ReadAll(rc))
			}
		}
	} else {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			if h.Typeflag == tar.TypeReg && path.Base(h.Name) == want {
				return nonEmpty(io.ReadAll(tr))
			}
		}
	}
	return nil, fmt.Errorf("%s contains no %s", name, want)
}

func nonEmpty(b []byte, err error) ([]byte, error) {
	if err == nil && len(b) == 0 {
		err = errors.New("the binary in the archive is empty")
	}
	return b, err
}

// replaceExe swaps exe for bin once bin runs and reports version ver. Windows can rename a running exe but not
// overwrite it: the running one becomes <exe>.old, removed by the next update. On Unix, the rename replaces
// the file and running processes keep the old one.
func replaceExe(exe string, bin []byte, ver string) error {
	old, tmp := exe+".old", exe+".new"
	if runtime.GOOS == "windows" {
		tmp = strings.TrimSuffix(exe, ".exe") + ".new.exe" // Windows runs a file by name only with an executable extension
	}
	if runtime.GOOS == "windows" {
		if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cannot remove %s left by a previous update (still running?): %w", old, err)
		}
	}
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, tmp, "version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != "ringbearer "+ver {
		os.Remove(tmp)
		return fmt.Errorf("the downloaded binary does not run as ringbearer %s (got %q, %v)", ver, got, err)
	}
	if runtime.GOOS == "windows" {
		if err := os.Rename(exe, old); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, exe); err != nil {
			os.Rename(old, exe)
			return err
		}
		return nil
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
