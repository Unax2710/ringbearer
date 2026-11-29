//go:build linux || darwin

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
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

// parsePSTime parses ps TIME: [[dd-]hh:]mm:ss[.cc].
func parsePSTime(s string) time.Duration {
	var days float64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		days, _ = strconv.ParseFloat(d, 64)
		s = rest
	}
	secs := 0.0
	for _, part := range strings.Split(s, ":") {
		v, _ := strconv.ParseFloat(part, 64)
		secs = secs*60 + v
	}
	return time.Duration((days*86400 + secs) * float64(time.Second))
}

// groupPS sums rss (KB) and time over the `ps -ax -o pgid=,rss=,time=` rows of one group.
// Filtering in Go avoids relying on the platform-specific meaning of ps -g.
func groupPS(out string, pgid int) (mem uint64, cpu time.Duration) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != strconv.Itoa(pgid) {
			continue
		}
		kb, _ := strconv.ParseUint(f[1], 10, 64)
		mem += kb * 1024
		cpu += parsePSTime(f[2])
	}
	return
}

// psCmd forces the C locale: ps prints a decimal comma in TIME under e.g. fr_FR.
func psCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("ps", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd
}

func psGroupUsage(pgid int) (uint64, time.Duration) {
	out, err := psCmd("-ax", "-o", "pgid=,rss=,time=").Output()
	if err != nil {
		return 0, 0
	}
	return groupPS(string(out), pgid)
}
