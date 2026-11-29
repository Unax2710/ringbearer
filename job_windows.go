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

// JOBOBJECT_EXTENDED_LIMIT_INFORMATION (l'alignement Go correspond à celui du C sur amd64).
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

// hideWindow évite qu'un enfant console (node, dotnet) ouvre une fenêtre quand le relais tourne sans console.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// job regroupe l'enfant et ses descendants : tuer le job tue tout l'arbre (npx -> cmd -> node),
// et si le relais meurt, Windows ferme le job et tue les enfants avec lui.
type job struct {
	mu sync.Mutex
	h  uintptr // 0 une fois fermé
	p  *os.Process
}

// shortcut: un petit-enfant lancé avant l'appel à AssignProcessToJobObject échappe au job ; lancer l'enfant suspendu si ça arrive.
func attachJob(p *os.Process) *job {
	h, _, err := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		log.Printf("Job Object indisponible (%v) : arrêt du seul processus direct", err)
		return &job{p: p}
	}
	var info jobLimits
	info.LimitFlags = jobObjectLimitKillOnJobClose
	procSetInformationJobObject.Call(h, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	const processSetQuotaAndTerminate = 0x0100 | 0x0001
	if ph, err := syscall.OpenProcess(processSetQuotaAndTerminate, false, uint32(p.Pid)); err == nil {
		if ok, _, err := procAssignProcessToJobObject.Call(h, uintptr(ph)); ok == 0 {
			log.Printf("AssignProcessToJobObject pid %d : %v", p.Pid, err)
		}
		syscall.CloseHandle(ph)
	}
	return &job{h: h, p: p}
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

// usage renvoie la mémoire (working set cumulé) et le temps CPU total de l'arbre de processus.
func (j *job) usage() (mem uint64, cpu time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return 0, 0
	}
	var acct jobAccounting
	if ok, _, _ := procQueryInformationJobObject.Call(j.h, jobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&acct)), unsafe.Sizeof(acct), 0); ok != 0 {
		cpu = time.Duration(acct.TotalUserTime+acct.TotalKernelTime) * 100 // unités de 100 ns
	}
	// JOBOBJECT_BASIC_PROCESS_ID_LIST : deux uint32 puis la liste des pid (ULONG_PTR).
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

// relayMemory renvoie le working set du relais lui-même.
func relayMemory() uint64 {
	h, _ := syscall.GetCurrentProcess()
	return handleMemory(h)
}
