package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// msg garde chaque membre JSON-RPC brut : le relais ne touche qu'aux id, aux jetons de progression
// et à initialize, donc méthodes inconnues, extensions et capacités passent telles quelles.
type msg map[string]json.RawMessage

var v2 = json.RawMessage(`"2.0"`)

type delivery struct {
	data  []byte
	final bool
}

// pending est une requête transmise à l'enfant et pas encore répondue.
type pending struct {
	sess    *session // nil pour l'initialize du relais lui-même
	origID  json.RawMessage
	origTok json.RawMessage
	// Tous les envois se font sous server.mu et la progression laisse toujours une place libre :
	// la réponse finale n'est jamais bloquée.
	ch chan delivery
}

type session struct {
	stream chan []byte      // flux GET ouvert, nil sinon
	byOrig map[string]int64 // id de requête du client -> id du relais, pour l'annulation
}

type server struct {
	name string
	def  serverDef
	log  io.Writer

	wmu sync.Mutex // sérialise les écritures sur le stdin de l'enfant

	mu         sync.Mutex
	stdin      io.Writer
	kill       func()
	ready      chan struct{} // fermé quand l'enfant courant a répondu à initialize
	initParams json.RawMessage
	paramsSet  chan struct{} // fermé quand le premier client a fourni ses paramètres initialize
	initResult json.RawMessage
	nextID     int64
	pending    map[int64]*pending
	sessions   map[string]*session
	stopped    bool // arrêté via l'API d'admin
	manual     bool // relance demandée via l'API d'admin, pas un crash
	wake       chan struct{}

	state      string
	pid        int
	job        *job
	startedAt  time.Time
	restarts   int
	lastExit   string
	calls      map[string]int64
	errors     int64
	lastCPU    time.Duration // dernier relevé, pour calculer le % CPU entre deux appels à status
	lastSample time.Time

	logPath string // pour /admin/logs ; vide dans les tests
}

func newServer(name string, def serverDef, logw io.Writer) *server {
	return &server{
		name: name, def: def, log: logw,
		ready: make(chan struct{}), paramsSet: make(chan struct{}), wake: make(chan struct{}, 1),
		pending: map[int64]*pending{}, sessions: map[string]*session{}, calls: map[string]int64{},
		state: "starting",
	}
}

func (s *server) logf(format string, a ...any) {
	fmt.Fprintf(s.log, "%s %s\n", time.Now().Format("2006-01-02 15:04:05.000"), fmt.Sprintf(format, a...))
}

// event note aussi l'événement dans relay.log : le journal du serveur, rempli par son stderr,
// peut tourner en quelques jours et emporter l'historique des crashs.
func (s *server) event(format string, a ...any) {
	s.logf(format, a...)
	log.Printf("[%s] %s", s.name, fmt.Sprintf(format, a...))
}

// ---- Cycle de vie de l'enfant ----

func (s *server) supervise() {
	backoff := time.Second
	for {
		s.mu.Lock()
		for s.stopped {
			s.state = "stopped"
			s.mu.Unlock()
			<-s.wake
			s.mu.Lock()
		}
		s.mu.Unlock()

		started := time.Now()
		s.runChild()

		s.mu.Lock()
		manual, stopped := s.manual, s.stopped
		s.manual = false
		if !manual && !stopped {
			s.restarts++
			s.state = "restarting"
		}
		s.mu.Unlock()
		if manual || stopped || time.Since(started) > time.Minute {
			backoff = time.Second
		}
		if manual || stopped {
			continue
		}
		s.event("relance dans %s", backoff)
		time.Sleep(backoff)
		backoff = min(2*backoff, time.Minute)
	}
}

