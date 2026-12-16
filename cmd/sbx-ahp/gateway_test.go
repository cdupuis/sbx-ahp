package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"

	"github.com/cdupuis/sbx-ahp/internal/testing/fakeacp"
	"github.com/cdupuis/sbx-ahp/internal/testing/fakesbx"
	"github.com/cdupuis/sbx-ahp/internal/token"
)

const gwWait = 10 * time.Second

type gateway struct {
	t   *testing.T
	d   *fakesbx.Daemon
	r   *running
	url string
	tok string

	mu      sync.Mutex
	agents  map[string]fakeacp.Config
	reports []report
	changed chan struct{}
}

type report struct{ sandbox, text string }

// newGateway starts serve against a fake daemon with one running sandbox per
// id, each named after its id and declaring the Claude ACP agent.
func newGateway(t *testing.T, ids ...string) *gateway {
	t.Helper()
	var sandboxes []fakesbx.Sandbox
	for _, id := range ids {
		sandboxes = append(sandboxes, fakesbx.Sandbox{ID: id, Name: id, Kits: claudeKits(t), WorkingDir: "/work/" + id})
	}
	return startGateway(t, sandboxes...)
}

// startGateway starts serve against a fake daemon holding sandboxes. Serve
// listens only after it has discovered their agents.
func startGateway(t *testing.T, sandboxes ...fakesbx.Sandbox) *gateway {
	return startGatewayWithPolicy(t, false, sandboxes...)
}

func startGatewayWithPolicy(t *testing.T, runningOnly bool, sandboxes ...fakesbx.Sandbox) *gateway {
	t.Helper()
	g := &gateway{t: t, d: fakesbx.New(t), agents: map[string]fakeacp.Config{}, changed: make(chan struct{})}
	g.d.RunningOnly = runningOnly
	g.d.Programs = func(sandboxID string, argv []string) fakesbx.Program {
		if argv[0] != "claude-agent-acp" {
			return nil
		}
		g.mu.Lock()
		cfg := g.agents[sandboxID]
		g.mu.Unlock()
		cfg.Report = func(s string) { g.report(sandboxID, s) }
		return func(p *fakesbx.Proc) int {
			c := cfg
			env := p.Env
			c.Getenv = func(k string) string { return env[k] }
			return fakeacp.Run(c, p.Stdin, p.Stdout, p.Done)
		}
	}
	for _, sb := range sandboxes {
		g.d.AddSandbox(sb)
	}
	socket := g.d.ServeUnix()
	dir := privateDir(t)
	args := serveArgs(socket, dir, "--log-level", "debug", "--max-sessions-per-sandbox", "20")
	if runningOnly {
		args = append(args, "--running-only")
	}
	g.r = startServe(t, testEnv(t), defaultFactory, args...)
	m := regexp.MustCompile(`listening on (ws://\S+/ahp)`).FindStringSubmatch(g.r.stderr.String())
	if m == nil {
		t.Fatalf("no listen address in:\n%s", g.r.stderr)
	}
	g.url = m[1]
	tok, err := token.Load(filepath.Join(dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	g.tok = tok
	return g
}

func (g *gateway) setAgent(sandbox string, cfg fakeacp.Config) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.agents[sandbox] = cfg
}

func (g *gateway) report(sandbox, text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reports = append(g.reports, report{sandbox, text})
	close(g.changed)
	g.changed = make(chan struct{})
}

// waitReport waits until the agent of a sandbox reported text.
func (g *gateway) waitReport(sandbox, text string) {
	g.t.Helper()
	deadline := time.After(gwWait)
	for {
		g.mu.Lock()
		for _, r := range g.reports {
			if r.sandbox == sandbox && strings.Contains(r.text, text) {
				g.mu.Unlock()
				return
			}
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			g.t.Fatalf("agent of %s never reported %q", sandbox, text)
		}
	}
}

type gwClient struct {
	*ahp.Client
	t      *testing.T
	events *ahp.EventStream
}

var uuidSeq atomic.Int64

func newUUID() string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", uuidSeq.Add(1)) }

func (g *gateway) client(id string) *gwClient {
	g.t.Helper()
	tr, err := ahpws.Connect(context.Background(), g.url, ahpws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + g.tok}}, ReadLimit: 64 << 20})
	if err != nil {
		g.t.Fatal(err)
	}
	cfg := ahp.DefaultConfig()
	cfg.SubscriptionBuffer = 1 << 16
	cfg.DefaultRequestTimeout = gwWait
	c, err := ahp.Connect(context.Background(), tr, cfg)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { c.Shutdown(context.Background()) })
	gc := &gwClient{Client: c, t: g.t, events: c.Events()}
	if _, err := c.Initialize(context.Background(), id, []string{ahptypes.ProtocolVersion}, []string{ahptypes.RootResourceURI}); err != nil {
		g.t.Fatal(err)
	}
	c.AttachSubscription(ahptypes.RootResourceURI)
	return gc
}

func (c *gwClient) next(match func(ahp.ClientEvent) bool) ahp.ClientEvent {
	c.t.Helper()
	timer := time.NewTimer(gwWait)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-c.events.Events():
			if !ok {
				c.t.Fatal("event stream closed")
			}
			if match(ev) {
				return ev
			}
		case <-timer.C:
			c.t.Fatal("timed out waiting for an event")
		}
	}
}

func actionOf(ev ahp.ClientEvent) (ahptypes.ActionEnvelope, ahptypes.ActionType, bool) {
	a, ok := ev.Event.(ahp.SubscriptionEventAction)
	if !ok {
		return ahptypes.ActionEnvelope{}, "", false
	}
	return a.Envelope, envType(a.Envelope), true
}

