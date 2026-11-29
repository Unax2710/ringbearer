//go:build unix && !linux && !darwin

package main

import (
	"os"
	"os/exec"
	"time"
)

// shortcut: other Unixes (freebsd...) kill only the direct child and report no RAM/CPU; port the linux/darwin code if needed.
type job struct{ p *os.Process }

func hideWindow(*exec.Cmd)    {}
func superviseAttr(*exec.Cmd) {}

func attachJob(p *os.Process) *job { return &job{p: p} }

func (j *job) kill() { j.p.Kill() }

func (j *job) usage() (uint64, time.Duration) { return 0, 0 }

func relayMemory() uint64 { return 0 }