func (s *server) runChild() {
	s.mu.Lock()
	def := s.def
	s.mu.Unlock()
	cmd, err := buildCmd(def)
	var stdin io.WriteCloser
	var stdout, stderr io.ReadCloser
	if err == nil {
		stdin, _ = cmd.StdinPipe() // ne peut échouer que si Stdin est déjà fixé
		stdout, _ = cmd.StdoutPipe()
		stderr, _ = cmd.StderrPipe()
		err = cmd.Start()
	}
	if err != nil {
		s.event("lancement impossible : %v", err)
		s.mu.Lock()
		s.lastExit = time.Now().Format(time.DateTime) + " lancement impossible : " + err.Error()
		s.mu.Unlock()
		return
	}
	j := attachJob(cmd.Process)
	kill := j.kill
	dead := make(chan struct{})
	s.mu.Lock()
	s.stdin, s.kill, s.job = stdin, kill, j
	s.pid, s.startedAt = cmd.Process.Pid, time.Now()
	s.state = "starting"
	if s.initParams == nil {
		s.state = "waiting" // initialize attend le premier client, dont il reprend les capacités
	}
	ready, respawn := s.ready, s.initResult != nil
	s.mu.Unlock()
	s.event("démarré, pid %d", cmd.Process.Pid)

	go s.initialize(ready, dead, respawn)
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
			// Jamais rejouée : la requête a pu s'exécuter (ex. une écriture en base).
			p.ch <- delivery{errorMsg(p.origID, -32000, fmt.Sprintf("le serveur %s s'est arrêté pendant la requête (non rejouée)", s.name)), true}
		}
	}
	s.lastExit = time.Now().Format(time.DateTime) + " " + exitText(err)
	s.mu.Unlock()
	s.event("arrêté : %s, %d requête(s) en cours en échec", exitText(err), len(failed))
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// buildCmd remplace les ${VAR} de la commande, des arguments et de l'env par les variables
// d'environnement du relais : les secrets restent hors du fichier de config.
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
	cmd := exec.Command(expand(def.Command), args...)
	cmd.Env = os.Environ()
	for k, v := range def.Env {
		cmd.Env = append(cmd.Env, k+"="+expand(v))
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("variable(s) d'environnement absente(s) : %s", strings.Join(missing, ", "))
	}
	hideWindow(cmd)
	return cmd, nil
}

// unreadyLocked fait attendre le prochain enfant aux nouvelles requêtes. Si l'enfant n'a jamais été prêt,
// le canal reste le même : le prochain enfant le fermera pour les requêtes déjà en attente.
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
			s.fromChild(line)
		}
		if err != nil {
			return
		}
	}
}

// initialize initialise l'enfant une seule fois, avec les paramètres du premier client ;
// les sessions suivantes reçoivent le résultat mis en cache.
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
		s.event("initialize en échec : %v", err)
		s.killChild()
		return
	}
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	json.Unmarshal(resp, &r)
	if r.Result == nil {
		s.event("initialize refusé : %s", r.Error)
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
	s.initResult = r.Result
	s.state = "ready"
	close(ready)
	s.mu.Unlock()
	s.event("prêt")
	if respawn {
		s.broadcastListChanged(r.Result)
	}
}

// call envoie une requête du relais lui-même à l'enfant.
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
		return nil, errors.New("processus arrêté")
	case <-time.After(time.Minute):
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, errors.New("pas de réponse en 60 s")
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

func (s *server) write(data []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	w := s.stdin
	s.mu.Unlock()
	if w == nil {
		return errors.New("processus arrêté")
	}
	_, err := w.Write(append(data, '\n'))
	return err
}

// ---- Messages venant de l'enfant ----

func (s *server) fromChild(line []byte) {
	var m msg
	if err := json.Unmarshal(line, &m); err != nil {
		s.logf("[stdout non JSON] %s", line)
		return
	}
	method := str(m["method"])
	_, hasID := m["id"]
	switch {
	case method != "" && hasID:
		s.answerChild(m, method)
	case method == "notifications/progress":
		s.routeProgress(m)
	case method == "notifications/cancelled":
		// le relais ne transmet aucune requête de l'enfant : rien à annuler côté client
	case method != "":
		s.broadcast(mustJSON(m)) // list_changed, logs, resources/updated : toutes les sessions
	case hasID:
		s.childResponse(m)
	}
}

// answerChild répond aux requêtes de l'enfant vers le client. Un enfant partagé ne peut pas
// s'adresser à « son » client : le relais répond au ping et refuse le reste.
func (s *server) answerChild(m msg, method string) {
	if method == "ping" {
		s.write(mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)}))
		return
	}
	s.logf("requête du serveur refusée : %s", method)
	s.write(errorMsg(m["id"], -32601, method+" n'est pas disponible via le relais partagé"))
}

