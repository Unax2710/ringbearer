//go:build !windows

package main

import (
	"os"
	"os/exec"
	"time"
)

func hideWindow(*exec.Cmd) {}

// shortcut: outside Windows only the direct process is killed and RAM/CPU is not measured;
// use a process group (Setpgid) and /proc if the relay serves on Linux.
type job struct{ p *os.Process }

func attachJob(p *os.Process) *job { return &job{p: p} }

func (j *job) kill() { j.p.Kill() }

func (j *job) usage() (uint64, time.Duration) { return 0, 0 }

func relayMemory() uint64 { return 0 }