func envType(e ahptypes.ActionEnvelope) ahptypes.ActionType {
	b, _ := json.Marshal(e.Action)
	var probe struct {
		Type ahptypes.ActionType `json:"type"`
	}
	_ = json.Unmarshal(b, &probe)
	return probe.Type
}

// action waits for an action of one of the types on a channel.
func (c *gwClient) action(channel string, types ...ahptypes.ActionType) ahptypes.ActionEnvelope {
	c.t.Helper()
	ev := c.next(func(ev ahp.ClientEvent) bool {
		env, t, ok := actionOf(ev)
		if !ok || env.Channel != channel {
			return false
		}
		for _, want := range types {
			if t == want {
				return true
			}
		}
		return false
	})
	env, _, _ := actionOf(ev)
	return env
}

type sess struct {
	uri, chat string
}

// session creates a session and waits until it is ready or failed.
func (c *gwClient) session(provider string) (sess, ahptypes.SessionLifecycle) {
	c.t.Helper()
	id := newUUID()
	s := sess{uri: "ahp-session:/" + id, chat: "ahp-chat:/" + id}
	p := ahptypes.CreateSessionParams{Channel: s.uri}
	if provider != "" {
		p.Provider = &provider
	}
	if err := c.Request(context.Background(), "createSession", p, nil); err != nil {
		c.t.Fatalf("createSession: %v", err)
	}
	res, _, err := c.Subscribe(context.Background(), s.uri)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, _, err := c.Subscribe(context.Background(), s.chat); err != nil {
		c.t.Fatal(err)
	}
	lifecycle := res.Snapshot.State.Session.Lifecycle
	if lifecycle == ahptypes.SessionLifecycleCreating {
		env := c.action(s.uri, ahptypes.ActionTypeSessionReady, ahptypes.ActionTypeSessionCreationFailed)
		lifecycle = ahptypes.SessionLifecycleReady
		if envType(env) == ahptypes.ActionTypeSessionCreationFailed {
			lifecycle = ahptypes.SessionLifecycleFailed
		}
	}
	return s, lifecycle
}

func (c *gwClient) ready(provider string) sess {
	c.t.Helper()
	s, lifecycle := c.session(provider)
	if lifecycle != ahptypes.SessionLifecycleReady {
		c.t.Fatalf("session is %s", lifecycle)
	}
	return s
}

func (c *gwClient) dispatch(channel string, a any) {
	c.t.Helper()
	b, err := json.Marshal(a)
	if err != nil {
		c.t.Fatal(err)
	}
	var action ahptypes.StateAction
	if err := json.Unmarshal(b, &action); err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.Dispatch(context.Background(), channel, action); err != nil {
		c.t.Fatal(err)
	}
}

var turnSeq atomic.Int64

// prompt starts a turn and returns its id.
func (c *gwClient) prompt(s sess, text string) string {
	c.t.Helper()
	turnID := fmt.Sprintf("t%d", turnSeq.Add(1))
	c.dispatch(s.chat, &ahptypes.ChatTurnStartedAction{
		Type: ahptypes.ActionTypeChatTurnStarted, TurnId: turnID, StartedAt: "2026-12-15T00:00:00.000Z",
		Message: ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	})
	return turnID
}

var turnEnds = []ahptypes.ActionType{ahptypes.ActionTypeChatTurnComplete, ahptypes.ActionTypeChatError, ahptypes.ActionTypeChatTurnCancelled}

// finish waits for the end of a turn, or for its rejection.
func (c *gwClient) finish(s sess, turnID string) ahptypes.ActionEnvelope {
	c.t.Helper()
	ev := c.next(func(ev ahp.ClientEvent) bool {
		env, t, ok := actionOf(ev)
		if !ok || env.Channel != s.chat {
			return false
		}
		if t == ahptypes.ActionTypeChatTurnStarted && env.RejectionReason != nil {
			a, _ := env.Action.Value.(*ahptypes.ChatTurnStartedAction)
			return a != nil && a.TurnId == turnID
		}
		for _, end := range turnEnds {
			if t == end {
				return turnOf(env) == turnID
			}
		}
		return false
	})
	env, _, _ := actionOf(ev)
	return env
}

func turnOf(env ahptypes.ActionEnvelope) string {
	b, _ := json.Marshal(env.Action)
	var probe struct {
		TurnID string `json:"turnId"`
	}
	_ = json.Unmarshal(b, &probe)
	return probe.TurnID
}

func (c *gwClient) chatState(s sess) *ahptypes.ChatState {
	c.t.Helper()
	res, _, err := c.Subscribe(context.Background(), s.chat)
	if err != nil {
		c.t.Fatal(err)
	}
	return res.Snapshot.State.Chat
}

func (c *gwClient) sessionState(s sess) *ahptypes.SessionState {
	c.t.Helper()
	res, _, err := c.Subscribe(context.Background(), s.uri)
	if err != nil {
		c.t.Fatal(err)
	}
	return res.Snapshot.State.Session
}

// lastTurnText joins the markdown of the last completed turn.
func lastTurnText(chat *ahptypes.ChatState) string {
	if len(chat.Turns) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range chat.Turns[len(chat.Turns)-1].ResponseParts {
		if m, ok := p.Value.(*ahptypes.MarkdownResponsePart); ok {
			b.WriteString(m.Content)
		}
	}
	return b.String()
}

func errorTypeOf(env ahptypes.ActionEnvelope) string {
	if a, ok := env.Action.Value.(*ahptypes.ChatErrorAction); ok {
		return a.Part.Error.ErrorType
	}
	return ""
}

