package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

// The Run value is what versions before the scheduled task registered: install and uninstall remove it.
const (
	taskName = "ringbearer"
	runKey   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	runValue = "ringbearer"
)

var procAttachConsole = syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole")

// attachConsole lets the -H windowsgui release exe print to the console it was started from.
// Not testable from Git Bash (mintty has no Win32 console to attach to).
func attachConsole() {
	// Read the inherited handles first: they are valid only if the caller redirected them (status > f.txt).
	invalid := func(id int) bool {
		h, err := syscall.GetStdHandle(id)
		return err != nil || h == 0 || h == syscall.InvalidHandle
	}
	noOut, noErr := invalid(syscall.STD_OUTPUT_HANDLE), invalid(syscall.STD_ERROR_HANDLE)
	const attachParentProcess = ^uintptr(0)
	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
		return
	}
	// O_RDWR: a write-only handle fails GetConsoleMode, and Go then writes bytes instead of UTF-16 (garbled accents).
	con, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return
	}
	if noOut {
		os.Stdout = con
	}
	if noErr {
		os.Stderr = con
	}
	log.SetOutput(os.Stderr)
}

// registerAutostart registers the per-user scheduled task (logon trigger) and starts it now. Started by Task
// Scheduler, the supervisor lives outside the caller's terminal, console and job: closing the terminal that ran
// install can't take it down.
func registerAutostart(exe string, flags []string, logs string) error {
	stopRegistered() // idempotent: what a previous install (task or older Run key) started
	stopSupervisor(logs)
	_, o, _ := parseArgs(flags)
	for i := 0; i < 8 && answers(o); i++ {
		time.Sleep(250 * time.Millisecond) // the killed relay needs a moment to release the port
	}
	if answers(o) {
		return fmt.Errorf("address already in use (%s): another relay answers there; stop it or pass another -addr", o.addr)
	}
	user, err := currentUser()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "ringbearer-task-*.xml")
	if err != nil {
		return err
	}
	f.Close()
	defer os.Remove(f.Name())
	if err := os.WriteFile(f.Name(), utf16File(taskXML(exe, append([]string{"run", "--supervise"}, flags...), user)), 0o600); err != nil {
		return err
	}
	if _, err := schtasks("/Create", "/XML", f.Name(), "/TN", taskName, "/F"); err != nil {
		return err
	}
	if err := deleteRunValue(); err != nil { // only once the task exists: a failed install keeps the old autostart
		return err
	}
	_, err = schtasks("/Run", "/TN", taskName)
	return err
}

func schtasks(args ...string) ([]byte, error) {
	out, err := exec.Command("schtasks", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("schtasks %s: %v: %s", args[0], err, strings.TrimSpace(utf16Text(out)))
	}
	return out, nil
}

// currentUser is DOMAIN\user: without admin rights, a logon trigger must name the user it runs for.
func currentUser() (string, error) {
	t, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "", err
	}
	defer t.Close()
	u, err := t.GetTokenUser()
	if err != nil {
		return "", err
	}
	account, domain, _, err := u.User.Sid.LookupAccount("")
	return domain + `\` + account, err
}

// utf16File encodes the task XML the way schtasks reads it reliably: UTF-16LE with a BOM.
func utf16File(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := []byte{0xFF, 0xFE}
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return b
}

// utf16Text decodes schtasks output, which is UTF-16 in some cases (/XML) and the console code page otherwise.
// shortcut: non-ASCII characters in code page output are not converted; read the task through the COM API if that hurts.
func utf16Text(b []byte) string {
	if !bytes.Contains(b, []byte{0}) {
		return string(b)
	}
	b = bytes.TrimPrefix(b, []byte{0xFF, 0xFE})
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

// stopRegistered ends the task and stops the supervisors of the registered commands (task, and Run key of older versions).
func stopRegistered() {
	exec.Command("schtasks", "/End", "/TN", taskName).Run() // not registered or not running is fine
	for _, args := range [][]string{taskArgs(), runValueArgs()} {
		if logs, ok := logsFromArgs(args); ok {
			stopSupervisor(logs)
		}
	}
}

// stopSupervisor kills the supervisor recorded in <logs>/supervisor.pid, with its tree (relay, MCP servers).
// The image filter guards against the pid having been reused by another program.
func stopSupervisor(logs string) {
	p := pidFile(logs)
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
		exe, _ := os.Executable()
		exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid), "/FI", "IMAGENAME eq "+filepath.Base(exe)).Run()
	}
	os.Remove(p)
}

func unregisterAutostart() error {
	stopRegistered()
	if taskArgs() != nil {
		if _, err := schtasks("/Delete", "/TN", taskName, "/F"); err != nil {
			return err
		}
	}
	return deleteRunValue()
}

// deleteRunValue removes the HKCU Run value that versions before the scheduled task used.
func deleteRunValue() error {
	if runValueArgs() == nil {
		return nil
	}
	if out, err := exec.Command("reg", "delete", runKey, "/v", runValue, "/f").CombinedOutput(); err != nil {
		return fmt.Errorf("reg delete: %v: %s", err, out)
	}
	return nil
}

// taskArgs returns the registered task's command line (exe, then its arguments), nil if there is no task.
func taskArgs() []string {
	out, err := exec.Command("schtasks", "/Query", "/TN", taskName, "/XML").Output()
	if err != nil {
		return nil
	}
	return parseTaskXML(utf16Text(out))
}

func runValueArgs() []string {
	out, err := exec.Command("reg", "query", runKey, "/v", runValue).Output()
	if err != nil {
		return nil
	}
	for _, l := range strings.Split(string(out), "\n") {
		if _, v, found := strings.Cut(strings.TrimSpace(l), "REG_SZ"); found {
			return splitCommandLine(strings.TrimSpace(v))
		}
	}
	return nil
}

func autostartStatus() (args []string, where string, ok bool) {
	if args := taskArgs(); args != nil {
		return args, taskWhere, true
	}
	if args := runValueArgs(); args != nil {
		return args, "HKCU Run key of an older version; run install again to move to the scheduled task", true
	}
	return nil, "no scheduled task " + taskName, false
}

// restartAutostart is not used on Windows: update leaves the swap and the restart to the user (see updateCmd).
func restartAutostart([]string) error { return errors.New("not supported on Windows") }
