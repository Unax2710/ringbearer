package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- Child lifecycle ----

func (s *server) supervise() {
	backoff := time.Second
	for {
		s.mu.Lock()
		for s.removed || s.stopped || s.asleep {
			if s.removed { // reached once the child is gone, so its last lines are logged
				s.mu.Unlock()
				if c, ok := s.log.(io.Closer); ok {
					c.Close()
				}
				return
			}
			s.state = "idle"
			if s.stopped {
				s.state = "stopped"
			}
			s.mu.Unlock()
			<-s.wake
			s.mu.Lock()
		}
		s.mu.Unlock()

		started := time.Now()
		exit := s.runChild()

		s.mu.Lock()
		manual, stopped, giveUp := s.manual, s.stopped, false
		s.manual = false
		if !manual && !stopped {
			s.restarts++
			s.state = "restarting"
			select { // a stale nudge must not cut the backoff short: only a start/restart from now on does
			case <-s.wake:
			default:
			}
			// An idle-stop server that keeps crashing at the maximum backoff with no request for a minute has
			// nobody waiting (waitReady gives up after 60 s): back to sleep instead of restarting for no one.
			// The next request tries again.
			if s.def.idleTimeout() > 0 && backoff >= s.maxBackoff && time.Since(s.lastUsed) > time.Minute {
				s.asleep, giveUp = true, true
			}
		}
		s.mu.Unlock()
		if !manual && !stopped {
			activity.event(s.name, "crash", exit)
		}
		if manual || stopped || giveUp || time.Since(started) > time.Minute {
			backoff = time.Second
		}
		if giveUp {
			s.event("crashing with no client waiting, back to idle")
		}
		if manual || stopped || giveUp {
			continue
		}
		s.event("restarting in %s", backoff)
		select {
		case <-time.After(backoff):
		case <-s.wake: // admin start/restart: now, not after up to 60 s
		}
		backoff = min(2*backoff, s.maxBackoff)
	}
}

// runChild returns how the child ended, without a timestamp: the history's crash detail.
func (s *server) runChild() string {
	s.mu.Lock()
	def := s.def
	s.mu.Unlock()
	cmd, err := buildCmd(def)
	var stdin io.WriteCloser
	var stdout, stderr io.ReadCloser
	if err == nil {
		stdin, _ = cmd.StdinPipe() // can only fail if Stdin is already set
		stdout, _ = cmd.StdoutPipe()
		stderr, _ = cmd.StderrPipe()
		err = cmd.Start()
	}
	if err != nil {
		s.event("cannot start: %v", err)
		s.mu.Lock()
		s.lastExit = time.Now().Format(time.DateTime) + " cannot start: " + err.Error()
		s.mu.Unlock()
		return "cannot start: " + err.Error()
	}
	j := attachJob(cmd.Process)
	kill := j.kill
	dead := make(chan struct{})
	s.mu.Lock()
	s.stdin, s.kill, s.job = stdin, kill, j
	s.pid, s.startedAt = cmd.Process.Pid, time.Now()
	s.state = "starting"
	if s.initParams == nil {
		s.state = "waiting" // initialize waits for the first client, whose capabilities it takes over
	}
	ready, respawn := s.ready, s.initResult != nil
	// stop() or a config change came while s.kill was still nil: they could not reach this child.
	// An admin restart in that window needs nothing: this child is already a fresh one.
	abort := s.removed || s.stopped || !sameChild(s.def, def)
	if abort {
		s.manual = true // not a crash
	}
	s.mu.Unlock()
	s.event("started, pid %d", cmd.Process.Pid)
	activity.event(s.name, "start", "")
	if abort {
		kill()
	}

	go s.initialize(ready, dead, respawn)
	if idle := def.idleTimeout(); idle > 0 {
		go s.idleStop(idle, dead)
	}
	go s.watchHung(dead, kill)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.copyStderr(stderr) }()
	go func() { defer wg.Done(); s.readLoop(stdout) }()
	wg.Wait()
	err = cmd.Wait()
	kill()
	close(dead)

	s.mu.Lock()
	s.stdin, s.kill, s.job, s.pid = nil, nil, nil, 0
	s.unreadyLocked()
	failed := s.pending
	s.pending = map[int64]*pending{}
	for _, p := range failed {
		if p.sess != nil {
			delete(p.sess.byOrig, key(p.origID))
			// request() replays it once if it is a read-only tool call; anything else may have run (e.g. a database write).
			text := fmt.Sprintf("server %s stopped during the request (not replayed)", s.name)
			if p.tool {
				p.ch <- delivery{data: toolError(p.origID, text, p.modern), final: true, toolErr: true, stopped: true, text: errorText(text)}
			} else {
				p.ch <- delivery{data: errorMsg(p.origID, -32000, text), final: true, code: -32000, stopped: true, text: errorText(text)}
			}
		}
	}
	if s.state != "idle" { // only idleStop sets "idle" while a child runs: an idle stop is not an exit to report
		s.lastExit = time.Now().Format(time.DateTime) + " " + exitText(err)
		clear(s.listCache) // crash, restart or stop: the next child may list other things
	}
	s.mu.Unlock()
	s.event("stopped: %s, %d in-flight request(s) failed", exitText(err), len(failed))
	return exitText(err)
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// buildCmd replaces ${VAR} in the command, arguments and env with the relay's
// environment variables: secrets stay out of the config file.
func buildCmd(def serverDef) (*exec.Cmd, error) {
	var missing []string
	expand := func(v string) string {
		return envRef.ReplaceAllStringFunc(v, func(ref string) string {
			name := ref[2 : len(ref)-1]
			val, ok := os.LookupEnv(name)
			if !ok {
				missing = append(missing, name)
			}
			return val
		})
	}
	args := make([]string, len(def.Args))
	for i, a := range def.Args {
		args[i] = expand(a)
	}
	name, env := expand(def.Command), os.Environ()
	path, hasPath := "", false
	for k, v := range def.Env {
		v = expand(v)
		env = append(env, k+"="+v)
		if k == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(k, "PATH") {
			path, hasPath = v, true
		}
	}
	// exec.Command searches the relay's PATH: a server's own PATH (e.g. imported from Claude Desktop) is searched first.
	if hasPath && filepath.Base(name) == name {
		for _, dir := range filepath.SplitList(path) {
			if !filepath.IsAbs(dir) {
				continue // as exec.LookPath, which refuses a match in a relative directory (ErrDot)
			}
			// On a full path, LookPath only checks the file is executable, adding a PATHEXT extension on Windows.
			if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				name = p
				break
			}
		}
	}
	cmd := exec.Command(name, args...)
	cmd.Env = env
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing environment variable(s): %s", strings.Join(missing, ", "))
	}
	hideWindow(cmd)
	return cmd, nil
}