func (s *server) childResponse(m msg) {
	var id int64
	if json.Unmarshal(m["id"], &id) != nil {
		s.logf("réponse avec un id inconnu : %s", m["id"])
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if p == nil {
		return // requête abandonnée (délai dépassé)
	}
	delete(s.pending, id)
	var result struct {
		IsError bool `json:"isError"` // échec d'outil : renvoyé comme résultat, pas comme erreur JSON-RPC
	}
	json.Unmarshal(m["result"], &result)
	if _, isErr := m["error"]; isErr || result.IsError {
		s.errors++
	}
	if p.sess != nil {
		delete(p.sess.byOrig, key(p.origID))
		m["id"] = p.origID
	}
	p.ch <- delivery{mustJSON(m), true}
}

func (s *server) routeProgress(m msg) {
	var params msg
	var id int64
	if json.Unmarshal(m["params"], &params) != nil || json.Unmarshal(params["progressToken"], &id) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if p == nil || p.sess == nil {
		return
	}
	params["progressToken"] = p.origTok
	m["params"] = mustJSON(params)
	if len(p.ch) < cap(p.ch)-1 {
		p.ch <- delivery{data: mustJSON(m)}
	}
}

func (s *server) broadcastListChanged(result json.RawMessage) {
	var r struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	json.Unmarshal(result, &r)
	for _, k := range []string{"tools", "prompts", "resources"} {
		if r.Capabilities[k] != nil {
			s.broadcast([]byte(`{"jsonrpc":"2.0","method":"notifications/` + k + `/list_changed"}`))
		}
	}
}

func (s *server) broadcast(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		s.toStreamLocked(sess, data)
	}
}

func (s *server) toStreamLocked(sess *session, data []byte) {
	if sess.stream == nil {
		return // pas de flux GET ouvert : la spec autorise à ne pas livrer
	}
	select {
	case sess.stream <- data:
	default:
		s.logf("flux d'une session plein, notification perdue")
	}
}

// ---- HTTP (Streamable HTTP) ----

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.post(w, r)
	case http.MethodGet:
		s.get(w, r)
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.sessions, r.Header.Get("Mcp-Session-Id"))
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *server) session(r *http.Request) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[r.Header.Get("Mcp-Session-Id")]
}

func (s *server) post(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body = bytes.TrimSpace(body)
	// shortcut: les lots JSON-RPC (retirés de MCP au 2025-06-18) sont refusés ; à ajouter si un client en envoie encore.
	if len(body) > 0 && body[0] == '[' {
		http.Error(w, "lot JSON-RPC non supporté", http.StatusBadRequest)
		return
	}
	var m msg
	if err := json.Unmarshal(body, &m); err != nil {
		http.Error(w, "JSON invalide", http.StatusBadRequest)
		return
	}
	method := str(m["method"])
	_, hasID := m["id"]
	if method == "initialize" {
		s.initializeSession(w, r, m)
		return
	}
	sess := s.session(r)
	if sess == nil {
		// 404 : le client ouvre une nouvelle session (ex. après un redémarrage du relais)
		s.logf("requête sans session valide refusée : %s (protocole %q)", method, r.Header.Get("Mcp-Protocol-Version"))
		http.Error(w, "session inconnue", http.StatusNotFound)
		return
	}
	switch {
	case !hasID || method == "":
		s.clientNotification(sess, m, method)
		w.WriteHeader(http.StatusAccepted)
	case method == "ping":
		writeJSON(w, msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)})
	default:
		s.request(w, r, sess, m, method)
	}
}

func (s *server) initializeSession(w http.ResponseWriter, r *http.Request, m msg) {
	s.mu.Lock()
	if s.initParams == nil {
		s.initParams = sharedParams(m["params"])
		close(s.paramsSet)
		s.logf("paramètres initialize retenus : %s (protocole HTTP %q)", s.initParams, r.Header.Get("Mcp-Protocol-Version"))
	}
	s.mu.Unlock()
	if err := s.waitReady(r.Context()); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Write(errorMsg(m["id"], -32000, err.Error()))
		return
	}
	b := make([]byte, 16)
	rand.Read(b)
	id := hex.EncodeToString(b)
	s.mu.Lock()
	result := s.initResult
	s.sessions[id] = &session{byOrig: map[string]int64{}}
	s.calls["initialize"]++
	s.mu.Unlock()
	var asked struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	json.Unmarshal(m["params"], &asked)
	s.logf("nouvelle session, protocole demandé %s", asked.ProtocolVersion)
	w.Header().Set("Mcp-Session-Id", id)
	writeJSON(w, msg{"jsonrpc": v2, "id": m["id"], "result": result})
}

