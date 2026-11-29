package main

import (
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The Run key starts the supervisor only at logon, and the relay lives in the supervisor's kill-on-close Job:
// a killed supervisor would take everything down until the next logon. So each supervisor keeps a small
// watchdog process (outside that Job) that starts a new supervisor if this one dies, and restarts the
// watchdog if it dies. Named objects per logs folder keep this to one instance:
//   - "sup" exists while a supervisor runs: a second one (Run key + install, two restarters) exits at once;
//   - "dog" exists while a watchdog starts a new supervisor, until that one holds "sup" or has exited;
//   - "stop" exists while install/uninstall stops it on purpose: nothing restarts anything meanwhile.
// Existence is the signal, not mutex ownership: Win32 ties ownership to a thread, and goroutines switch threads.

var (
	procCreateMutexW             = kernel32.NewProc("CreateMutexW")
	procOpenMutexW               = kernel32.NewProc("OpenMutexW")
	procSetProcessWorkingSetSize = kernel32.NewProc("SetProcessWorkingSetSize")
)

// userSID is the current user's SID, so that the Global\ names of two users never meet.
var userSID = sync.OnceValue(func() string {
	t, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "unknown"
	}
	defer t.Close()
	u, err := t.GetTokenUser()
	if err != nil {
		return "unknown"
	}
	s, _ := u.User.Sid.String()
	return s
})

// objectName derives the name from the logs folder (names can't contain '\'). Global\, not Local\: two sessions
// of the same user (console + RDP, RDS) must share one supervisor per logs folder and see each other's stop.
// shortcut: another local user who guesses the name can create it first and block this user's supervisor
// (fail closed, logged); move to a private namespace (CreatePrivateNamespace) if that matters on shared servers.
func objectName(logs, kind string) string {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(filepath.Clean(logs))))
	return fmt.Sprintf(`Global\ringbearer-%s-%s-%x`, userSID(), kind, h.Sum64())
}

// createNamed creates the named object, or opens it if it exists (existed). It lives as long as a handle to it is open.
// err is set when no handle could be had (h == 0), e.g. another user created the name first.
func createNamed(name string) (h syscall.Handle, existed bool, err error) {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, e := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(p)))
	if r == 0 {
		return 0, false, e
	}
	return syscall.Handle(r), e == syscall.ERROR_ALREADY_EXISTS, nil
}

func namedExists(name string) bool {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, e := procOpenMutexW.Call(syscall.SYNCHRONIZE, 0, uintptr(unsafe.Pointer(p)))
	if r == 0 {
		return e == syscall.ERROR_ACCESS_DENIED // there, but not ours to open
	}
	syscall.CloseHandle(syscall.Handle(r))
	return true
}

// guardSupervisor makes this the only supervisor for logDir and keeps its watchdog running.
// It returns false if this supervisor must exit. supArgs: this supervisor's own arguments, to start a new one.
func guardSupervisor(logDir, exe string, supArgs []string) bool {
	// The handle is kept until exit. Fail closed: without the guard, duplicates could pile up.
	if _, existed, err := createNamed(objectName(logDir, "sup")); existed || err != nil {
		log.Printf("another supervisor already runs for %s (%v); exiting", logDir, err)
		return false
	}
	stopName := objectName(logDir, "stop")
	if namedExists(stopName) {
		log.Printf("install or uninstall is stopping the supervisor; exiting")
		return false
	}
	var mu sync.Mutex // held by the Ctrl+C handler for good: no watchdog starts after it
	var dog *os.Process
	go func() {
		for {
			mu.Lock()
			if namedExists(stopName) {
				mu.Unlock()
				return
			}
			cmd := exec.Command(exe, append([]string{"watchdog", strconv.Itoa(os.Getpid())}, supArgs...)...)
			hideWindow(cmd) // no console: Ctrl+C in a manual run's console must not reach it
			err := cmd.Start()
			dog = cmd.Process
			mu.Unlock()
			if err != nil {
				log.Printf("cannot start the watchdog: %v", err)
				time.Sleep(5 * time.Second)
				continue
			}
			log.Printf("watchdog started, pid %d", cmd.Process.Pid)
			log.Printf("watchdog stopped: %s", exitText(cmd.Wait()))
			time.Sleep(time.Second)
		}
	}()
	// Ctrl+C or closing the console of a manual console build means stop for good: remove the watchdog before exiting.
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		mu.Lock()
		if dog != nil {
			dog.Kill()
		}
		log.Printf("stopped by a console signal")
		os.Exit(1) // closes the Job: the relay and its servers go with us
	}()
	return true
}

// watchdogCmd is the internal `watchdog <supervisor pid> <supervisor args>`: it waits for that supervisor to exit
// and, unless it is being stopped on purpose, starts a new one and exits (the new one starts its own watchdog).
func watchdogCmd(args []string) int {
	if len(args) < 2 {
		return 2
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil {
		return 2
	}
	// From here it only waits: give back the pages the Go runtime touched at startup.
	const currentProcess, noLimit = ^uintptr(0), ^uintptr(0) // GetCurrentProcess() pseudo-handle; (-1, -1) = trim
	procSetProcessWorkingSetSize.Call(currentProcess, noLimit, noLimit)
	// FindProcess opens a handle, so a reused pid can't fool the wait. It fails if the supervisor is already gone.
	if p, err := os.FindProcess(pid); err == nil {
		p.Wait()
	}
	_, o, err := parseArgs(args[1:])
	if err != nil || o.logs == "" {
		return 0
	}
	// "dog" before the stop check: a stopper that creates "stop" after this check still sees "dog" and waits.
	dogObj, _, dogErr := createNamed(objectName(o.logs, "dog"))
	defer syscall.CloseHandle(dogObj)
	if namedExists(objectName(o.logs, "stop")) {
		return 0
	}
	// The supervisor is gone, so watch.log has no other writer now.
	log.SetOutput(newRotatingFile(filepath.Join(o.logs, "watch.log")))
	if dogErr != nil {
		log.Printf("cannot create the watchdog's named object (%v): an uninstall right now may miss the new supervisor", dogErr)
	}
	log.Printf("supervisor pid %d exited; the watchdog starts a new one", pid)
	exe, _ := os.Executable()
	p, err := startDetached(exe, args[1:])
	if err != nil {
		log.Printf("cannot restart the supervisor: %v", err)
		return 1
	}
	defer p.Release()
	// Keep "dog" until the new supervisor holds "sup" or has exited (guard held elsewhere, or stop seen).
	// p is not released yet, so its pid can't be reused meanwhile.
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(p.Pid))
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	for !namedExists(objectName(o.logs, "sup")) {
		if ev, _ := syscall.WaitForSingleObject(h, 50); ev == syscall.WAIT_OBJECT_0 {
			break
		}
	}
	return 0
}