// idleStop stops the child once no client request has come for idle and none is in flight.
// Open sessions and streams do not keep it alive: the relay keeps them, and the next request
// starts a child re-initialized with the same shared params.
// Warning: a server that keeps state in memory between calls (e.g. plan then apply) loses it
// on an idle stop: keep idleTimeout off for it.
func (s *server) idleStop(idle time.Duration, dead chan struct{}) {
	t := time.NewTicker(idle / 4)
	defer t.Stop()
	for {
		select {
		case <-dead:
			return
		case <-t.C:
		}
		s.mu.Lock()
		if s.kill == nil || s.stopped || s.manual || s.state == "starting" || len(s.pending) > 0 || time.Since(s.lastUsed) < idle {
			s.mu.Unlock()
			continue
		}
		// Same lock as waitReady: a request either came before (lastUsed is fresh) or waits for the next child.
		s.asleep, s.manual, s.state = true, true, "idle"
		s.unreadyLocked()
		kill := s.kill
		s.mu.Unlock()
		s.event("idle, stopped")
		activity.event(s.name, "stop", "idle")
		kill()
		return
	}
}

// watchHung pings a child that has kept a client request waiting, and sent nothing at all on stdout, for hungAfter:
// a child with nothing to answer, or that still talks (replies, progress), is never pinged, and one ping at most is out.
// Any line from the child within pingTimeout, even an error, means alive. None means frozen (alive, but no longer
// reading or answering): kill, this child's own, ends it; supervise restarts it, and request() replays the read-only
// calls it held.
func (s *server) watchHung(dead chan struct{}, kill func()) {
	t := time.NewTicker(s.hungAfter / 4)
	defer t.Stop()
	var out chan struct{} // closed when the last ping's call returns
	for {
		select {
		case <-dead:
			return
		case <-t.C:
		}
		waiting := false
		s.mu.Lock()
		for _, p := range s.pending {
			if p.sess != nil && time.Since(p.sent) >= s.hungAfter { // client requests only: not initialize, not a ping
				waiting = true
			}
		}
		s.mu.Unlock()
		if !waiting || time.Since(time.Unix(0, s.heard.Load())) < s.hungAfter {
			continue
		}
		if out != nil {
			select {
			case <-out:
			default:
				continue // the last ping is still out
			}
		}
		pinged := time.Now().UnixNano()
		out = make(chan struct{})
		// Off this loop: a child that no longer reads its stdin can block the write itself.
		go func(out chan struct{}) { s.call(dead, "ping", nil); close(out) }(out)
		select {
		case <-out:
			continue
		case <-dead:
			return
		case <-time.After(s.pingTimeout):
		}
		if s.heard.Load() >= pinged {
			continue // no answer yet, but it talked meanwhile (progress, another reply): busy, not frozen
		}
		select {
		case <-dead: // ended meanwhile: not a frozen child
			return
		default:
		}
		s.event("no answer to a ping within %s, with a request waiting for over %s: frozen, killed", s.pingTimeout, s.hungAfter)
		activity.event(s.name, "hung", fmt.Sprintf("no answer to a ping within %s", s.pingTimeout))
		kill()
		return
	}
}

