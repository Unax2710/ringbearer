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
	"unicode/utf8"
	"unsafe"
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
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	// In the logs folder, not %TEMP%: an XML file dropped in %TEMP% and fed to schtasks is a pattern security software flags.
	f, err := os.CreateTemp(logs, "task-*.xml")
	if err != nil {
		return err
	}
	f.Close()
	defer os.Remove(f.Name())
	if err := os.WriteFile(f.Name(), utf16File(taskXML(exe, append([]string{"run", "--supervise"}, flags...), sid)), 0o600); err != nil {
		return err
	}
	// Read what is registered before /Create replaces it. /Create leaves a running instance alone: create first,
	// so that a failure stops nothing, then stop the old instance.
	oldTask, _, _ := queryTask()
	oldRun, _ := runKeyValue()
	_, err = schtasks("/Create", "/XML", f.Name(), "/TN", taskName, "/F")
	os.Remove(f.Name())
	if err != nil {
		return fmt.Errorf("%w (nothing was stopped or changed)", err)
	}
	stopRegistered(oldTask, oldRun)
	stopSupervisor(logs)
	if err := deleteRunValue(); err != nil {
		return fmt.Errorf("the scheduled task is registered, but the Run value of an older version is still there and would start a second supervisor at logon (%v); remove it with: reg delete %s /v %s /f", err, runKey, runValue)
	}
	_, o, _ := parseArgs(flags)
	for i := 0; i < 8 && answers(o); i++ {
		time.Sleep(250 * time.Millisecond) // the killed relay needs a moment to release the port
	}
	if answers(o) {
		return fmt.Errorf("address already in use (%s): another relay answers there. The task is registered but not started: stop that relay and run `schtasks /Run /TN %s`, or install again with another -addr", o.addr, taskName)
	}
	_, err = schtasks("/Run", "/TN", taskName)
	return err
}

func schtasks(args ...string) ([]byte, error) {
	out, err := exec.Command("schtasks", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("schtasks %s: %v: %s", args[0], err, strings.TrimSpace(consoleText(out)))
	}
	return out, nil
}

// currentUserSID names the user the logon trigger runs for (required without admin rights).
// A SID, not DOMAIN\name: Entra ID (Azure AD) accounts have no usable DOMAIN\name.
func currentUserSID() (string, error) {
	t, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "", err
	}
	defer t.Close()
	u, err := t.GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String()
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

var (
	procGetConsoleOutputCP  = kernel32.NewProc("GetConsoleOutputCP")
	procGetOEMCP            = kernel32.NewProc("GetOEMCP")
	procMultiByteToWideChar = kernel32.NewProc("MultiByteToWideChar")
)

// consoleText decodes the output of schtasks: UTF-16, UTF-8, or else the console's code page (OEM without a console).
func consoleText(b []byte) string {
	if bytes.Contains(b, []byte{0}) {
		b = bytes.TrimPrefix(b, []byte{0xFF, 0xFE})
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u))
	}
	if utf8.Valid(b) {
		return string(b)
	}
	cp, _, _ := procGetConsoleOutputCP.Call()
	if cp == 0 {
		cp, _, _ = procGetOEMCP.Call()
	}
	in, n := uintptr(unsafe.Pointer(&b[0])), uintptr(len(b))
	size, _, _ := procMultiByteToWideChar.Call(cp, 0, in, n, 0, 0)
	if size == 0 {
		return string(b)
	}
	u := make([]uint16, size)
	procMultiByteToWideChar.Call(cp, 0, in, n, uintptr(unsafe.Pointer(&u[0])), size)
	return string(utf16.Decode(u))
}

// stopRegistered ends the task's running instance and stops the supervisors of the given registered commands.
func stopRegistered(cmds ...[]string) {
	exec.Command("schtasks", "/End", "/TN", taskName).Run() // not registered or not running is fine
	for _, args := range cmds {
		if logs, ok := logsFromArgs(args); ok {
			stopSupervisor(logs)
		}
	}
}

// stopSupervisor kills the supervisor recorded in <logs>/supervisor.pid, with its tree (relay, MCP servers).
// The image filter guards against the pid having been reused by another program, the start time by another
// ringbearer process (a bridge started by Claude Desktop has the same image).
func stopSupervisor(logs string) {
	p := pidFile(logs)
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	st, statErr := os.Stat(p)
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && statErr == nil && startedBy(pid, st.ModTime()) {
		exe, _ := os.Executable()
		exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid), "/FI", "IMAGENAME eq "+filepath.Base(exe)).Run()
	}
	os.Remove(p)
}