func TestGatewayChatAndLogs(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("chat")
	s := c.ready("")

	res, _, err := c.Subscribe(context.Background(), s.chat)
	if err != nil {
		t.Fatal(err)
	}
	local := res.Snapshot.State.Chat
	turnID := c.prompt(s, "echo s3cr3t-pr0mpt")
	sawPart, sawDeltaAfterPart := false, false
	for {
		ev := c.next(func(ev ahp.ClientEvent) bool { env, _, ok := actionOf(ev); return ok && env.Channel == s.chat })
		env, typ, _ := actionOf(ev)
		ahp.ApplyActionToChat(local, env.Action)
		switch typ {
		case ahptypes.ActionTypeChatResponsePart:
			sawPart = true
		case ahptypes.ActionTypeChatDelta:
			if !sawPart {
				t.Fatal("chat/delta arrived before its chat/responsePart")
			}
			sawDeltaAfterPart = true
		}
		if typ == ahptypes.ActionTypeChatTurnComplete && turnOf(env) == turnID {
			break
		}
		if typ == ahptypes.ActionTypeChatError {
			t.Fatalf("turn failed: %+v", env.Action.Value)
		}
	}
	if !sawDeltaAfterPart {
		t.Fatal("no delta")
	}
	server := c.chatState(s)
	if got := lastTurnText(server); got != "s3cr3t-pr0mpt" {
		t.Fatalf("agent answered %q", got)
	}
	lb, _ := json.Marshal(local)
	sb, _ := json.Marshal(server)
	if string(lb) != string(sb) {
		t.Fatalf("client state differs from the server snapshot:\nclient %s\nserver %s", lb, sb)
	}

	turnID = c.prompt(s, "garbage M4RK3R")
	if env := c.finish(s, turnID); envType(env) != ahptypes.ActionTypeChatTurnComplete {
		t.Fatalf("garbage turn ended with %s", envType(env))
	}
	logs := g.r.stderr.String()
	for _, secret := range []string{g.tok, "s3cr3t-pr0mpt", "M4RK3R"} {
		if strings.Contains(logs, secret) {
			t.Errorf("the debug log contains %q", secret[:min(len(secret), 12)])
		}
	}
	if !strings.Contains(logs, "level=DEBUG") {
		t.Fatal("the log was not captured at debug level")
	}
}

