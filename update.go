package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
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
	"path"
	"path/filepath"
	"runtime"
	"strconv"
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
	ver, newExe, err := downloadUpdate(exe, *tag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer update:", err, "(nothing was changed)")
		return 1
	}
	reg, where, ok := autostartStatus()
	ours := ok && len(reg) > 0 && sameFile(reg[0], exe)
	if newExe == "" {
		if ver != version {
			fmt.Printf("the latest release (%s) is not newer than this binary (%s): nothing changed. Use -tag %s to install it anyway.\n", ver, version, "v"+ver)
			return 0
		}
		fmt.Printf("this binary is already version %s: it was not replaced.\n", version)
		if ours {
			// The binary may have been replaced without a restart (a failed one, or by hand).
			fmt.Println("If the autostart still runs an older version, restart it with `ringbearer install` and the registered flags (`ringbearer status` shows them).")
		}
		return 0
	}
	if runtime.GOOS == "windows" {
		// Windows locks a running exe against overwrite and delete, and this process runs from it.
		// shortcut: the swap is left to the user; renaming the running exe away or a helper process would do it, both look like malware to an EDR.
		task := ours && strings.HasPrefix(where, taskWhere)
		// cmd /c makes the commands work from cmd.exe and PowerShell alike; a Windows path cannot contain a double quote,
		// so double quotes enclose any path.
		// shortcut: a path containing %NAME% of a defined variable would be expanded by cmd; no simple escape exists inside quotes.
		swap := func(cmds ...string) {
			if task {
				fmt.Println("  schtasks /End /TN ringbearer")
			}
			for _, c := range cmds {
				fmt.Println("  " + c)
			}
			if task {
				fmt.Println("  schtasks /Run /TN ringbearer")
			}
		}
		fmt.Printf("downloaded version %s and checked its sha256: %s\nWindows does not let a running program replace itself. To finish, in a terminal:\n", ver, newExe)
		// The copy keeps the current version to put back if the new one does not start.
		swap(fmt.Sprintf("cmd /c copy /Y \"%s\" \"%s\"", exe, oldExe(exe)), fmt.Sprintf("cmd /c move /Y \"%s\" \"%s\"", newExe, exe))
		fmt.Println("The move fails while another ringbearer process still runs from that file, such as the bridges of Claude Desktop: quit it first (from the tray).")
		fmt.Println("If the new version does not start (see watch.log in the logs folder that `ringbearer status` shows), put the previous one back:")
		swap(fmt.Sprintf("cmd /c move /Y \"%s\" \"%s\"", oldExe(exe), exe))
		return 0
	}
	if err := swapIn(exe, newExe); err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer update:", err, "(nothing was changed)")
		return 1
	}
	fmt.Printf("replaced %s: version %s -> %s (the previous one is kept as %s).\n", exe, version, ver, oldExe(exe))
	switch {
	case !ok || len(reg) == 0:
		fmt.Println("no autostart installed: nothing restarted. Restart your own `ringbearer run` to use the new version.")
	case !ours:
		fmt.Printf("the autostart runs %s, not this file: not restarted.\n", reg[0])
	default:
		if err := restartAutostart(reg); err != nil {
			fmt.Fprintf(os.Stderr, "ringbearer update: the new version is in place but the restart failed: %v\n%s", err, putBack(exe))
			return 1
		}
		// launchd restarts a job at most once per 10 s.
		if err := checkRestarted(exe, reg, ver, 20*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "ringbearer update:", err)
			return 1
		}
	}
	return 0
}

// oldExe is where update keeps the previous binary (ringbearer.old.exe on Windows, like ringbearer.new.exe).
func oldExe(exe string) string {
	if runtime.GOOS == "windows" {
		return strings.TrimSuffix(exe, ".exe") + ".old.exe"
	}
	return exe + ".old"
}

// swapIn puts newExe in place of exe and keeps the current binary as oldExe(exe): a hard link, or a copy where the
// filesystem has none. An older backup is replaced only once the new one is complete. The final rename leaves no
// moment without exe, and running processes keep the old file.
func swapIn(exe, newExe string) error {
	old := oldExe(exe)
	tmp := old + ".tmp"
	os.Remove(tmp)
	err := os.Link(exe, tmp)
	if err != nil {
		var b []byte
		if b, err = os.ReadFile(exe); err == nil {
			err = os.WriteFile(tmp, b, 0o755)
		}
	}
	if err == nil {
		err = os.Rename(tmp, old)
	}
	if err != nil {
		os.Remove(tmp)
		os.Remove(newExe)
		return fmt.Errorf("keeping the current binary as %s: %w", old, err)
	}
	if err := os.Rename(newExe, exe); err != nil {
		os.Remove(newExe)
		return err
	}
	return nil
}