// startedBy reports whether process pid was already running at t. The supervisor writes its pid file after it
// starts: a process created later got the pid of a supervisor that died without removing the file.
func startedBy(pid int, t time.Time) bool {
	const processQueryLimitedInformation = 0x1000
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if syscall.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return false
	}
	return created.Nanoseconds() <= t.UnixNano()
}

func unregisterAutostart() error {
	taskCmd, _, task := queryTask()
	runCmd, _ := runKeyValue()
	stopRegistered(taskCmd, runCmd)
	if task { // even if its command could not be read
		if _, err := schtasks("/Delete", "/TN", taskName, "/F"); err != nil {
			return err
		}
	}
	return deleteRunValue()
}

// The Run key without its HKCU\ prefix, for the registry API (runKey is the form reg.exe and users know).
var runKeyPath = strings.TrimPrefix(runKey, `HKCU\`)

var procRegDeleteValue = syscall.NewLazyDLL("advapi32.dll").NewProc("RegDeleteValueW")

// utf16Ptr converts a constant without NUL bytes, so the conversion cannot fail.
func utf16Ptr(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		panic(err)
	}
	return p
}

// deleteRunValue removes the HKCU Run value that versions before the scheduled task used.
// Registry API rather than reg.exe: a program spawning reg.exe on a Run key is what security software flags.
func deleteRunValue() error {
	var k syscall.Handle
	err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, utf16Ptr(runKeyPath), 0, syscall.KEY_SET_VALUE, &k)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", runKey, err)
	}
	defer syscall.RegCloseKey(k)
	// Registry functions return their status, not a last error.
	r, _, _ := procRegDeleteValue.Call(uintptr(k), uintptr(unsafe.Pointer(utf16Ptr(runValue))))
	if e := syscall.Errno(r); e != 0 && e != syscall.ERROR_FILE_NOT_FOUND {
		return fmt.Errorf("delete %s\\%s: %w", runKey, runValue, e)
	}
	return nil
}

// queryTask reports whether the task exists (from the exit code alone), and if its XML can be read,
// its command line (exe, then its arguments) and whether it is disabled.
func queryTask() (args []string, disabled, exists bool) {
	out, err := exec.Command("schtasks", "/Query", "/TN", taskName, "/XML").Output()
	if err != nil {
		return nil, false, false
	}
	args, disabled = parseTaskXML(consoleText(out))
	return args, disabled, true
}

// runKeyValue reports whether the Run value of an older version exists, and its command line
// (nil if it is not a readable string).
func runKeyValue() (args []string, exists bool) {
	var k syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, utf16Ptr(runKeyPath), 0, syscall.KEY_QUERY_VALUE, &k) != nil {
		return nil, false
	}
	defer syscall.RegCloseKey(k)
	name := utf16Ptr(runValue)
	var typ, size uint32
	if syscall.RegQueryValueEx(k, name, nil, &typ, nil, &size) != nil {
		return nil, false
	}
	if typ != syscall.REG_SZ || size < 2 {
		return nil, true
	}
	// One more element: an odd size or a value that grew since the first call still fits, NUL included.
	buf := make([]uint16, size/2+1)
	size = uint32(len(buf) * 2)
	if syscall.RegQueryValueEx(k, name, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil {
		return nil, true
	}
	// The stored string may lack its terminating NUL: UTF16ToString stops at the first one or at the end.
	return splitCommandLine(syscall.UTF16ToString(buf)), true
}

func autostartStatus() (args []string, where string, ok bool) {
	if args, disabled, ok := queryTask(); ok {
		if disabled {
			return args, taskWhere + ", disabled", true
		}
		return args, taskWhere, true
	}
	if args, ok := runKeyValue(); ok {
		return args, "HKCU Run key of an older version; run install again to move to the scheduled task", true
	}
	return nil, "no scheduled task " + taskName, false
}

// restartAutostart is not used on Windows: update leaves the swap and the restart to the user (see updateCmd).
func restartAutostart([]string) error { return errors.New("not supported on Windows") }
