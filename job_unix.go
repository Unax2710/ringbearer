//go:build linux

package main

import (
	"os"
	"sync"
	"syscall"
	"time"
)

// shortcut: a descendant that calls setsid/setpgid escapes both the group kill and the metrics (the Windows Job has no such hole); use cgroups/subreapers if it matters.
// job is the child's process group: killing the group kills the whole tree (npx -> node).
// The child is the group leader, so pgid == pid.
type job struct {
	p *os.Process

	mu  sync.Mutex // guards the usage cache
	at  time.Time
	mem uint64
	cpu time.Duration
}

func attachJob(p *os.Process) *job { return &job{p: p} }

func (j *job) kill() {
	if syscall.Kill(-j.p.Pid, syscall.SIGKILL) != nil {
		j.p.Kill() // group already gone or not ours: fall back to the direct child
	}
}

// usage returns the RSS and total CPU time of the process group, cached for usageTTL.
func (j *job) usage() (uint64, time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if time.Since(j.at) > usageTTL {
		j.at = time.Now() // stamped before the scan so the cache never outlives the TTL by the scan duration
		j.mem, j.cpu = groupUsage(j.p.Pid)
	}
	return j.mem, j.cpu
}