// unreadyLocked makes new requests wait for the next child. If the child was never ready,
// the channel stays the same: the next child will close it for the already waiting requests.
func (s *server) unreadyLocked() {
	select {
	case <-s.ready:
		s.ready = make(chan struct{})
	default:
	}
}

func exitText(err error) string {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return "code 0"
	case errors.As(err, &ee):
		return "code " + strconv.Itoa(ee.ExitCode())
	default:
		return err.Error()
	}
}

func (s *server) copyStderr(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if t := strings.TrimRight(line, "\r\n"); t != "" {
			s.logf("[stderr] %s", t)
		}
		if err != nil {
			return
		}
	}
}

func (s *server) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			s.heard.Store(time.Now().UnixNano()) // before fromChild: a ping's caller sees it once its reply is delivered
			s.fromChild(line)
		}
		if err != nil {
			return
		}
	}
}

// initialize initializes the child once, with the first client's params;
// later sessions get the cached result.
func (s *server) initialize(ready, dead chan struct{}, respawn bool) {
	select {
	case <-s.paramsSet:
	case <-dead:
		return
	}
	s.mu.Lock()
	params := s.initParams
	s.state = "starting"
	s.mu.Unlock()

	resp, err := s.call(dead, "initialize", params)
	if err != nil {
		s.event("initialize failed: %v", err)
		s.killChild()
		return
	}
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	json.Unmarshal(resp, &r)
	// A result that is not an object (null, a string...) is a broken server: sessions would get it as their own.
	var result msg
	if json.Unmarshal(r.Result, &result) != nil || result == nil {
		s.event("initialize rejected: error %s, result %s", r.Error, r.Result)
		s.killChild()
		return
	}
	s.write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

	s.mu.Lock()
	select {
	case <-dead:
		s.mu.Unlock()
		return
	default:
	}
	s.initResult, s.initStale = r.Result, false
	s.state = "ready"
	s.lastUsed = time.Now() // a slow start must not eat the idle time of the request that woke it
	close(ready)
	s.mu.Unlock()
	s.event("ready")
	activity.event(s.name, "ready", "")
	// Also after an idle stop: the server may have changed on disk meanwhile, and a re-list is cheap.
	if respawn {
		s.broadcastListChanged(r.Result)
	}
}

// call sends a request from the relay itself to the child.
func (s *server) call(dead chan struct{}, method string, params json.RawMessage) ([]byte, error) {
	p := &pending{ch: make(chan delivery, 1)}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.pending[id] = p
	s.mu.Unlock()
	m := msg{"jsonrpc": v2, "id": rawInt(id), "method": mustJSON(method)}
	if params != nil {
		m["params"] = params
	}
	if err := s.write(mustJSON(m)); err != nil {
		return nil, err
	}
	select {
	case d := <-p.ch:
		return d.data, nil
	case <-dead:
		return nil, errors.New("process stopped")
	case <-time.After(time.Minute):
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, errors.New("no response within 60 s")
	}
}

func (s *server) killChild() {
	s.mu.Lock()
	kill := s.kill
	s.mu.Unlock()
	if kill != nil {
		kill()
	}
}

func (s *server) write(data []byte) error { return s.writeTo(nil, data) }

// writeTo writes to the current child, or, when to is not nil, only if to is still its stdin (not a child started since).
func (s *server) writeTo(to io.Writer, data []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	w := s.stdin
	s.mu.Unlock()
	if w == nil || to != nil && w != to {
		return errors.New("process stopped")
	}
	_, err := w.Write(append(data, '\n'))
	return err
}
