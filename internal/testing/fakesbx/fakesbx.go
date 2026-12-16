// Package fakesbx is a fake sandbox daemon that serves the subset of the /v0
// API sbx-ahp uses, so tests run the real SDK against it. The JSON shapes and
// the interact protocol follow the SDK's own test fakes
// (github.com/docker/sandbox-sdk, Apache-2.0).
package fakesbx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/cdupuis/sbx-ahp/internal/kitacp"
)

// AllFeatures are the actions the fake serves by default.
var AllFeatures = []string{
	"feature.get", "sandbox.list", "sandbox.get", "process.exec", "process.start", "process.get",
	"process.list", "process.signal", "process.interact", "sandbox.renew_timeout", "sandbox.start",
}

// Proc is a running fake process as its Program sees it.
type Proc struct {
	SandboxID  string
	Argv       []string
	Env        map[string]string
	WorkingDir string
	PTY        bool
	Stdin      io.Reader
	// Stdout writes the stdout stream, or the pty stream on a PTY.
	Stdout io.Writer
	Stderr io.Writer
	// Done is closed when the process receives term, hup or kill.
	Done    <-chan struct{}
	Resized <-chan [2]int // rows, cols
}

// Program runs a fake process and returns its exit code.
type Program func(p *Proc) int

// ExecResult is the answer to an exec request.
type ExecResult struct {
	Stdout     []byte
	ExitCode   int
	Incomplete bool
	// Status, when not zero, answers with that HTTP error instead.
	Status int
	Code   string
	Reason string
}

// Sandbox is one fake sandbox.
type Sandbox struct {
	ID, Name   string
	Status     string
	Digests    []string
	Kits       map[string][]byte // stem -> descriptor
	WorkingDir string
	Renewals   []int
	// NoProcesses refuses process starts as Docker Next does.
	NoProcesses bool
	// StopBeforeCommand simulates the sandbox stopping just before the named
	// executable is admitted, after discovery has already completed.
	StopBeforeCommand string
}

// Started records a process start request.
type Started struct {
	SandboxID  string
	ProcessID  string
	Argv       []string
	Env        map[string]string
	WorkingDir string
	Tag        string
	Label      string
	PTY        bool
}

// SignalRecord records a signal request.
type SignalRecord struct {
	SandboxID, ProcessID, Signal string
}

// Daemon is the fake daemon.
type Daemon struct {
	t           *testing.T
	RunningOnly bool

	mu             sync.Mutex
	sandboxes      map[string]*Sandbox
	features       map[string]bool
	featuresStatus int
	listFails      bool
	procs          map[string]*process
	nextPID        int
	started        []Started
	signals        []SignalRecord
	listRequests   int
	execs          int
	starts         map[string]int

	// Exec answers exec requests; nil runs the discovery script against the
	// sandbox's kits.
	Exec func(sb *Sandbox, argv []string) ExecResult
	// Programs chooses the program of a started process; nil makes every
	// process a shell that echoes.
	Programs func(sandboxID string, argv []string) Program
}

// New returns a daemon that serves every feature.
func New(t *testing.T) *Daemon {
	d := &Daemon{t: t, sandboxes: map[string]*Sandbox{}, features: map[string]bool{}, procs: map[string]*process{}}
	for _, f := range AllFeatures {
		d.features[f] = true
	}
	return d
}

// ServeUnix serves the daemon on a Unix socket and returns its path.
func (d *Daemon) ServeUnix() string {
	dir, err := os.MkdirTemp("", "sbxahp")
	if err != nil {
		d.t.Fatal(err)
	}
	path := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		d.t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(d)
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	d.t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		os.RemoveAll(dir)
	})
	return path
}

// ServeTLS serves the daemon over HTTPS, as the cloud API.
func (d *Daemon) ServeTLS() *httptest.Server {
	srv := httptest.NewTLSServer(d)
	d.t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

// AddSandbox adds or replaces a sandbox.
func (d *Daemon) AddSandbox(sb Sandbox) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sb.Status == "" {
		sb.Status = "running"
	}
	if sb.WorkingDir == "" {
		sb.WorkingDir = "/work"
	}
	copy := sb
	d.sandboxes[sb.ID] = &copy
}

// SetStatus changes a sandbox's status.
func (d *Daemon) SetStatus(id, status string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sandboxes[id].Status = status
}

// SetKits replaces a sandbox's kits and digests.
func (d *Daemon) SetKits(id string, kits map[string][]byte, digests ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sandboxes[id].Kits = kits
	d.sandboxes[id].Digests = digests
}