// sharedParams retire les capacités client propres à UN client : un enfant partagé qui demanderait
// roots/list obtiendrait le dossier d'une seule session (un serveur de fichiers s'y enfermerait).
func sharedParams(raw json.RawMessage) json.RawMessage {
	var params, caps msg
	if json.Unmarshal(raw, &params) != nil || json.Unmarshal(params["capabilities"], &caps) != nil {
		return raw
	}
	delete(caps, "roots")
	delete(caps, "sampling")
	delete(caps, "elicitation")
	params["capabilities"] = mustJSON(caps)
	// L'enfant est initialisé une seule fois pour tous : on fixe une version que tous les modes de
	// Claude Code acceptent, au lieu de celle du premier client venu.
	// shortcut: version figée ; la rendre configurable si un client exige plus récent (ex. skills MCP en 2026-07-28).
	params["protocolVersion"] = json.RawMessage(`"2025-11-25"`)
	return mustJSON(params)
}

func (s *server) clientNotification(sess *session, m msg, method string) {
	switch method {
	case "", "notifications/initialized":
		// réponse à une requête de l'enfant (jamais transmise) ou enfant déjà initialisé par le relais
		return
	case "notifications/cancelled":
		var params msg
		json.Unmarshal(m["params"], &params)
		s.mu.Lock()
		id, ok := sess.byOrig[key(params["requestId"])]
		s.mu.Unlock()
		if !ok {
			return
		}
		params["requestId"] = rawInt(id)
		m["params"] = mustJSON(params)
	}
	s.write(mustJSON(m)) // enfant arrêté : rien à notifier, l'erreur est ignorée
}

func (s *server) request(w http.ResponseWriter, r *http.Request, sess *session, m msg, method string) {
	p, err := s.forward(r.Context(), sess, m, method)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Write(errorMsg(m["id"], -32000, err.Error()))
		return
	}
	sse := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flush(w)
	}
	keep := time.NewTicker(20 * time.Second) // garde vivantes les requêtes longues (run_select jusqu'à 300 s)
	defer keep.Stop()
	for {
		select {
		case d := <-p.ch:
			switch {
			case sse:
				writeEvent(w, d.data)
			case d.final:
				w.Header().Set("Content-Type", "application/json")
				w.Write(d.data)
			default:
				s.mu.Lock()
				s.toStreamLocked(sess, d.data)
				s.mu.Unlock()
			}
			if d.final {
				return
			}
		case <-keep.C:
			if sse {
				io.WriteString(w, ": keepalive\n\n")
				flush(w)
			}
		case <-r.Context().Done():
			// Une connexion coupée n'est pas une annulation (spec MCP) : l'enfant finit, sa réponse est ignorée.
			return
		}
	}
}

func (s *server) forward(ctx context.Context, sess *session, m msg, method string) (*pending, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	p := &pending{sess: sess, origID: m["id"], ch: make(chan delivery, 32)}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	p.origTok = rewriteProgressToken(m, id)
	m["id"] = rawInt(id)
	s.pending[id] = p
	sess.byOrig[key(p.origID)] = id
	s.count(method, m)
	s.mu.Unlock()
	if err := s.write(mustJSON(m)); err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		delete(sess.byOrig, key(p.origID))
		s.mu.Unlock()
		return nil, fmt.Errorf("serveur %s indisponible : %v", s.name, err)
	}
	return p, nil
}

// rewriteProgressToken remplace le jeton de progression du client par l'id du relais : deux sessions
// peuvent utiliser le même jeton. Renvoie le jeton d'origine, nil s'il n'y en a pas.
func rewriteProgressToken(m msg, id int64) json.RawMessage {
	var params, meta msg
	if json.Unmarshal(m["params"], &params) != nil || json.Unmarshal(params["_meta"], &meta) != nil || meta["progressToken"] == nil {
		return nil
	}
	orig := meta["progressToken"]
	meta["progressToken"] = rawInt(id)
	params["_meta"] = mustJSON(meta)
	m["params"] = mustJSON(params)
	return orig
}

func (s *server) count(method string, m msg) {
	if method == "tools/call" {
		var p struct {
			Name string `json:"name"`
		}
		json.Unmarshal(m["params"], &p)
		method += ":" + p.Name
	}
	s.calls[method]++
}

