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
// watchdog if it dies. Two named objects per logs folder keep this to one instance:
//   - "sup" exists while a supervisor runs: a second one (Run key + install, two restarters) exits at once;
//   - "stop" exists while install/uninstall stops it on purpose: nothing restarts anything meanwhile.
// Existence is the signal, not mutex ownership: Win32 ties ownership to a thread, and goroutines switch threads.

var (
	procCreateMutexW = kernel32.NewProc("CreateMutexW")
	procOpenMutexW   = kernel32.NewProc("OpenMutexW")
)

// objectName derives a session-local name from the logs folder (names can't contain '\').
func objectName(logs, kind string) string {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(filepath.Clean(logs))))
	return fmt.Sprintf(`Local\ringbearer-%s-%x`, kind, h.Sum64())
}

// createNamed creates the named object, or opens it if it exists (existed). It lives as long as a handle to it is open.
func createNamed(name string) (h syscall.Handle, existed bool) {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(p)))
	return syscall.Handle(r), err == syscall.ERROR_ALREADY_EXISTS
}

func namedExists(name string) bool {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, _ := procOpenMutexW.Call(syscall.SYNCHRONIZE, 0, uintptr(unsafe.Pointer(p)))
	if r == 0 {
		return false
	}
	syscall.CloseHandle(syscall.Handle(r))
	return true
}

// guardSupervisor makes this the only supervisor for logDir and keeps its watchdog running.
// It returns false if this supervisor must exit. supArgs: this supervisor's own arguments, to start a new one.
func guardSupervisor(logDir, exe string, supArgs []string) bool {
	if _, existed := createNamed(objectName(logDir, "sup")); existed { // handle kept until exit
		log.Printf("another supervisor already runs for %s; exiting", logDir)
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
	// Ctrl+C or closing the console of a manual run means stop for good: remove the watchdog before exiting.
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
	// FindProcess opens a handle, so a reused pid can't fool the wait. It fails if the supervisor is already gone.
	if p, err := os.FindProcess(pid); err == nil {
		p.Wait()
	}
	_, o, err := parseArgs(args[1:])
	if err != nil || o.logs == "" || namedExists(objectName(o.logs, "stop")) {
		return 0
	}
	// The supervisor is gone, so watch.log has no other writer now.
	log.SetOutput(newRotatingFile(filepath.Join(o.logs, "watch.log")))
	log.Printf("supervisor pid %d exited; the watchdog starts a new one", pid)
	exe, _ := os.Executable()
	if err := startDetached(exe, args[1:]); err != nil {
		log.Printf("cannot restart the supervisor: %v", err)
		return 1
	}
	return 0
}