// checkRestarted waits until the relay answers with version ver. It never runs the new binary itself: only the
// service manager does.
func checkRestarted(exe string, reg []string, ver string, wait time.Duration) error {
	_, o, err := parseArgs(reg[1:])
	if err != nil {
		// The binary is already replaced and the autostart restarted: still say how to go back.
		return fmt.Errorf("%v\n%s", err, strings.TrimSuffix(putBack(exe), "\n"))
	}
	ok, seen := waitVersion(o, ver, wait)
	if ok {
		fmt.Println("restarted the autostart on the new version; check it with `ringbearer status`.")
		warnTokenEnv(o)
		return nil
	}
	logs, _ := logsFromArgs(reg)
	return fmt.Errorf("restarted, but version %s does not answer on %s/admin/status after %s (%s): see watch.log and relay.log in %s.\n%s",
		ver, baseURL(o), wait, seen, logs, strings.TrimSuffix(putBack(exe), "\n"))
}

// putBack tells how to return to the binary kept by swapIn.
func putBack(exe string) string {
	restart := "systemctl --user reset-failed ringbearer.service; systemctl --user restart ringbearer.service"
	if runtime.GOOS == "darwin" {
		restart = "launchctl kickstart -k gui/$(id -u)/io.github.ringbearer"
	}
	return fmt.Sprintf("To put the previous version back:\n  mv -f %s %s\n  %s\n", shQuote(oldExe(exe)), shQuote(exe), restart)
}

// shQuote quotes s for a POSIX shell.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func sameFile(a, b string) bool {
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// downloadUpdate writes the release binary for this OS and architecture next to exe, after checking its sha256.
// It returns the release's version and the new file; newExe is "" when
// nothing is to be done: that version is the running one, or, without a tag, the latest is not newer.
func downloadUpdate(exe, tag string) (ver, newExe string, err error) {
	u := releasesURL + "/latest"
	if tag != "" {
		u = releasesURL + "/tags/" + url.PathEscape(tag)
	}
	raw, err := fetch(u)
	if err != nil {
		return "", "", err
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &rel); err != nil {
		return "", "", fmt.Errorf("%s: %w", u, err)
	}
	ver = strings.TrimPrefix(rel.TagName, "v") // goreleaser's version, as in -X main.version
	if ver == version || tag == "" && !newerVersion(ver, version) {
		return ver, "", nil
	}
	name := assetName(ver)
	urls := map[string]string{}
	for _, a := range rel.Assets {
		urls[a.Name] = a.URL
	}
	for _, k := range []string{name, "checksums.txt"} {
		if urls[k] == "" {
			return "", "", fmt.Errorf("release %s has no %s", rel.TagName, k)
		}
		// Plain http only when the API itself is (tests).
		if !strings.HasPrefix(urls[k], "https://") && strings.HasPrefix(releasesURL, "https://") {
			return "", "", fmt.Errorf("%s: not an https URL", urls[k])
		}
	}
	archive, err := fetch(urls[name])
	if err != nil {
		return "", "", err
	}
	sums, err := fetch(urls["checksums.txt"])
	if err != nil {
		return "", "", err
	}
	if err := checkSum(sums, name, archive); err != nil {
		return "", "", err
	}
	bin, err := extractBinary(name, archive)
	if err != nil {
		return "", "", err
	}
	newExe, err = writeNew(exe, bin)
	return ver, newExe, err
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
	if resp.StatusCode == http.StatusNotFound && strings.HasSuffix(u, "/latest") {
		// GitHub's "latest" skips pre-releases: before the first stable release, only -tag finds one.
		return nil, fmt.Errorf("%s: not found: no stable release yet; use -tag <version>, e.g. -tag v0.1.0-rc2 (or the repository is private)", u)
	}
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

// writeNew writes bin next to exe. It does not run it, on any OS: running a program just downloaded into the
// user's folders is what security software watches for. The checksum already proved it is the released file.
func writeNew(exe string, bin []byte) (string, error) {
	tmp := exe + ".new"
	if runtime.GOOS == "windows" {
		tmp = strings.TrimSuffix(exe, ".exe") + ".new.exe" // keeps the extension: the user's move puts it in place
	}
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// newerVersion reports whether semantic version a is above b, pre-releases below their release (1.2.0-rc1 < 1.2.0).
// A b that is not a version (a "dev" build) is below any release.
func newerVersion(a, b string) bool {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	if !okA || !okB {
		return okA
	}
	for i := range 3 {
		if pa.core[i] != pb.core[i] {
			return pa.core[i] > pb.core[i]
		}
	}
	if (pa.pre == nil) != (pb.pre == nil) {
		return pa.pre == nil
	}
	for i := 0; i < len(pa.pre) && i < len(pb.pre); i++ {
		x, y := pa.pre[i], pb.pre[i]
		nx, errX := strconv.Atoi(x)
		ny, errY := strconv.Atoi(y)
		switch {
		case errX == nil && errY == nil && nx != ny:
			return nx > ny
		case (errX == nil) != (errY == nil):
			return errX != nil // numeric identifiers rank below alphanumeric ones
		case errX != nil && x != y:
			return x > y
		}
	}
	return len(pa.pre) > len(pb.pre)
}

type semver struct {
	core [3]int
	pre  []string
}

func parseVersion(v string) (semver, bool) {
	var s semver
	v, _, _ = strings.Cut(strings.TrimPrefix(v, "v"), "+") // build metadata does not count
	core, pre, hasPre := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return s, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return s, false
		}
		s.core[i] = n
	}
	if hasPre {
		s.pre = strings.Split(pre, ".")
	}
	return s, true
}