func TestGatewayPermissions(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("perm")
	s := c.ready("")
	turnID := c.prompt(s, "permission")
	env := c.action(s.chat, ahptypes.ActionTypeChatToolCallReady)
	ready := env.Action.Value.(*ahptypes.ChatToolCallReadyAction)
	if len(ready.Options) != 3 || ready.Confirmed != nil {
		t.Fatalf("toolCallReady %+v", ready)
	}
	c.action(s.uri, ahptypes.ActionTypeSessionInputNeededSet)
	chat := c.chatState(s)
	if !strings.Contains(string(mustMarshal(chat.ActiveTurn)), `"pending-confirmation"`) {
		t.Fatalf("no pending-confirmation tool call: %s", mustMarshal(chat.ActiveTurn))
	}
	always := "allow-always"
	confirm := &ahptypes.ChatToolCallConfirmedAction{Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: turnID,
		ToolCallId: ready.ToolCallId, Approved: true, SelectedOptionId: &always}
	c.dispatch(s.chat, confirm)
	c.dispatch(s.chat, confirm)
	second := c.next(func(ev ahp.ClientEvent) bool {
		env, typ, ok := actionOf(ev)
		return ok && typ == ahptypes.ActionTypeChatToolCallConfirmed && env.RejectionReason != nil
	})
	if env, _, _ := actionOf(second); !strings.Contains(*env.RejectionReason, "already answered") {
		t.Fatalf("second confirmation: %s", *env.RejectionReason)
	}
	c.finish(s, turnID)
	g.waitReport("a", "permission allow-always")

	turnID = c.prompt(s, "permission")
	c.action(s.chat, ahptypes.ActionTypeChatToolCallReady)
	c.dispatch(s.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID})
	g.waitReport("a", "permission cancelled")
	c.action(s.uri, ahptypes.ActionTypeSessionInputNeededRemoved)
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestGatewayCancel(t *testing.T) {
	g := newGateway(t, "a")
	hold := make(chan struct{})
	g.setAgent("a", fakeacp.Config{HoldCancel: hold})
	c := g.client("cancel")
	s := c.ready("")
	turnID := c.prompt(s, "slow")
	c.action(s.chat, ahptypes.ActionTypeChatDelta)
	c.dispatch(s.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID})
	g.waitReport("a", "cancel received")
	next := c.prompt(s, "echo again")
	env := c.finish(s, next)
	if env.RejectionReason == nil || *env.RejectionReason != "the previous turn is still stopping" {
		t.Fatalf("turn during stop: %+v", env)
	}
	close(hold)
	deadline := time.Now().Add(gwWait)
	for {
		turnID = c.prompt(s, "echo again")
		env = c.finish(s, turnID)
		if env.RejectionReason == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still refused: %s", *env.RejectionReason)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if envType(env) != ahptypes.ActionTypeChatTurnComplete {
		t.Fatalf("turn after cancel ended with %s", envType(env))
	}
	for _, e := range c.chatState(s).Turns {
		if e.Id == "" {
			t.Fatal("turn without id")
		}
	}

	turnID = c.prompt(s, "hang")
	c.dispatch(s.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID})
	start := time.Now()
	for {
		turnID = c.prompt(s, "echo after hang")
		env = c.finish(s, turnID)
		if env.RejectionReason != nil && strings.Contains(*env.RejectionReason, "the agent process ended") {
			break
		}
		if time.Since(start) > 8*time.Second {
			t.Fatalf("hung agent not ended: %v", env.RejectionReason)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if time.Since(start) > 7*time.Second {
		t.Fatalf("killing the hung agent took %s", time.Since(start))
	}
}

func TestGatewayMappings(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("maps")
	s := c.ready("")

	run := func(text string) (ahptypes.ActionEnvelope, *ahptypes.ChatState) {
		t.Helper()
		env := c.finish(s, c.prompt(s, text))
		return env, c.chatState(s)
	}
	if env, chat := run("fs"); envType(env) != ahptypes.ActionTypeChatTurnComplete || lastTurnText(chat) != "fs error -32601" {
		t.Errorf("fs: %s %q", envType(env), lastTurnText(chat))
	}
	if env, _ := run("refusal"); errorTypeOf(env) != "refusal" {
		t.Errorf("refusal: %s %s", envType(env), errorTypeOf(env))
	}
	env, chat := run("maxtokens")
	if envType(env) != ahptypes.ActionTypeChatTurnComplete || !strings.Contains(string(mustMarshal(chat.Turns[len(chat.Turns)-1])), "The agent stopped: max_tokens.") {
		t.Errorf("maxtokens: %s", mustMarshal(chat.Turns[len(chat.Turns)-1]))
	}
	if _, chat := run("plan"); !strings.HasSuffix(lastTurnText(chat), "- [x] first\n- [ ] second\n") {
		t.Errorf("plan: %q", lastTurnText(chat))
	}
	if _, chat := run("failtool"); !strings.Contains(string(mustMarshal(chat.Turns[len(chat.Turns)-1])), `"success":false`) {
		t.Errorf("failtool: %s", mustMarshal(chat.Turns[len(chat.Turns)-1]))
	}
	if _, chat := run("image"); lastTurnText(chat) != "[image]" {
		t.Errorf("image: %q", lastTurnText(chat))
	}
	if _, chat := run("tool"); !strings.Contains(string(mustMarshal(chat.Turns[len(chat.Turns)-1])), `"text":"a.txt"`) {
		t.Errorf("tool: %s", mustMarshal(chat.Turns[len(chat.Turns)-1]))
	}
	c.finish(s, c.prompt(s, "title My Title"))
	if st := c.sessionState(s); st.Title != "My Title" {
		t.Errorf("title %q", st.Title)
	}
	env = c.finish(s, c.prompt(s, "crash"))
	if errorTypeOf(env) != "agentExited" {
		t.Fatalf("crash: %s %s", envType(env), errorTypeOf(env))
	}
	for _, turn := range c.chatState(s).Turns {
		if strings.Contains(string(mustMarshal(turn)), "agentError") {
			t.Fatal("crash also produced agentError")
		}
	}

	g.setAgent("a", fakeacp.Config{FailInitialize: true})
	failed, lifecycle := c.session("")
	if lifecycle != ahptypes.SessionLifecycleFailed || c.sessionState(failed).CreationError.ErrorType != "agentInitializeFailed" {
		t.Errorf("failed initialize: %s %+v", lifecycle, c.sessionState(failed).CreationError)
	}
	g.setAgent("a", fakeacp.Config{AuthRequired: true})
	failed, _ = c.session("")
	if e := c.sessionState(failed).CreationError; e == nil || e.ErrorType != "agentAuthRequired" {
		t.Errorf("auth required: %+v", e)
	}
}

func TestGatewayContentLimits(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("limits")
	s := c.ready("")

	env := c.finish(s, c.prompt(s, "flood"))
	if errorTypeOf(env) != "contentLimitExceeded" {
		t.Fatalf("flood ended with %s %s", envType(env), errorTypeOf(env))
	}
	g.waitReport("a", "cancel received")
	chat := c.chatState(s)
	if n := len(mustMarshal(chat.Turns[len(chat.Turns)-1])); n > 1<<20 {
		t.Fatalf("flood turn stores %d bytes", n)
	}
	var echo ahptypes.ActionEnvelope
	for range 50 {
		echo = c.finish(s, c.prompt(s, "echo hi"))
		if echo.RejectionReason == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if envType(echo) != ahptypes.ActionTypeChatTurnComplete {
		t.Fatalf("echo after flood: %s %v", envType(echo), echo.RejectionReason)
	}

	if _, chat := func() (ahptypes.ActionEnvelope, *ahptypes.ChatState) {
		e := c.finish(s, c.prompt(s, "bigtool"))
		return e, c.chatState(s)
	}(); true {
		raw := string(mustMarshal(chat.Turns[len(chat.Turns)-1]))
		if !strings.Contains(raw, "[cut by sbx-ahp]") || len(raw) > 20<<10 {
			t.Fatalf("bigtool stored %d bytes, cut notice %v", len(raw), strings.Contains(raw, "[cut by sbx-ahp]"))
		}
	}

	env = c.finish(s, c.prompt(s, "bigpermission"))
	if errorTypeOf(env) != "contentLimitExceeded" {
		t.Fatalf("bigpermission ended with %s", errorTypeOf(env))
	}
	g.waitReport("a", "permission cancelled")

	m := c.ready("")
	turnID := c.prompt(m, "manyperms")
	g.waitReport("a", "permission cancelled")
	deadline := time.Now().Add(gwWait)
	for len(c.sessionState(m).InputNeeded) != 8 {
		if time.Now().After(deadline) {
			t.Fatalf("manyperms pending %d", len(c.sessionState(m).InputNeeded))
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.dispatch(m.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID})

	f := c.ready("")
	refused := false
	for range 10 {
		for {
			e := c.finish(f, c.prompt(f, "flood"))
			if e.RejectionReason == nil || !strings.Contains(*e.RejectionReason, "still stopping") {
				if e.RejectionReason != nil {
					if !strings.Contains(*e.RejectionReason, "start a new session") {
						t.Fatalf("refusal %q", *e.RejectionReason)
					}
					refused = true
				}
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if refused {
			break
		}
		if n := len(mustMarshal(c.chatState(f))); n > 3<<20 {
			t.Fatalf("chat grew to %d bytes", n)
		}
	}
	if !refused {
		t.Fatal("repeated floods were never refused")
	}
}

func TestGatewaySandboxIsolation(t *testing.T) {
	g := newGateway(t, "a", "b")
	g.setAgent("a", fakeacp.Config{SessionID: "same"})
	g.setAgent("b", fakeacp.Config{SessionID: "same"})
	c := g.client("iso")
	a := c.ready("local:a")
	b := c.ready("local:b")
	before := mustMarshal(c.chatState(b))
	c.finish(a, c.prompt(a, "echo only-a"))
	if lastTurnText(c.chatState(a)) != "only-a" {
		t.Fatal("A did not answer")
	}
	c.finish(a, c.prompt(a, "foreign other-session"))
	g.waitReport("a", "foreign permission: cancelled")
	if text := string(mustMarshal(c.chatState(a))); strings.Contains(text, "from a foreign session") {
		t.Fatal("a foreign update reached A's chat")
	}
	if after := mustMarshal(c.chatState(b)); string(after) != string(before) {
		t.Fatalf("B's chat changed:\n%s\n%s", before, after)
	}
}

func TestGatewaySandboxGone(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("gone")
	s := c.ready("")
	g.d.FailList(true)
	time.Sleep(1500 * time.Millisecond)
	if st := c.sessionState(s); st == nil {
		t.Fatal("session vanished while List failed")
	}
	g.d.FailList(false)
	g.d.SetStatus("a", "stopped")
	ev := c.next(func(ev ahp.ClientEvent) bool { _, ok := ev.Event.(ahp.SubscriptionEventSessionRemoved); return ok })
	if got := ev.Event.(ahp.SubscriptionEventSessionRemoved).Params.Session; got != s.uri {
		t.Fatalf("removed %s", got)
	}
}

func TestGatewayElicitation(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("ask")
	s := c.ready("")
	turnID := c.prompt(s, "ask")
	env := c.action(s.chat, ahptypes.ActionTypeChatInputRequested)
	req := env.Action.Value.(*ahptypes.ChatInputRequestedAction).Request
	var ids []string
	for _, q := range req.Questions {
		b := mustMarshal(q)
		var probe struct{ Id string }
		_ = json.Unmarshal(b, &probe)
		ids = append(ids, probe.Id)
	}
	if strings.Join(ids, ",") != "color,count,name,ok,tags" {
		t.Fatalf("questions %v", ids)
	}
	c.action(s.uri, ahptypes.ActionTypeSessionInputNeededSet)

	answer := func(id string, v ahptypes.ChatInputAnswerValue) ahptypes.ChatInputAnswer {
		return ahptypes.ChatInputAnswer{Value: &ahptypes.ChatInputAnswered{State: ahptypes.ChatInputAnswerStateSubmitted, Value: v}}
	}
	answers := map[string]ahptypes.ChatInputAnswer{
		"name":  answer("name", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputTextAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindText, Value: "Ann"}}),
		"color": answer("color", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindSelected, Value: "blue"}}),
		"count": answer("count", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindNumber, Value: 2.5}}),
	}
	c.dispatch(s.chat, &ahptypes.ChatInputCompletedAction{Type: ahptypes.ActionTypeChatInputCompleted, RequestId: req.Id, Response: ahptypes.ChatInputResponseKindAccept, Answers: answers})
	rejected := c.action(s.chat, ahptypes.ActionTypeChatInputCompleted)
	if rejected.RejectionReason == nil || !strings.Contains(*rejected.RejectionReason, "whole number") {
		t.Fatalf("invalid answer: %v", rejected.RejectionReason)
	}
	answers["count"] = answer("count", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindNumber, Value: 3}})
	c.dispatch(s.chat, &ahptypes.ChatInputCompletedAction{Type: ahptypes.ActionTypeChatInputCompleted, RequestId: req.Id, Response: ahptypes.ChatInputResponseKindAccept, Answers: answers})
	c.finish(s, turnID)
	g.waitReport("a", `accept {"color":"blue","count":3,"name":"Ann"}`)

	turnID = c.prompt(s, "ask")
	env = c.action(s.chat, ahptypes.ActionTypeChatInputRequested)
	req = env.Action.Value.(*ahptypes.ChatInputRequestedAction).Request
	c.dispatch(s.chat, &ahptypes.ChatInputCompletedAction{Type: ahptypes.ActionTypeChatInputCompleted, RequestId: req.Id, Response: ahptypes.ChatInputResponseKindDecline})
	c.finish(s, turnID)
	g.waitReport("a", "decline")

	turnID = c.prompt(s, "ask")
	c.action(s.chat, ahptypes.ActionTypeChatInputRequested)
	c.dispatch(s.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID})
	g.waitReport("a", "cancel")
	c.action(s.uri, ahptypes.ActionTypeSessionInputNeededRemoved)

	var env2 ahptypes.ActionEnvelope
	for range 50 {
		env2 = c.finish(s, c.prompt(s, "askurl"))
		if env2.RejectionReason == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lastTurnText(c.chatState(s)) != "cancel" {
		t.Fatalf("URL elicitation: %q", lastTurnText(c.chatState(s)))
	}
}

