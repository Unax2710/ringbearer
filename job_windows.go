//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW          = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject   = kernel32.NewProc("SetInformationJobObject")
	procQueryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	procAssignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject        = kernel32.NewProc("TerminateJobObject")
	procGetProcessMemoryInfo      = kernel32.NewProc("K32GetProcessMemoryInfo")
)

// JOBOBJECT_EXTENDED_LIMIT_INFORMATION (Go alignment matches C on amd64).
type jobLimits struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
	IoCounters              [6]uint64
	ProcessMemoryLimit      uintptr
	JobMemoryLimit          uintptr
	PeakProcessMemoryUsed   uintptr
	PeakJobMemoryUsed       uintptr
}

// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
type jobAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodUserTime, ThisPeriodKernelTime int64
	PageFaults, TotalProcesses, ActiveProcesses, TerminatedProcesses         uint32
}

// PROCESS_MEMORY_COUNTERS
type memCounters struct {
	Cb, PageFaultCount                                    uint32
	PeakWorkingSetSize, WorkingSetSize                    uintptr
	QuotaPeakPagedPool, QuotaPagedPool, QuotaPeakNonPaged uintptr
	QuotaNonPaged, PagefileUsage, PeakPagefileUsage       uintptr
}

const (
	jobObjectBasicAccountingInformation = 1
	jobObjectBasicProcessIDList         = 3
	jobObjectExtendedLimitInformation   = 9
	jobObjectLimitKillOnJobClose        = 0x2000
	createNoWindow                      = 0x08000000
	processQueryLimitedAndVMRead        = 0x1000 | 0x0010
)

// hideWindow stops a console child (node, dotnet) from opening a window when the relay runs without a console.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// job groups the child and its descendants: killing the job kills the whole tree (npx -> cmd -> node),
// and if the relay dies, Windows closes the job and kills the children with it.
type job struct {
	mu sync.Mutex
	h  uintptr // 0 once closed
	p  *os.Process
}

// shortcut: a grandchild started before the AssignProcessToJobObject call escapes the job; start the child suspended if this happens.
func attachJob(p *os.Process) *job {
	h, _, err := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		log.Printf("Job Object unavailable (%v): only the direct process will be stopped", err)
		return &job{p: p}
	}
	var info jobLimits
	info.LimitFlags = jobObjectLimitKillOnJobClose
	procSetInformationJobObject.Call(h, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	const processSetQuotaAndTerminate = 0x0100 | 0x0001
	ph, err := syscall.OpenProcess(processSetQuotaAndTerminate, false, uint32(p.Pid))
	if err == nil {
		err = assignToJob(h, ph)
		syscall.CloseHandle(ph)
	}
	if err != nil {
		// Killing an empty Job would leave the child running: drop it so kill() falls back to p.Kill().
		log.Printf("cannot put pid %d in the Job Object (%v): only the direct process will be stopped", p.Pid, err)
		syscall.CloseHandle(syscall.Handle(h))
		return &job{p: p}
	}
	return &job{h: h, p: p}
}

// assignToJob is a variable so a test can force the failure path, which no runner triggers.
var assignToJob = func(h uintptr, ph syscall.Handle) error {
	if ok, _, err := procAssignProcessToJobObject.Call(h, uintptr(ph)); ok == 0 {
		return err
	}
	return nil
}

func (j *job) kill() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		j.p.Kill()
		return
	}
	procTerminateJobObject.Call(j.h, 1)
	syscall.CloseHandle(syscall.Handle(j.h))
	j.h = 0
}

// usage returns the memory (cumulative working set) and total CPU time of the process tree.
func (j *job) usage() (mem uint64, cpu time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return 0, 0
	}
	var acct jobAccounting
	if ok, _, _ := procQueryInformationJobObject.Call(j.h, jobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&acct)), unsafe.Sizeof(acct), 0); ok != 0 {
		cpu = time.Duration(acct.TotalUserTime+acct.TotalKernelTime) * 100 // units of 100 ns
	}
	// JOBOBJECT_BASIC_PROCESS_ID_LIST : two uint32s followed by the pid list (ULONG_PTR).
	var list struct {
		Assigned, InList uint32
		Pids             [64]uintptr
	}
	if ok, _, _ := procQueryInformationJobObject.Call(j.h, jobObjectBasicProcessIDList, uintptr(unsafe.Pointer(&list)), unsafe.Sizeof(list), 0); ok != 0 {
		for _, pid := range list.Pids[:list.InList] {
			mem += processMemory(uint32(pid))
		}
	}
	return mem, cpu
}

func processMemory(pid uint32) uint64 {
	h, err := syscall.OpenProcess(processQueryLimitedAndVMRead, false, pid)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	return handleMemory(h)
}

func handleMemory(h syscall.Handle) uint64 {
	var mc memCounters
	mc.Cb = uint32(unsafe.Sizeof(mc))
	if ok, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&mc)), uintptr(mc.Cb)); ok == 0 {
		return 0
	}
	return uint64(mc.WorkingSetSize)
}

// relayMemory returns the working set of the relay itself.
func relayMemory() uint64 {
	h, _ := syscall.GetCurrentProcess()
	return handleMemory(h)
}

// superviseAttr: same as for servers; the Job handles the tree.
func superviseAttr(cmd *exec.Cmd) { hideWindow(cmd) }