// RemoveSandbox deletes a sandbox.
func (d *Daemon) RemoveSandbox(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.sandboxes, id)
}

// Renewals returns the renew-timeout requests of a sandbox, in seconds.
func (d *Daemon) Renewals(id string) []int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.sandboxes[id].Renewals)
}

// RemoveFeature stops serving an action.
func (d *Daemon) RemoveFeature(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.features, name)
}

// SetFeaturesStatus makes /v0/features answer with an HTTP error.
func (d *Daemon) SetFeaturesStatus(status int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.featuresStatus = status
}

// FailList makes GET /v0/sandboxes fail.
func (d *Daemon) FailList(fail bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.listFails = fail
}

// Started returns every process start, in order.
func (d *Daemon) Started() []Started {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.started)
}

// Signals returns every signal request, in order.
func (d *Daemon) Signals() []SignalRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.signals)
}

// ProcessListRequests counts process list requests.
func (d *Daemon) ProcessListRequests() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.listRequests
}

// Running returns the ids of a sandbox's running processes with a tag.
func (d *Daemon) Running(sandboxID, tag string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for id, p := range d.procs {
		p.mu.Lock()
		exited := p.exited
		p.mu.Unlock()
		if p.sandboxID == sandboxID && p.tag == tag && !exited {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// DropInteract closes every open interact connection of a process without a
// close handshake, as a network failure would.
func (d *Daemon) DropInteract(processID string) {
	d.mu.Lock()
	p := d.procs[processID]
	d.mu.Unlock()
	if p == nil {
		return
	}
	p.mu.Lock()
	conns := slices.Clone(p.conns)
	p.mu.Unlock()
	for _, c := range conns {
		c.CloseNow()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, reason, message string) {
	e := map[string]any{"code": code, "message": message}
	if reason != "" {
		e["details"] = map[string]string{"reason": reason}
	}
	writeJSON(w, status, map[string]any{"error": e, "_info": "fake"})
}

func (d *Daemon) sandboxJSON(sb *Sandbox) map[string]any {
	var kits []map[string]any
	for _, digest := range sb.Digests {
		kits = append(kits, map[string]any{"ref": "oci://docker.io/fake/kit", "digest": digest, "kind": "mixin"})
	}
	stems := make([]string, 0, len(sb.Kits))
	for stem := range sb.Kits {
		stems = append(stems, stem)
	}
	sort.Strings(stems)
	for _, stem := range stems {
		kits = append(kits, map[string]any{"ref": "oci://docker.io/sbx/" + stem, "name": stem, "kind": "mixin"})
	}
	m := map[string]any{"id": sb.ID, "status": sb.Status, "display_name": sb.Name, "etag": "e1", "_info": "fake"}
	if kits != nil {
		m["kits"] = kits
	}
	return m
}

func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	suffix, strict := strings.CutPrefix(path, "/v0/running-only/")
	if strict && d.RunningOnly {
		path = "/v0/" + suffix
	}
	parts := strings.Split(strings.TrimPrefix(path, "/v0/"), "/")
	if d.RunningOnly && !strict && len(parts) >= 3 && parts[0] == "sandboxes" &&
		(parts[2] == "exec" || parts[2] == "processes") {
		d.t.Errorf("strict gateway used the regular process route: %s %s", r.Method, path)
		http.Error(w, "use the running-only process API", http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == http.MethodGet && path == "/v0/features":
		d.serveFeatures(w)
	case r.Method == http.MethodGet && path == "/v0/sandboxes":
		d.serveList(w)
	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodGet:
		d.serveSandbox(w, parts[1])
	case len(parts) == 3 && parts[2] == "exec" && r.Method == http.MethodPost:
		d.serveExec(w, r, parts[1])
	case len(parts) == 3 && parts[2] == "start" && r.Method == http.MethodPost:
		d.serveStartSandbox(w, parts[1])
	case len(parts) == 3 && parts[2] == "renew-timeout" && r.Method == http.MethodPost:
		d.serveRenew(w, r, parts[1])
	case len(parts) == 3 && parts[2] == "processes" && r.Method == http.MethodPost:
		d.serveStart(w, r, parts[1])
	case len(parts) == 3 && parts[2] == "processes" && r.Method == http.MethodGet:
		d.serveProcessList(w, r, parts[1])
	case len(parts) == 4 && parts[2] == "processes" && r.Method == http.MethodGet:
		d.serveProcess(w, parts[1], parts[3])
	case len(parts) == 5 && parts[4] == "signal" && r.Method == http.MethodPost:
		d.serveSignal(w, r, parts[1], parts[3])
	case len(parts) == 5 && parts[4] == "interact":
		d.serveInteract(w, r, parts[1], parts[3])
	default:
		writeError(w, http.StatusNotFound, "not_found", "", "no route "+r.Method+" "+r.URL.Path)
	}
}

func (d *Daemon) serveFeatures(w http.ResponseWriter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.featuresStatus != 0 {
		code := "unavailable"
		if d.featuresStatus == http.StatusUnauthorized {
			code = "unauthenticated"
		}
		writeError(w, d.featuresStatus, code, "", "not signed in to Docker")
		return
	}
	actions := map[string]any{}
	for name := range d.features {
		actions[name] = map[string]any{"served": true}
	}
	writeJSON(w, http.StatusOK, map[string]any{"etag": "rev-1", "actions": actions, "_info": "fake"})
}

func (d *Daemon) serveList(w http.ResponseWriter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listFails {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "", "list is down")
		return
	}
	list := []map[string]any{}
	ids := make([]string, 0, len(d.sandboxes))
	for id := range d.sandboxes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		list = append(list, d.sandboxJSON(d.sandboxes[id]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sandboxes": list, "total_count": len(list), "_info": "fake"})
}

func (d *Daemon) serveSandbox(w http.ResponseWriter, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sb := d.sandboxes[id]
	if sb == nil {
		writeError(w, http.StatusNotFound, "not_found", "", "no sandbox")
		return
	}
	writeJSON(w, http.StatusOK, d.sandboxJSON(sb))
}

func (d *Daemon) runningSandbox(w http.ResponseWriter, id string) (*Sandbox, bool) {
	sb := d.sandboxes[id]
	if sb == nil {
		writeError(w, http.StatusNotFound, "not_found", "", "no sandbox")
		return nil, false
	}
	if sb.Status != "running" {
		writeError(w, http.StatusConflict, "failed_precondition", "SANDBOX_NOT_RUNNING", "the sandbox is not running")
		return nil, false
	}
	return sb, true
}

// DiscoveryOutput frames a sandbox's kits as the discovery script does.
func DiscoveryOutput(sb *Sandbox) []byte {
	var b []byte
	b = append(b, sb.WorkingDir...)
	b = append(b, 0)
	stems := make([]string, 0, len(sb.Kits))
	for stem := range sb.Kits {
		stems = append(stems, stem)
	}
	sort.Strings(stems)
	for _, stem := range stems {
		b = append(b, 0)
		b = append(b, kitacp.KitRoot+"/"+stem+"/kit.yaml"...)
		b = append(b, 0)
		b = append(b, sb.Kits[stem]...)
	}
	return append(b, 0, 0)
}

func (d *Daemon) serveExec(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Cmd []string `json:"cmd"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	d.mu.Lock()
	d.execs++
	sb, ok := d.runningSandbox(w, id)
	if !ok {
		d.mu.Unlock()
		return
	}
	snapshot := *sb
	execFn := d.Exec
	d.mu.Unlock()
	var res ExecResult
	if execFn != nil {
		res = execFn(&snapshot, req.Cmd)
	} else if slices.Equal(req.Cmd, kitacp.Argv(kitacp.KitRoot)) {
		res = ExecResult{Stdout: DiscoveryOutput(&snapshot)}
	} else {
		res = ExecResult{ExitCode: 127}
	}
	if res.Status != 0 {
		writeError(w, res.Status, res.Code, res.Reason, "exec failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exit_code": res.ExitCode, "stdout": res.Stdout, "stderr": []byte{}, "incomplete": res.Incomplete, "_info": "fake",
	})
}

// SandboxStarts counts start requests for a sandbox.
func (d *Daemon) SandboxStarts(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.starts[id]
}

func (d *Daemon) serveStartSandbox(w http.ResponseWriter, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sb := d.sandboxes[id]
	if sb == nil {
		writeError(w, http.StatusNotFound, "not_found", "", "no sandbox")
		return
	}
	if d.starts == nil {
		d.starts = map[string]int{}
	}
	d.starts[id]++
	sb.Status = "running"
	writeJSON(w, http.StatusOK, d.sandboxJSON(sb))
}

func (d *Daemon) serveRenew(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		TimeoutSeconds int `json:"timeout_seconds"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	d.mu.Lock()
	defer d.mu.Unlock()
	sb, ok := d.runningSandbox(w, id)
	if !ok {
		return
	}
	sb.Renewals = append(sb.Renewals, req.TimeoutSeconds)
	writeJSON(w, http.StatusOK, d.sandboxJSON(sb))
}

type process struct {
	d         *Daemon
	id        string
	sandboxID string
	tag       string
	label     string
	pty       bool

	stdinW *io.PipeWriter
	done   chan struct{} // closed on term, hup or kill
	resize chan [2]int

	mu       sync.Mutex
	chunks   []chunk
	exited   bool
	exitCode int
	changed  chan struct{}
	conns    []*websocket.Conn
	doneOnce sync.Once
}

type chunk struct {
	stream string
	data   []byte
}

func (p *process) notify() {
	close(p.changed)
	p.changed = make(chan struct{})
}

type streamWriter struct {
	p      *process
	stream string
}

func (s streamWriter) Write(b []byte) (int, error) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	if s.p.exited {
		return 0, io.ErrClosedPipe
	}
	s.p.chunks = append(s.p.chunks, chunk{stream: s.stream, data: slices.Clone(b)})
	s.p.notify()
	return len(b), nil
}

func (p *process) exit(code int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited {
		return
	}
	p.exited = true
	p.exitCode = code
	p.notify()
	p.stdinW.CloseWithError(io.ErrClosedPipe)
}

func (p *process) json() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := map[string]any{"id": p.id, "label": p.label, "status": "running", "last_stream_sequence": strconv.Itoa(len(p.chunks)), "_info": "fake"}
	if p.tag != "" {
		m["tag"] = p.tag
	}
	if p.exited {
		m["status"] = "exited"
		m["exit_code"] = p.exitCode
	}
	return m
}

func (d *Daemon) serveStart(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Cmd        []string          `json:"cmd"`
		Env        map[string]string `json:"env"`
		WorkingDir string            `json:"working_dir"`
		Tag        string            `json:"tag"`
		Label      string            `json:"label"`
		Pty        *struct{}         `json:"pty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Cmd) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_argument", "", "bad start request")
		return
	}
	d.mu.Lock()
	if sb := d.sandboxes[id]; sb != nil && sb.StopBeforeCommand == req.Cmd[0] {
		sb.Status = "stopped"
	}
	sb, ok := d.runningSandbox(w, id)
	if !ok {
		d.mu.Unlock()
		return
	}
	if sb.NoProcesses {
		d.mu.Unlock()
		writeError(w, http.StatusNotImplemented, "unimplemented", "", "The sandbox's backend cannot start a process that outlives the request.")
		return
	}
	d.nextPID++
	pr, pw := io.Pipe()
	p := &process{
		d: d, id: fmt.Sprintf("p%d", d.nextPID), sandboxID: id, tag: req.Tag, label: req.Label, pty: req.Pty != nil,
		stdinW: pw, done: make(chan struct{}), resize: make(chan [2]int, 16), changed: make(chan struct{}),
	}
	d.procs[p.id] = p
	d.started = append(d.started, Started{SandboxID: id, ProcessID: p.id, Argv: req.Cmd, Env: req.Env,
		WorkingDir: req.WorkingDir, Tag: req.Tag, Label: req.Label, PTY: p.pty})
	programs := d.Programs
	d.mu.Unlock()

	program := Program(EchoShell)
	if slices.Equal(req.Cmd, []string{"sh", "-c", ":"}) {
		program = func(*Proc) int { return 0 }
	}
	if programs != nil {
		if chosen := programs(id, req.Cmd); chosen != nil {
			program = chosen
		}
	}
	stdout := streamWriter{p: p, stream: "stdout"}
	if p.pty {
		stdout.stream = "pty"
	}
	proc := &Proc{SandboxID: id, Argv: req.Cmd, Env: req.Env, WorkingDir: req.WorkingDir, PTY: p.pty,
		Stdin: pr, Stdout: stdout, Stderr: streamWriter{p: p, stream: "stderr"}, Done: p.done, Resized: p.resize}
	go func() { p.exit(program(proc)) }()
	writeJSON(w, http.StatusCreated, p.json())
}

func (d *Daemon) serveProcessList(w http.ResponseWriter, r *http.Request, id string) {
	d.mu.Lock()
	d.listRequests++
	if _, ok := d.sandboxes[id]; !ok {
		d.mu.Unlock()
		writeError(w, http.StatusNotFound, "not_found", "", "no sandbox")
		return
	}
	var tag, status string
	for _, term := range strings.Split(r.URL.Query().Get("filter"), ",") {
		k, v, _ := strings.Cut(term, "=")
		switch k {
		case "tag":
			tag = v
		case "status":
			status = v
		}
	}
	var procs []*process
	for _, p := range d.procs {
		if p.sandboxID == id && (tag == "" || p.tag == tag) {
			procs = append(procs, p)
		}
	}
	d.mu.Unlock()
	sort.Slice(procs, func(i, j int) bool { return procs[i].id < procs[j].id })
	list := []map[string]any{}
	for _, p := range procs {
		m := p.json()
		if status == "" || m["status"] == status {
			list = append(list, m)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"processes": list, "total_count": len(list), "_info": "fake"})
}

func (d *Daemon) process(w http.ResponseWriter, sandboxID, pid string) *process {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.procs[pid]
	if p == nil || p.sandboxID != sandboxID {
		writeError(w, http.StatusNotFound, "not_found", "", "no process")
		return nil
	}
	return p
}

func (d *Daemon) serveProcess(w http.ResponseWriter, sandboxID, pid string) {
	if p := d.process(w, sandboxID, pid); p != nil {
		writeJSON(w, http.StatusOK, p.json())
	}
}

func (d *Daemon) serveSignal(w http.ResponseWriter, r *http.Request, sandboxID, pid string) {
	var req struct {
		Signal string `json:"signal"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	p := d.process(w, sandboxID, pid)
	if p == nil {
		return
	}
	d.mu.Lock()
	d.signals = append(d.signals, SignalRecord{SandboxID: sandboxID, ProcessID: pid, Signal: req.Signal})
	d.mu.Unlock()
	switch req.Signal {
	case "term", "hup", "int":
		p.doneOnce.Do(func() { close(p.done) })
	case "kill":
		p.doneOnce.Do(func() { close(p.done) })
		p.exit(137)
	}
	writeJSON(w, http.StatusOK, p.json())
}

func (d *Daemon) serveInteract(w http.ResponseWriter, r *http.Request, sandboxID, pid string) {
	p := d.process(w, sandboxID, pid)
	if p == nil {
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"sandboxes.v1"}})
	if err != nil {
		return
	}
	ws.SetReadLimit(16 << 20)
	p.mu.Lock()
	p.conns = append(p.conns, ws)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.conns = slices.DeleteFunc(p.conns, func(c *websocket.Conn) bool { return c == ws })
		p.mu.Unlock()
		ws.CloseNow()
	}()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	_, data, err := ws.Read(ctx)
	if err != nil {
		return
	}
	var first struct {
		Attach *struct {
			ResumeFrom string `json:"resume_from"`
		} `json:"attach"`
	}
	if json.Unmarshal(data, &first) != nil || first.Attach == nil {
		return
	}
	next := 0
	if first.Attach.ResumeFrom != "" {
		next, _ = strconv.Atoi(first.Attach.ResumeFrom)
	}

	go func() {
		defer cancel()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var f struct {
				Stdin      []byte `json:"stdin"`
				Resize     *struct{ Rows, Cols int }
				CloseStdin bool `json:"close_stdin"`
			}
			if json.Unmarshal(data, &f) != nil {
				return
			}
			if len(f.Stdin) > 0 {
				if _, err := p.stdinW.Write(f.Stdin); err != nil {
					continue
				}
			}
			if f.Resize != nil {
				select {
				case p.resize <- [2]int{f.Resize.Rows, f.Resize.Cols}:
				default:
				}
			}
			if f.CloseStdin {
				p.stdinW.Close()
			}
		}
	}()

	for {
		p.mu.Lock()
		pending := slices.Clone(p.chunks[min(next, len(p.chunks)):])
		exited, code := p.exited, p.exitCode
		changed := p.changed
		p.mu.Unlock()
		for _, c := range pending {
			next++
			frame := fmt.Sprintf(`{"chunk":{"stream":%q,"data":%q,"stream_sequence":"%d"}}`, c.stream, base64.StdEncoding.EncodeToString(c.data), next)
			if ws.Write(ctx, websocket.MessageText, []byte(frame)) != nil {
				return
			}
		}
		if exited && len(pending) == 0 {
			_ = ws.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"exited":{"exit_code":%d,"reason":"exited"}}`, code)))
			_ = ws.Close(websocket.StatusNormalClosure, "")
			return
		}
		if len(pending) > 0 {
			continue
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}