func TestGatewayReconnectDuringTurn(t *testing.T) {
	g := newGateway(t, "a")
	c := g.client("rc")
	s := c.ready("")
	turnID := c.prompt(s, "slow")
	last := c.action(s.chat, ahptypes.ActionTypeChatDelta).ServerSeq
	c.Shutdown(context.Background())
	watcher := g.client("watcher")
	if _, _, err := watcher.Subscribe(context.Background(), s.chat); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		watcher.action(s.chat, ahptypes.ActionTypeChatDelta)
	}

	c2 := g.client("rc-other")
	res, err := c2.Reconnect(context.Background(), "rc", last, []string{s.uri, s.chat})
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
	if !ok || len(replay.Actions) == 0 {
		t.Fatalf("got %T with %v", res.Value, res.Value)
	}
	prev := last
	for _, env := range replay.Actions {
		if env.ServerSeq <= prev {
			t.Fatalf("replay out of order")
		}
		prev = env.ServerSeq
	}
	cancel := ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID}}
	if err := c2.Notify(context.Background(), "dispatchAction", ahptypes.DispatchActionParams{Channel: s.chat, ClientSeq: 2, Action: cancel}); err != nil {
		t.Fatal(err)
	}
	g.waitReport("a", "cancel received")
}

func (c *gwClient) createTerminal(p ahptypes.CreateTerminalParams) error {
	return c.Request(context.Background(), "createTerminal", p, nil)
}

