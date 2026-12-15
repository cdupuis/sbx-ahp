// Package session runs the ACP side of AHP sessions: one agent process and
// one ACP connection per session. It is the only package that imports the
// ACP SDK, and it holds no AHP state; it reports to the host and carries out
// the host's requests.
package session

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

const (
	callTimeout      = 30 * time.Second
	handshakeTimeout = 60 * time.Second
	signalTimeout    = 10 * time.Second
	disposeGrace     = 2 * time.Second
	exitWait         = time.Second
	queueSize        = 256
	stderrKeep       = 16 << 10
	shutdownGrace    = 5 * time.Second
)

// Host is what a session reports to.
type Host interface {
	SessionReady(uri string)
	SessionFailed(uri, errorType, message string)
	AgentEvent(uri string, ev host.AgentEvent)
	RequestPermission(uri string, req host.PermissionRequest)
	RequestInput(uri, id string, form *host.InputForm)
	PromptDone(uri, turnID, stopReason, errMessage string)
	AgentExited(uri string, code *int)
}

// Launcher starts agent processes. Set Host before the first session.
type Launcher struct {
	Host    Host
	Clients map[string]sbx.Client // by backend
	Version string
	Logger  *slog.Logger

	mu       sync.Mutex
	sessions map[*agent]struct{}
}

// StartSession implements host.Launcher.
func (l *Launcher) StartSession(start host.SessionStart) host.SessionPort {
	if l.Logger == nil {
		l.Logger = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &agent{
		l: l, start: start, uri: start.URI, ctx: ctx, cancel: cancel,
		queue: make(chan func(), queueSize), exited: make(chan struct{}),
		permissions: map[string]chan string{}, inputs: map[string]chan host.InputAnswer{},
		log: l.Logger.With("session", start.URI, "sandbox_id", string(start.Sandbox)),
	}
	l.mu.Lock()
	if l.sessions == nil {
		l.sessions = map[*agent]struct{}{}
	}
	l.sessions[a] = struct{}{}
	l.mu.Unlock()
	go a.run()
	return a
}

// Shutdown sends term to every agent process, waits up to five seconds for
// them to exit, then kills the rest.
func (l *Launcher) Shutdown() {
	l.mu.Lock()
	var all []*agent
	for a := range l.sessions {
		all = append(all, a)
	}
	l.mu.Unlock()
	for _, a := range all {
		a.signal(sbx.SignalTerm)
	}
	deadline := time.After(shutdownGrace)
	for _, a := range all {
		select {
		case <-a.exited:
		case <-deadline:
			a.signal(sbx.SignalKill)
		}
	}
}

type agent struct {
	l      *Launcher
	start  host.SessionStart
	uri    string
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	queue  chan func()
	exited chan struct{}

	mu          sync.Mutex
	acpID       acp.SessionId
	proc        sbx.Process
	conn        *acp.ClientSideConnection
	permissions map[string]chan string
	inputs      map[string]chan host.InputAnswer
	elicitSeq   int
	ready       bool
	gone        bool // killed or disposed
}

func (a *agent) host() Host { return a.l.Host }

func (a *agent) sessionID() acp.SessionId {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acpID
}

func (a *agent) run() {
	defer func() {
		a.l.mu.Lock()
		delete(a.l.sessions, a)
		a.l.mu.Unlock()
	}()
	go a.work()
	if !a.launch() {
		a.cancel()
		return
	}
	<-a.exited
	a.cancel()
}

func (a *agent) work() {
	for {
		select {
		case f := <-a.queue:
			f()
		case <-a.ctx.Done():
			return
		}
	}
}

func (a *agent) fail(errorType, message string) bool {
	a.host().SessionFailed(a.uri, errorType, message)
	a.signal(sbx.SignalKill)
	return false
}

// launch starts the process and runs the ACP handshake. It returns false
// when the session failed to start.
func (a *agent) launch() bool {
	client := a.l.Clients[a.start.Sandbox.Backend()]
	if client == nil {
		a.host().SessionFailed(a.uri, "agentStartFailed", "the sandbox's backend is not configured")
		close(a.exited)
		return false
	}
	id := strings.TrimPrefix(a.uri, "ahp-session:/")
	ctx, cancel := context.WithTimeout(a.ctx, callTimeout)
	proc, err := client.Start(ctx, a.start.Sandbox.Raw(), sbx.ProcessSpec{
		Argv: a.start.Launch.Argv, Env: a.start.Launch.Env, WorkingDir: a.start.Cwd, Label: "sbx-ahp acp " + id,
	})
	cancel()
	if errors.Is(err, sbx.ErrNoLongRunningProcesses) {
		a.log.Warn("Could not start the agent: the sandbox's backend cannot keep a process running", "error", err)
		a.host().SessionFailed(a.uri, "agentStartFailed",
			"this sandbox runs on a backend, such as Docker Next, that cannot keep a process running, so sbx-ahp cannot start its agent; use a microVM or cloud sandbox")
		close(a.exited)
		return false
	}
	if err != nil {
		a.log.Warn("Could not start the agent", "error", err)
		a.host().SessionFailed(a.uri, "agentStartFailed", "could not start the agent: "+err.Error())
		close(a.exited)
		return false
	}
	a.mu.Lock()
	a.proc = proc
	gone := a.gone
	a.mu.Unlock()
	if gone {
		a.signal(sbx.SignalKill)
		close(a.exited)
		return false
	}

	ctx, cancel = context.WithTimeout(a.ctx, callTimeout)
	att, err := proc.Attach(ctx)
	cancel()
	if err != nil {
		close(a.exited)
		return a.fail("agentStartFailed", "could not attach to the agent: "+err.Error())
	}
	stdout, stderr := att.Streams()
	tail := &stderrTail{}
	go tail.read(stderr)

	gated := newGatedReader(stdout)
	conn := acp.NewClientSideConnection(&bridge{a: a}, att.Stdin(), gated)
	conn.SetLogger(acpLogger(a.l.Logger.Handler()))
	a.mu.Lock()
	a.conn = conn
	a.mu.Unlock()
	gated.open()
	a.log.Info("Agent started", "process", proc.ID())
	go a.watch(conn, att, tail)

	ctx, cancel = context.WithTimeout(a.ctx, handshakeTimeout)
	defer cancel()
	init, err := conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: 1,
		ClientInfo:      &acp.Implementation{Name: "sbx-ahp", Version: a.l.Version},
		ClientCapabilities: acp.ClientCapabilities{
			Elicitation: &acp.ElicitationCapabilities{Form: &acp.ElicitationFormCapabilities{}},
		},
	})
	if err != nil {
		return a.fail("agentInitializeFailed", "the agent did not initialize: "+errMessage(err))
	}
	if init.ProtocolVersion != 1 {
		return a.fail("agentInitializeFailed", "the agent speaks ACP protocol version "+strconv.Itoa(int(init.ProtocolVersion))+", not 1")
	}
	created, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: a.start.Cwd, McpServers: []acp.McpServer{}})
	if err != nil {
		var rerr *acp.RequestError
		if errors.As(err, &rerr) && rerr.Code == -32000 {
			return a.fail("agentAuthRequired", "the agent needs authentication: "+errMessage(err))
		}
		return a.fail("agentSessionFailed", "the agent could not create a session: "+errMessage(err))
	}
	a.mu.Lock()
	a.acpID = created.SessionId
	a.ready = true
	a.mu.Unlock()
	a.host().SessionReady(a.uri)
	return true
}

// watch waits for the ACP connection to end, makes sure the process ends,
// and reports its exit.
func (a *agent) watch(conn *acp.ClientSideConnection, att sbx.Attachment, tail *stderrTail) {
	<-conn.Done()
	a.mu.Lock()
	ready := a.ready
	a.mu.Unlock()
	a.signal(sbx.SignalKill)
	exit, err := att.Wait()
	_ = att.Close()
	var code *int
	if err == nil {
		c := exit.Code
		code = &c
	}
	a.log.Debug("Agent stderr", "stderr_tail", tail.String())
	a.answerAllCancelled()
	close(a.exited)
	if ready {
		a.host().AgentExited(a.uri, code)
	}
}

func (a *agent) signal(sig sbx.Signal) {
	a.mu.Lock()
	proc := a.proc
	a.mu.Unlock()
	if proc == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), signalTimeout)
		defer cancel()
		if err := proc.Signal(ctx, sig); err != nil {
			a.log.Debug("Signal to the agent failed", "signal", string(sig), "error", err)
		}
	}()
}

func (a *agent) answerAllCancelled() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, ch := range a.permissions {
		select {
		case ch <- "":
		default:
		}
		delete(a.permissions, id)
	}
	for id, ch := range a.inputs {
		select {
		case ch <- host.InputAnswer{}:
		default:
		}
		delete(a.inputs, id)
	}
}

// CanAccept implements host.SessionPort.
func (a *agent) CanAccept() bool { return len(a.queue) < queueSize-1 }

func (a *agent) enqueue(f func()) {
	select {
	case a.queue <- f:
	default:
		a.log.Warn("Session queue is full; killing the agent")
		a.Kill()
	}
}

// Prompt implements host.SessionPort.
func (a *agent) Prompt(turnID, text string) {
	a.enqueue(func() {
		a.mu.Lock()
		conn, id := a.conn, a.acpID
		a.mu.Unlock()
		go func() {
			res, err := conn.Prompt(a.ctx, acp.PromptRequest{SessionId: id, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
			if err != nil {
				select {
				case <-a.exited:
					return
				case <-time.After(exitWait):
				}
				a.host().PromptDone(a.uri, turnID, "", errMessage(err))
				return
			}
			reason := string(res.StopReason)
			if reason == "" {
				reason = "unknown"
			}
			a.host().PromptDone(a.uri, turnID, reason, "")
		}()
	})
}

// AnswerPermission implements host.SessionPort.
func (a *agent) AnswerPermission(toolCallID, optionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ch := a.permissions[toolCallID]; ch != nil {
		ch <- optionID
		delete(a.permissions, toolCallID)
	}
}

// AnswerInput implements host.SessionPort.
func (a *agent) AnswerInput(requestID string, answer host.InputAnswer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ch := a.inputs[requestID]; ch != nil {
		ch <- answer
		delete(a.inputs, requestID)
	}
}

// Cancel implements host.SessionPort.
func (a *agent) Cancel() {
	a.enqueue(func() {
		a.mu.Lock()
		conn, id := a.conn, a.acpID
		a.mu.Unlock()
		if conn == nil {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, callTimeout)
		defer cancel()
		if err := conn.Cancel(ctx, acp.CancelNotification{SessionId: id}); err != nil {
			a.log.Debug("Could not send session/cancel", "error", err)
		}
	})
}

// Kill implements host.SessionPort.
func (a *agent) Kill() {
	a.mu.Lock()
	a.gone = true
	a.mu.Unlock()
	a.signal(sbx.SignalKill)
}

// Dispose implements host.SessionPort.
func (a *agent) Dispose() {
	a.mu.Lock()
	a.gone = true
	a.mu.Unlock()
	a.signal(sbx.SignalTerm)
	go func() {
		select {
		case <-a.exited:
		case <-time.After(disposeGrace):
			a.signal(sbx.SignalKill)
		}
	}()
}

type stderrTail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *stderrTail) read(r interface{ Read([]byte) (int, error) }) {
	b := make([]byte, 4096)
	for {
		n, err := r.Read(b)
		if n > 0 {
			t.mu.Lock()
			t.buf = append(t.buf, b[:n]...)
			if len(t.buf) > stderrKeep {
				t.buf = append([]byte(nil), t.buf[len(t.buf)-stderrKeep:]...)
			}
			t.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func errMessage(err error) string {
	var rerr *acp.RequestError
	if errors.As(err, &rerr) {
		return rerr.Message
	}
	return err.Error()
}
