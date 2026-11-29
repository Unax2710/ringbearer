//go:build !windows

package main

import (
	"os"
	"os/exec"
	"time"
)

func hideWindow(*exec.Cmd) {}

// shortcut: hors Windows seul le processus direct est tué et la RAM/CPU n'est pas mesurée ;
// utiliser un groupe de processus (Setpgid) et /proc si le relais sert sous Linux.
type job struct{ p *os.Process }

func attachJob(p *os.Process) *job { return &job{p: p} }

func (j *job) kill() { j.p.Kill() }

func (j *job) usage() (uint64, time.Duration) { return 0, 0 }

func relayMemory() uint64 { return 0 }