func clientClaim(id string) ahptypes.TerminalClaim {
	return ahptypes.TerminalClaim{Value: &ahptypes.TerminalClientClaim{Kind: ahptypes.TerminalClaimKindClient, ClientId: id}}
}

func TestGatewayTerminals(t *testing.T) {
	g := newGateway(t, "a", "b")
	c := g.client("term")
	ctx := context.Background()

	if err := c.createTerminal(ahptypes.CreateTerminalParams{Channel: "ahp-terminal:/t0", Claim: clientClaim("term")}); err == nil ||
		!strings.Contains(err.Error(), "name a sandbox") {
		t.Fatalf("no sandbox named: %v", err)
	}
	cwd := "file:///sandboxes/a/work"
	if err := c.createTerminal(ahptypes.CreateTerminalParams{Channel: "ahp-terminal:/t1", Claim: clientClaim("term"), Cwd: &cwd}); err != nil {
		t.Fatal(err)
	}
	if err := c.createTerminal(ahptypes.CreateTerminalParams{Channel: "agenthost-terminal:/2480636f-4661-49dd-b3fe-d6b118ee3bd4", Claim: clientClaim("term"), Cwd: &cwd}); err != nil {
		t.Fatalf("VS Code's terminal URI: %v", err)
	}
	if err := c.createTerminal(ahptypes.CreateTerminalParams{Channel: "ahp-session:/x", Claim: clientClaim("term"), Cwd: &cwd}); err == nil {
		t.Fatal("a session URI was accepted as a terminal")
	}
	ev := c.next(func(ev ahp.ClientEvent) bool {
		_, typ, ok := actionOf(ev)
		return ok && typ == ahptypes.ActionTypeRootTerminalsChanged
	})
	env, _, _ := actionOf(ev)
	if list := env.Action.Value.(*ahptypes.RootTerminalsChangedAction).Terminals; len(list) != 1 || list[0].Title != "a shell" {
		t.Fatalf("terminals %+v", list)
	}
	started := g.d.Started()
	if last := started[len(started)-1]; !last.PTY || last.WorkingDir != "/work" || last.Env["TERM"] != "xterm-256color" || last.SandboxID != "a" {
		t.Fatalf("shell start %+v", last)
	}
	st := c.terminalState("ahp-terminal:/t1")
	if st.IsPty == nil || !*st.IsPty || *st.Cols != 80 || *st.Rows != 24 {
		t.Fatalf("terminal state %+v", st)
	}
	c.dispatch("ahp-terminal:/t1", &ahptypes.TerminalResizedAction{Type: ahptypes.ActionTypeTerminalResized, Cols: 2000, Rows: 10})
	if env := c.action("ahp-terminal:/t1", ahptypes.ActionTypeTerminalResized); env.RejectionReason == nil || *env.RejectionReason != "size out of range" {
		t.Fatalf("oversized resize: %v", env.RejectionReason)
	}
	c.dispatch("ahp-terminal:/t1", &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "echo marker; exit 7\r"})
	var output strings.Builder
	for {
		env := c.action("ahp-terminal:/t1", ahptypes.ActionTypeTerminalData, ahptypes.ActionTypeTerminalExited)
		if a, ok := env.Action.Value.(*ahptypes.TerminalDataAction); ok {
			output.WriteString(a.Data)
			continue
		}
		exited := env.Action.Value.(*ahptypes.TerminalExitedAction)
		if exited.ExitCode == nil || *exited.ExitCode != 7 {
			t.Fatalf("exit %v", exited.ExitCode)
		}
		break
	}
	if !strings.Contains(output.String(), "marker") {
		t.Fatalf("output %q", output.String())
	}
	c.dispatch("ahp-terminal:/t1", &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "x"})
	if env := c.action("ahp-terminal:/t1", ahptypes.ActionTypeTerminalInput); env.RejectionReason == nil || *env.RejectionReason != "the terminal has exited" {
		t.Fatalf("input after exit: %v", env.RejectionReason)
	}

	s := c.ready("local:b")
	claim := ahptypes.TerminalClaim{Value: &ahptypes.TerminalSessionClaim{Kind: ahptypes.TerminalClaimKindSession, Session: s.uri, Chat: s.chat}}
	for i := range 4 {
		if err := c.createTerminal(ahptypes.CreateTerminalParams{Channel: fmt.Sprintf("ahp-terminal:/b%d", i), Claim: claim}); err != nil {
			t.Fatalf("terminal %d in b: %v", i, err)
		}
	}
	if err := c.createTerminal(ahptypes.CreateTerminalParams{Channel: "agenthost-terminal:/b4", Claim: claim}); err == nil || !strings.Contains(err.Error(), "limit of 4 terminals") {
		t.Fatalf("fifth terminal: %v", err)
	}
	if err := c.Request(ctx, "disposeTerminal", ahptypes.DisposeTerminalParams{Channel: "ahp-terminal:/b0"}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(gwWait)
	for {
		hup := false
		for _, sig := range g.d.Signals() {
			if sig.SandboxID == "b" && sig.Signal == "hup" {
				hup = true
			}
		}
		if hup {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disposeTerminal sent no hup")
		}
		time.Sleep(20 * time.Millisecond)
	}

	c.terminalState("ahp-terminal:/b1")
	g.d.SetStatus("b", "stopped")
	exited := c.action("ahp-terminal:/b1", ahptypes.ActionTypeTerminalExited)
	if exited.Action.Value.(*ahptypes.TerminalExitedAction).ExitCode != nil {
		t.Fatal("a terminal of a stopped sandbox reported an exit code")
	}
}

// terminalState subscribes to a terminal and decodes its snapshot by hand:
// the AHP Go client v1.1.0 decodes every state with a lifecycle field, which
// terminal states have, as a session state.
func (c *gwClient) terminalState(uri string) *ahptypes.TerminalState {
	c.t.Helper()
	c.AttachSubscription(uri)
	var res struct {
		Snapshot struct {
			State ahptypes.TerminalState `json:"state"`
		} `json:"snapshot"`
	}
	var raw json.RawMessage
	if err := c.Request(context.Background(), "subscribe", ahptypes.SubscribeParams{Channel: uri}, &raw); err != nil {
		c.t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		c.t.Fatal(err)
	}
	return &res.Snapshot.State
}

func TestGatewayWorkspaceBrowsing(t *testing.T) {
	g := newGateway(t, "a")
	g.d.Exec = func(sb *fakesbx.Sandbox, argv []string) fakesbx.ExecResult {
		if len(argv) < 5 || argv[0] != "sh" {
			return fakesbx.ExecResult{ExitCode: 127}
		}
		switch {
		case strings.Contains(argv[2], "kit.yaml"):
			return fakesbx.ExecResult{Stdout: fakesbx.DiscoveryOutput(sb)}
		case strings.Contains(argv[2], "wc -c"):
			if argv[4] == "/work/a/README.md" {
				return fakesbx.ExecResult{Stdout: []byte("# hello\n")}
			}
			return fakesbx.ExecResult{ExitCode: 3}
		case strings.Contains(argv[2], "printf 'd"):
			if argv[4] != "/work/a" {
				return fakesbx.ExecResult{ExitCode: 3}
			}
			return fakesbx.ExecResult{Stdout: []byte("d\x00src\x00f\x00README.md\x00")}
		default:
			if argv[4] == "/work/a/src" {
				return fakesbx.ExecResult{Stdout: []byte("d\n")}
			}
			return fakesbx.ExecResult{ExitCode: 3}
		}
	}
	tr, err := ahpws.Connect(context.Background(), g.url, ahpws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + g.tok}}})
	if err != nil {
		t.Fatal(err)
	}
	cl, err := ahp.Connect(context.Background(), tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Shutdown(context.Background())
	init, err := cl.Initialize(context.Background(), "browse", []string{ahptypes.ProtocolVersion}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if init.DefaultDirectory == nil || *init.DefaultDirectory != "file:///sandboxes/" {
		t.Fatalf("defaultDirectory %v", init.DefaultDirectory)
	}
	ctx := context.Background()
	list := func(uri string) ([]ahptypes.DirectoryEntry, error) {
		res, err := cl.ResourceList(ctx, ahptypes.ResourceListParams{Uri: uri})
		if err != nil {
			return nil, err
		}
		return res.Entries, nil
	}
	root, err := list("file:///sandboxes/")
	if err != nil || len(root) != 1 || root[0].Name != "a" || root[0].Type != "directory" {
		t.Fatalf("root %+v %v", root, err)
	}
	entries, err := list("file:///sandboxes/a/work/a")
	if err != nil || len(entries) != 2 || entries[0].Name != "src" || entries[0].Type != "directory" {
		t.Fatalf("folder %+v %v", entries, err)
	}
	if _, err := list("file:///sandboxes/a/missing"); err == nil || !strings.Contains(err.Error(), "-32008") {
		t.Fatalf("missing folder: %v", err)
	}
	if _, err := list("file:///Users/someone"); err == nil {
		t.Fatal("listed a host path")
	}
	res, err := cl.ResourceResolve(ctx, ahptypes.ResourceResolveParams{Uri: "file:///sandboxes/a/work/a/src"})
	if err != nil || res.Type != ahptypes.ResourceTypeDirectory {
		t.Fatalf("resolve %+v %v", res, err)
	}
	read, err := cl.ResourceRead(ctx, ahptypes.ResourceReadParams{Uri: "file:///sandboxes/a/work/a/README.md"})
	if err != nil || read.Data != "# hello\n" || read.Encoding != ahptypes.ContentEncodingUtf8 {
		t.Fatalf("resourceRead %+v %v", read, err)
	}
	if _, err := cl.ResourceRead(ctx, ahptypes.ResourceReadParams{Uri: "file:///sandboxes/a/work/a/missing"}); err == nil || !strings.Contains(err.Error(), "-32008") {
		t.Fatalf("resourceRead of a missing file: %v", err)
	}
	if _, err := cl.ResourceWrite(ctx, ahptypes.ResourceWriteParams{Uri: "file:///sandboxes/a/work/a/README.md", Data: "x"}); err == nil || !strings.Contains(err.Error(), "-32009") {
		t.Fatalf("resourceWrite: %v", err)
	}
	recursive := true
	watch, err := cl.CreateResourceWatch(ctx, ahptypes.CreateResourceWatchParams{Uri: "file:///sandboxes/a/work/a/src", Recursive: &recursive})
	if err != nil || !strings.HasPrefix(watch.Channel, "ahp-resource-watch:/") {
		t.Fatalf("createResourceWatch %+v %v", watch, err)
	}
	snap, _, err := cl.Subscribe(ctx, watch.Channel)
	if err != nil || snap.Snapshot.State.ResourceWatch == nil || snap.Snapshot.State.ResourceWatch.Root != "file:///sandboxes/a/work/a/src" {
		t.Fatalf("watch snapshot %+v %v", snap, err)
	}
	if _, err := cl.CreateResourceWatch(ctx, ahptypes.CreateResourceWatchParams{Uri: "file:///Users/someone"}); err == nil {
		t.Fatal("watched a host path")
	}
	if err := cl.Unsubscribe(ctx, watch.Channel); err != nil {
		t.Fatal(err)
	}

	c := g.client("browse-session")
	id := newUUID()
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{
		Channel: "ahp-session:/" + id, WorkingDirectories: []string{"file:///sandboxes/a/work/a/src"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(gwWait)
	for {
		started := g.d.Started()
		if len(started) > 0 && started[len(started)-1].Argv[0] == "claude-agent-acp" {
			if wd := started[len(started)-1].WorkingDir; wd != "/work/a/src" {
				t.Fatalf("agent started in %q", wd)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGatewayPromptBeforeReady(t *testing.T) {
	g := newGateway(t, "a")
	g.setAgent("a", fakeacp.Config{InitDelay: 300 * time.Millisecond})
	c := g.client("eager")
	id := newUUID()
	s := sess{uri: "ahp-session:/" + id, chat: "ahp-chat:/" + id}
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{Channel: s.uri}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Subscribe(context.Background(), s.chat); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Subscribe(context.Background(), s.uri); err != nil {
		t.Fatal(err)
	}
	c.dispatch(s.uri, &ahptypes.SessionConfigChangedAction{Type: ahptypes.ActionTypeSessionConfigChanged, Config: map[string]json.RawMessage{}})
	if env := c.action(s.uri, ahptypes.ActionTypeSessionConfigChanged); env.RejectionReason != nil {
		t.Fatalf("session/configChanged refused: %s", *env.RejectionReason)
	}
	env := c.finish(s, c.prompt(s, "echo early"))
	if env.RejectionReason != nil || envType(env) != ahptypes.ActionTypeChatTurnComplete {
		t.Fatalf("early prompt: %s %v", envType(env), env.RejectionReason)
	}
	if got := lastTurnText(c.chatState(s)); got != "early" {
		t.Fatalf("answer %q", got)
	}

	g.setAgent("a", fakeacp.Config{InitDelay: 300 * time.Millisecond, FailInitialize: true})
	id = newUUID()
	f := sess{uri: "ahp-session:/" + id, chat: "ahp-chat:/" + id}
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{Channel: f.uri}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Subscribe(context.Background(), f.chat); err != nil {
		t.Fatal(err)
	}
	env = c.finish(f, c.prompt(f, "echo never"))
	if errorTypeOf(env) != "agentInitializeFailed" {
		t.Fatalf("queued turn of a failed session: %s %s %v", envType(env), errorTypeOf(env), env.RejectionReason)
	}
}

func TestGatewayBackendWithoutProcesses(t *testing.T) {
	g := startGateway(t,
		fakesbx.Sandbox{ID: "dn", Name: "dn", Kits: claudeKits(t), NoProcesses: true},
		fakesbx.Sandbox{ID: "a", Name: "a", Kits: claudeKits(t)})
	root, _, err := g.client("docker-next").Subscribe(context.Background(), ahptypes.RootResourceURI)
	if err != nil {
		t.Fatal(err)
	}
	if agents := root.Snapshot.State.Root.Agents; len(agents) != 1 || agents[0].DisplayName != "claude · a" {
		t.Fatalf("agents %+v", agents)
	}
}

func TestGatewayWakesStoppedSandbox(t *testing.T) {
	g := startGateway(t,
		fakesbx.Sandbox{ID: "z", Name: "z", Kits: claudeKits(t), WorkingDir: "/work/z"},
		fakesbx.Sandbox{ID: "unseen", Name: "unseen", Status: "stopped", Kits: claudeKits(t)})
	c := g.client("waker")
	g.d.SetStatus("z", "stopped")
	c.next(func(ev ahp.ClientEvent) bool {
		a, ok := ev.Event.(ahp.SubscriptionEventAction)
		changed, _ := a.Envelope.Action.Value.(*ahptypes.RootAgentsChangedAction)
		return ok && changed != nil && len(changed.Agents) == 1 && changed.Agents[0].DisplayName == "claude · z (stopped)"
	})

	s := c.ready("")
	if n := g.d.SandboxStarts("z"); n != 1 {
		t.Fatalf("%d sandbox starts, want 1", n)
	}
	if env := c.finish(s, c.prompt(s, "echo awake")); envType(env) != ahptypes.ActionTypeChatTurnComplete {
		t.Fatalf("prompt: %s %v", envType(env), env.RejectionReason)
	}
	if got := lastTurnText(c.chatState(s)); got != "awake" {
		t.Fatalf("answer %q", got)
	}
	if wd := c.sessionState(s).WorkingDirectories; len(wd) != 1 || wd[0] != "file:///sandboxes/local:z/" {
		t.Fatalf("working directories %v", wd)
	}
	if started := g.d.Started(); len(started) == 0 || started[len(started)-1].WorkingDir != "/work/z" {
		t.Fatalf("agent started %+v", started)
	}
	root, _, err := g.client("after").Subscribe(context.Background(), ahptypes.RootResourceURI)
	if err != nil {
		t.Fatal(err)
	}
	if agents := root.Snapshot.State.Root.Agents; len(agents) != 1 || agents[0].DisplayName != "claude · z" {
		t.Fatalf("agents after waking %+v", agents)
	}
}