func (s *server) waitReady(ctx context.Context) error {
	s.mu.Lock()
	ready, stopped := s.ready, s.stopped
	s.mu.Unlock()
	if stopped {
		return fmt.Errorf("serveur %s arrêté (maintenance)", s.name)
	}
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Minute):
		return fmt.Errorf("serveur %s pas prêt après 60 s", s.name)
	}
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "session inconnue", http.StatusNotFound)
		return
	}
	ch := make(chan []byte, 64)
	s.mu.Lock()
	sess.stream = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if sess.stream == ch {
			sess.stream = nil
		}
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flush(w)
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	for {
		select {
		case d := <-ch:
			writeEvent(w, d)
		case <-keep.C:
			io.WriteString(w, ": keepalive\n\n")
			flush(w)
		case <-r.Context().Done():
			return
		}
	}
}

// ---- Admin ----

func (s *server) stop() {
	s.mu.Lock()
	s.stopped = true
	s.state = "stopped"
	kill := s.kill
	s.unreadyLocked()
	s.mu.Unlock()
	s.event("arrêt demandé")
	if kill != nil {
		kill()
	}
}

func (s *server) start() {
	s.mu.Lock()
	s.stopped = false
	s.mu.Unlock()
	s.event("démarrage demandé")
	select {
	case s.wake <- struct{}{}:
	default:
	}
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
	s.event("relance demandée")
	if kill != nil {
		kill()
	}
}

type serverStatus struct {
	Name     string           `json:"name"`
	State    string           `json:"state"`
	Pid      int              `json:"pid,omitempty"`
	Uptime   string           `json:"uptime,omitempty"`
	Restarts int              `json:"restarts"`
	LastExit string           `json:"lastExit,omitempty"`
	Sessions int              `json:"sessions"`
	InFlight int              `json:"inFlight"`
	Errors   int64            `json:"errors"`
	MemoryMB float64          `json:"memoryMB"` // working set de tout l'arbre de processus du serveur
	CPU      float64          `json:"cpuPercent"`
	Calls    map[string]int64 `json:"calls"`
}

// status ne doit jamais exposer serverDef : l'env peut contenir des secrets.
func (s *server) status() serverStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := serverStatus{Name: s.name, State: s.state, Pid: s.pid, Restarts: s.restarts, LastExit: s.lastExit,
		Sessions: len(s.sessions), InFlight: len(s.pending), Errors: s.errors, Calls: map[string]int64{}}
	if s.pid != 0 {
		st.Uptime = time.Since(s.startedAt).Round(time.Second).String()
	}
	if s.job != nil {
		mem, cpu := s.job.usage()
		now := time.Now()
		prevCPU, prevAt := s.lastCPU, s.lastSample
		if prevAt.Before(s.startedAt) || cpu < prevCPU { // nouvel enfant : moyenne depuis son démarrage
			prevCPU, prevAt = 0, s.startedAt
		}
		if el := now.Sub(prevAt); el > 0 {
			st.CPU = round1(100 * float64(cpu-prevCPU) / float64(el) / float64(runtime.NumCPU()))
		}
		s.lastCPU, s.lastSample = cpu, now
		st.MemoryMB = round1(float64(mem) / (1 << 20))
	}
	for k, v := range s.calls {
		st.Calls[k] = v
	}
	return st
}

// setDef remplace la définition et dit si elle a changé.
func (s *server) setDef(def serverDef) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reflect.DeepEqual(s.def, def) {
		return false
	}
	s.def = def
	return true
}

func (s *server) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

// ---- Petits utilitaires JSON / SSE ----

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // invariant : on ne sérialise que du JSON déjà validé par Unmarshal
	}
	return b
}

func rawInt(n int64) json.RawMessage { return json.RawMessage(strconv.FormatInt(n, 10)) }

func str(raw json.RawMessage) string {
	var v string
	json.Unmarshal(raw, &v)
	return v
}

// key normalise un id JSON-RPC (1 et "1" restent distincts).
func key(raw json.RawMessage) string {
	var b bytes.Buffer
	json.Compact(&b, raw)
	return b.String()
}

func errorMsg(id json.RawMessage, code int, text string) []byte {
	if id == nil {
		id = json.RawMessage("null")
	}
	return mustJSON(msg{"jsonrpc": v2, "id": id, "error": mustJSON(map[string]any{"code": code, "message": text})})
}

func writeEvent(w http.ResponseWriter, data []byte) {
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
	flush(w)
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
