package main

import (
	"reflect"
	"runtime"
	"time"
)

// ---- Admin ----

func (s *server) stop() {
	s.mu.Lock()
	s.stopped = true
	s.state = "stopped"
	kill := s.kill
	s.unreadyLocked()
	s.mu.Unlock()
	s.event("stop requested")
	if kill != nil {
		kill()
	}
}

// remove stops the server for good. It does not wait for supervise: the caller holds the registry lock.
func (s *server) remove() {
	s.mu.Lock()
	if !s.removed {
		close(s.gone)
	}
	s.removed = true
	s.mu.Unlock()
	s.stop()
	s.nudge() // supervise may be waiting with no child to kill
}

func (s *server) start() {
	s.mu.Lock()
	if s.removed { // a dashboard start racing with the removal must not revive a server nobody supervises
		s.mu.Unlock()
		return
	}
	s.stopped, s.asleep, s.lastUsed = false, false, time.Now()
	s.mu.Unlock()
	s.event("start requested")
	s.nudge()
}

func (s *server) restart() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		s.start()
		return
	}
	kill := s.kill
	if kill != nil {
		s.manual = true
		s.unreadyLocked()
	}
	s.mu.Unlock()
	s.event("restart requested")
	if kill != nil {
		kill()
	} else {
		s.nudge() // in a crash backoff: now; asleep: stays asleep, the next request uses the new definition
	}
}

type serverStatus struct {
	Name        string                 `json:"name"`
	State       string                 `json:"state"`
	IdleTimeout string                 `json:"idleTimeout,omitempty"`
	Pid         int                    `json:"pid,omitempty"`
	Uptime      string                 `json:"uptime,omitempty"`
	Restarts    int                    `json:"restarts"`
	LastExit    string                 `json:"lastExit,omitempty"`
	Sessions    int                    `json:"sessions"`
	InFlight    int                    `json:"inFlight"`
	Errors      int64                  `json:"errors"`
	MemoryMB    float64                `json:"memoryMB"` // working set of the server's whole process tree
	CPU         float64                `json:"cpuPercent"`
	Calls       map[string]int64       `json:"calls"`
	Clients     map[string]clientCount `json:"clients"` // by clientInfo name (or User-Agent): calls and errors
}

// status must never expose serverDef: env may contain secrets.
func (s *server) status() serverStatus {
	// usage() may walk /proc (Linux): keep it outside s.mu so request routing is not blocked.
	s.mu.Lock()
	j := s.job
	s.mu.Unlock()
	var mem uint64
	var cpu time.Duration
	if j != nil {
		mem, cpu = j.usage()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 2026-07-28 clients have no session: their open listen streams are what shows them connected.
	st := serverStatus{Name: s.name, State: s.state, Pid: s.pid, Restarts: s.restarts, LastExit: s.lastExit,
		Sessions: len(s.sessions) + len(s.listeners), InFlight: len(s.pending), Errors: s.errors, Calls: map[string]int64{}, Clients: map[string]clientCount{}}
	if s.pid != 0 {
		st.Uptime = time.Since(s.startedAt).Round(time.Second).String()
	}
	if j != nil && j == s.job { // the child may have been replaced while usage() ran unlocked
		now := time.Now()
		prevCPU, prevAt := s.lastCPU, s.lastSample
		if prevAt.Before(s.startedAt) || cpu < prevCPU { // new child: average since its start
			prevCPU, prevAt, s.cpuPct = 0, s.startedAt, 0
		}
		// Samples closer than 1 s (two dashboards, an admin POST then a poll) would be noise: keep the last value.
		if el := now.Sub(prevAt); el >= time.Second {
			s.cpuPct = round1(100 * float64(cpu-prevCPU) / float64(el) / float64(runtime.NumCPU()))
			s.lastCPU, s.lastSample = cpu, now
		}
		st.CPU = s.cpuPct
		st.MemoryMB = round1(float64(mem) / (1 << 20))
	}
	if s.def.idleTimeout() > 0 {
		st.IdleTimeout = s.def.IdleTimeout
	}
	for k, v := range s.calls {
		st.Calls[k] = v
	}
	for k, v := range s.clients {
		st.Clients[k] = v
	}
	// Open sessions by clientInfo name: a client shows as connected even before its first counted call.
	count := func(sess *session) {
		if sess.client != "" {
			c := st.Clients[sess.client]
			c.Sessions++
			st.Clients[sess.client] = c
		}
	}
	for _, sess := range s.sessions {
		count(sess)
	}
	for sess := range s.listeners {
		count(sess)
	}
	return st
}

// setDef replaces the definition and reports whether the child must restart for it.
func (s *server) setDef(def serverDef) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sameChild(s.def, def) {
		// Instructions, optimize or callTimeout only: new sessions get the instructions from s.def, open ones keep theirs (MCP sends
		// them at initialize); the next tool response reads optimize.
		s.def = def
		return false
	}
	s.def = def
	clear(s.listCache) // another command or version may list other tools
	s.readOnly = nil   // and mark other tools read-only: nothing is replayed until its tools/list says
	s.ownIntent = nil  // and have other arguments
	// Not cleared: a non-nil initResult also tells the next child it is a respawn, which broadcasts list_changed.
	s.initStale = true
	if def.idleTimeout() == 0 {
		s.asleep = false // idle stop turned off: run again (the caller restarts, which nudges)
	}
	return true
}

// sameChild: a and b run the same child; they may differ in instructions, optimize, callTimeout and intent, which the relay
// applies itself.
func sameChild(a, b serverDef) bool {
	a.Instructions, b.Instructions = "", ""
	a.Optimize, b.Optimize, a.SpillBytes, b.SpillBytes = optimizeDef{}, optimizeDef{}, 0, 0
	a.CallTimeout, b.CallTimeout = "", ""
	a.Intent, b.Intent, a.IntentExclude, b.IntentExclude = "", "", nil, nil
	for _, d := range []*serverDef{&a, &b} { // "env": {} and no env start the same child (the dashboard drops empty ones)
		if len(d.Env) == 0 {
			d.Env = nil
		}
		if len(d.Args) == 0 {
			d.Args = nil
		}
	}
	return reflect.DeepEqual(a, b)
}

func (s *server) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }
