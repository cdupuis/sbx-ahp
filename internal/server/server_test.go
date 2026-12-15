package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/token"
)

func dialStatus(t *testing.T, url string, header http.Header) int {
	t.Helper()
	ws, resp, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPHeader: header})
	if err == nil {
		ws.CloseNow()
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		t.Fatalf("dial failed without a response: %v", err)
	}
	return resp.StatusCode
}

func TestAuth(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	other, _ := token.Generate()
	for name, tc := range map[string]struct {
		url    string
		header http.Header
	}{
		"no header":      {hs.url, nil},
		"wrong token":    {hs.url, http.Header{"Authorization": {"Bearer " + other}}},
		"not bearer":     {hs.url, http.Header{"Authorization": {"Basic " + hs.tok}}},
		"query token":    {hs.url + "?token=" + hs.tok, nil},
		"query tkn":      {hs.url + "?tkn=" + hs.tok, nil},
		"empty bearer":   {hs.url, http.Header{"Authorization": {"Bearer "}}},
		"token as value": {hs.url, http.Header{"Authorization": {hs.tok}}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := dialStatus(t, tc.url, tc.header); got != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", got)
			}
		})
	}
	c, res := hs.connect("auth-ok")
	if res.ProtocolVersion != ahptypes.ProtocolVersion {
		t.Fatalf("protocolVersion %q", res.ProtocolVersion)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(hs.srv.URL + "/other")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other path: %d", resp.StatusCode)
	}
}

func TestOrigin(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	h := hs.header()
	h.Set("Origin", "https://evil.example")
	if got := dialStatus(t, hs.url, h); got != http.StatusForbidden {
		t.Fatalf("evil origin: %d", got)
	}

	hs = newHarness(t, harnessOptions{allowOrigins: []string{"https://ok.example"}})
	for origin, want := range map[string]int{
		"https://ok.example":     http.StatusSwitchingProtocols,
		"HTTPS://OK.example:443": http.StatusSwitchingProtocols,
		"https://ok.example:444": http.StatusForbidden,
		"http://ok.example":      http.StatusForbidden,
		"null":                   http.StatusForbidden,
	} {
		h := hs.header()
		h.Set("Origin", origin)
		if got := dialStatus(t, hs.url, h); got != want {
			t.Errorf("origin %q: %d, want %d", origin, got, want)
		}
	}
	if got := dialStatus(t, hs.url, hs.header()); got != http.StatusSwitchingProtocols {
		t.Fatalf("no origin: %d", got)
	}
}

func TestMaxClients(t *testing.T) {
	hs := newHarness(t, harnessOptions{maxClients: 1})
	hs.connect("first")
	if got := dialStatus(t, hs.url, hs.header()); got != http.StatusServiceUnavailable {
		t.Fatalf("second client: %d", got)
	}
}

func TestTokenRotationClosesClients(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "token")
	tok, err := token.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	hs.tokens.set(tok, true)
	hs.tok = tok
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go WatchToken(ctx, path, 20*time.Millisecond, hs.tokens, slog.New(slog.DiscardHandler), func(reason string) {
		hs.host.CloseAll(websocket.StatusPolicyViolation, reason)
	})

	r := hs.raw()
	r.initialize()
	old := hs.tok
	newTok, err := token.Rotate(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.closeStatus(); got != websocket.StatusPolicyViolation {
		t.Fatalf("close after rotation %d, want 1008", got)
	}
	if got := dialStatus(t, hs.url, http.Header{"Authorization": {"Bearer " + old}}); got != http.StatusUnauthorized {
		t.Fatalf("old token after rotation: %d", got)
	}
	hs.tok = newTok
	hs.connect("rotated")

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(waitTimeout)
	for dialStatus(t, hs.url, hs.header()) != http.StatusServiceUnavailable {
		if time.Now().After(deadline) {
			t.Fatal("an unsafe token file did not make upgrades answer 503")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestVersionNegotiation(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	for _, tc := range []struct {
		offered []string
		want    string
	}{
		{[]string{"1.2.0", "1.1.0", "1.0.0"}, "1.2.0"},
		{[]string{"0.9.0"}, "0.9.0"},
		{[]string{"1.0.0"}, "1.0.0"},
	} {
		c := hs.dial()
		res, err := c.Initialize(context.Background(), "v", tc.offered, nil)
		if err != nil {
			t.Fatalf("%v: %v", tc.offered, err)
		}
		if res.ProtocolVersion != tc.want {
			t.Errorf("%v selected %q, want %q", tc.offered, res.ProtocolVersion, tc.want)
		}
		c.Shutdown(context.Background())
	}
	for _, offered := range []string{`["2.0.0"]`, `["0.8.0"]`, `["banana"]`} {
		r := hs.raw()
		r.send(`{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"channel":"ahp-root://","clientId":"v","protocolVersions":` + offered + `}}`)
		m := r.recv()
		if code := errorCode(t, m); code != ahptypes.ErrorCodeUnsupportedProtocolVersion {
			t.Fatalf("%s: code %d", offered, code)
		}
		var e struct {
			Data ahptypes.UnsupportedProtocolVersionErrorData `json:"data"`
		}
		_ = json.Unmarshal(m["error"], &e)
		if len(e.Data.SupportedVersions) == 0 {
			t.Fatalf("%s: no supportedVersions in %s", offered, m["error"])
		}
		if got := r.closeStatus(); got != websocket.StatusProtocolError {
			t.Fatalf("%s: close %d, want 1002", offered, got)
		}
	}
}

func TestProtocolErrors(t *testing.T) {
	hs := newHarness(t, harnessOptions{})

	r := hs.raw()
	r.send(`{"jsonrpc":"2.0","id":1,"method":"listSessions","params":{"channel":"ahp-root://"}}`)
	if m := r.recv(); errorCode(t, m) != -32600 || !strings.Contains(string(m["error"]), "initialize first") {
		t.Fatalf("before initialize: %s", m["error"])
	}
	r.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if m := r.recv(); string(m["result"]) != "null" {
		t.Fatalf("ping before initialize: %v", m)
	}
	r.initialize()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"initialize","params":{"channel":"ahp-root://","clientId":"raw","protocolVersions":["1.1.0"]}}`)
	if m := r.recv(); errorCode(t, m) != -32600 || !strings.Contains(string(m["error"]), "already initialized") {
		t.Fatalf("second initialize: %s", m["error"])
	}
	r.send(`[{"jsonrpc":"2.0","id":4,"method":"ping"}]`)
	if m := r.recv(); errorCode(t, m) != -32600 {
		t.Fatalf("batch: %v", m)
	}
	r.send(`{"jsonrpc":"2.0","id":"five","method":"ping","params":{"channel":"ahp-root://"}}`)
	if m := r.recv(); errorCode(t, m) != -32600 || string(m["id"]) != `"five"` {
		t.Fatalf("string id: %v", m)
	}
	r.send(`{"jsonrpc":"2.0","id":6,"method":"listSessions","params":{}}`)
	if m := r.recv(); errorCode(t, m) != -32602 {
		t.Fatalf("missing channel: %v", m)
	}
	r.send(`{"jsonrpc":"2.0","id":7,"method":"dispatchAction","params":{"channel":"ahp-root://","clientSeq":1,"action":{"type":"root/configChanged","config":{}}}}`)
	if m := r.recv(); errorCode(t, m) != -32600 {
		t.Fatalf("dispatchAction with id: %v", m)
	}
	r.send(`{"jsonrpc":"2.0","id":99,"result":null}`)
	r.send(`{"jsonrpc":"2.0","id":8,"method":"ping","params":{"channel":"ahp-root://"}}`)
	if m := r.recv(); string(m["id"]) != "8" {
		t.Fatalf("a client response was not dropped: %v", m)
	}
	r.send(`{nope`)
	if m := r.recv(); errorCode(t, m) != -32700 || string(m["id"]) != "null" {
		t.Fatalf("parse error: %v", m)
	}
	if got := r.closeStatus(); got != websocket.StatusInvalidFramePayloadData {
		t.Fatalf("parse error close %d, want 1007", got)
	}

	r = hs.raw()
	if err := r.ws.Write(context.Background(), websocket.MessageBinary, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got := r.closeStatus(); got != websocket.StatusUnsupportedData {
		t.Fatalf("binary frame close %d, want 1003", got)
	}
}

func TestRefusedMethods(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	c, _ := hs.connect("refusals")
	ctx := context.Background()
	if _, err := c.ResourceList(ctx, ahptypes.ResourceListParams{Uri: "file:///"}); rpcCode(t, err) != ahptypes.ErrorCodePermissionDenied {
		t.Fatalf("resourceList: %v", err)
	}
	if err := c.Request(ctx, "runAutomation", map[string]string{"channel": "ahp-root://"}, nil); rpcCode(t, err) != ahptypes.ErrorCodeMethodNotFound {
		t.Fatalf("runAutomation: %v", err)
	}
	if err := c.Request(ctx, "frobnicate", map[string]string{"channel": "ahp-root://"}, nil); rpcCode(t, err) != ahptypes.ErrorCodeMethodNotFound {
		t.Fatalf("unknown method: %v", err)
	}
	if err := c.Request(ctx, "disposeSession", ahptypes.DisposeSessionParams{Channel: sessionURI}, nil); rpcCode(t, err) != ahptypes.ErrorCodeNotFound {
		t.Fatalf("disposeSession unknown: %v", err)
	}
	if err := c.Request(ctx, "disposeTerminal", ahptypes.DisposeTerminalParams{Channel: "ahp-terminal:/x"}, nil); rpcCode(t, err) != ahptypes.ErrorCodeNotFound {
		t.Fatalf("disposeTerminal unknown: %v", err)
	}
	if _, _, err := c.Subscribe(ctx, sessionURI); rpcCode(t, err) != ahptypes.ErrorCodeSessionNotFound {
		t.Fatalf("subscribe unknown session: %v", err)
	}
	if _, _, err := c.Subscribe(ctx, "ahp-chat:/nope"); rpcCode(t, err) != ahptypes.ErrorCodeNotFound {
		t.Fatalf("subscribe unknown chat: %v", err)
	}
}

func TestCreateSessionErrors(t *testing.T) {
	hs := newHarness(t, harnessOptions{hostOpts: host.Options{MaxSessionsPerSandbox: 1}})
	c, _ := hs.connect("create")
	ctx := context.Background()
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: sessionURI}, nil); rpcCode(t, err) != ahptypes.ErrorCodeProviderNotFound {
		t.Fatalf("no agents: %v", err)
	}
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one"), readySandbox("cloud:b2", "two")})
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: sessionURI}, nil); rpcCode(t, err) != ahptypes.ErrorCodeProviderNotFound {
		t.Fatalf("two agents and no provider: %v", err)
	}
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: "ahp-session:/not-a-uuid"}, nil); rpcCode(t, err) != ahptypes.ErrorCodeInvalidParams {
		t.Fatalf("bad uri: %v", err)
	}
	provider := "local:a1"
	wrongDir := "file:///sandboxes/two/x"
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: sessionURI, Provider: &provider, WorkingDirectories: []string{wrongDir}}, nil); rpcCode(t, err) != ahptypes.ErrorCodeInvalidParams {
		t.Fatalf("working directory in another sandbox: %v", err)
	}
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: sessionURI, Provider: &provider}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: sessionURI, Provider: &provider}, nil); rpcCode(t, err) != ahptypes.ErrorCodeSessionAlreadyExists {
		t.Fatalf("existing: %v", err)
	}
	second := "ahp-session:/11111111-2222-4333-8444-555555555555"
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: second, Provider: &provider}, nil); rpcCode(t, err) != ahptypes.ErrorCodePermissionDenied {
		t.Fatalf("over the limit: %v", err)
	}
	cloud := "cloud:b2"
	dir := "file:///sandboxes/cloud:two/src%20code"
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: second, Provider: &cloud, WorkingDirectories: []string{dir}}, nil); err != nil {
		t.Fatalf("cloud session with a named working directory: %v", err)
	}
	res, _, err := c.Subscribe(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Snapshot.State.Session.WorkingDirectories; len(got) != 1 || got[0] != dir {
		t.Fatalf("workingDirectories %v", got)
	}
}

func TestRejectedActionsEchoWithOrigin(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	c, _ := hs.connect("rejects")
	createSession(t, c, sessionURI)
	chatURI := "ahp-chat:/" + strings.TrimPrefix(sessionURI, "ahp-session:/")
	ctx := context.Background()
	for _, uri := range []string{sessionURI, chatURI} {
		if _, _, err := c.Subscribe(ctx, uri); err != nil {
			t.Fatal(err)
		}
	}
	send := func(channel string, clientSeq int64, action string) {
		t.Helper()
		params := json.RawMessage(`{"channel":"` + channel + `","clientSeq":` + jsonInt(clientSeq) + `,"action":` + action + `}`)
		if err := c.Notify(ctx, "dispatchAction", params); err != nil {
			t.Fatal(err)
		}
	}
	expectRejected := func(clientSeq int64, reason string) {
		t.Helper()
		ev := c.next(t, func(ev ahp.ClientEvent) bool {
			a, ok := ev.Event.(ahp.SubscriptionEventAction)
			return ok && a.Envelope.Origin != nil && a.Envelope.Origin.ClientSeq == clientSeq
		})
		env := ev.Event.(ahp.SubscriptionEventAction).Envelope
		if env.RejectionReason == nil || !strings.Contains(*env.RejectionReason, reason) {
			t.Fatalf("clientSeq %d: rejection %v, want %q", clientSeq, env.RejectionReason, reason)
		}
		if env.Origin.ClientId != "rejects" {
			t.Fatalf("origin clientId %q", env.Origin.ClientId)
		}
	}

	// The AHP client cannot decode a malformed action, so read its echo raw.
	r := hs.raw()
	r.initialize()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"subscribe","params":{"channel":"` + chatURI + `"}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","method":"dispatchAction","params":{"channel":"` + chatURI + `","clientSeq":1,"action":{"type":"chat/turnStarted","turnId":7}}}`)
	m := r.recv()
	var env struct {
		Action          json.RawMessage        `json:"action"`
		Origin          *ahptypes.ActionOrigin `json:"origin"`
		RejectionReason string                 `json:"rejectionReason"`
	}
	if err := json.Unmarshal(m["params"], &env); err != nil {
		t.Fatal(err)
	}
	if env.RejectionReason != "malformed action" || string(env.Action) != `{"type":"chat/turnStarted","turnId":7}` || env.Origin == nil {
		t.Fatalf("malformed echo %s", m["params"])
	}
	send(chatURI, 1, `{"type":"chat/pendingMessageSet","kind":"queued","id":"q","message":{"text":"hi"}}`)
	expectRejected(1, "chat/pendingMessageSet is not supported by sbx-ahp")
	send(chatURI, 2, `{"type":"chat/turnStarted","turnId":"t1","startedAt":"2026-12-15T00:00:00.000Z","message":{"text":"hi"}}`)
	expectRejected(2, "the session is not ready")
	send(sessionURI, 3, `{"type":"session/ready"}`)
	expectRejected(3, "dispatched by the server only")
	send(sessionURI, 4, `{"type":"session/nonsense"}`)
	expectRejected(4, "unknown action type")
	send(chatURI, 5, `{"type":"session/titleChanged","title":"x"}`)
	expectRejected(5, "does not apply to this channel")
	send(chatURI, 7, `{"type":"chat/toolCallConfirmed","turnId":"t","toolCallId":"x","approved":true,"editedToolInput":"{}"}`)
	expectRejected(7, "editing tool input is not supported by sbx-ahp")
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func titleAction(title string) ahptypes.StateAction {
	return ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{Type: ahptypes.ActionTypeSessionTitleChanged, Title: title}}
}

func TestStateOnlyActionsAndSummary(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	c, init := hs.connect("titles", ahptypes.RootResourceURI)
	root := init.Snapshots[0].State.Root
	if root == nil || root.Terminals == nil || len(root.Agents) != 1 || root.Agents[0].DisplayName != "claude · one" {
		t.Fatalf("root snapshot %+v", root)
	}
	if root.Agents[0].Provider != "locala1" {
		t.Fatalf("provider %q", root.Agents[0].Provider)
	}
	if m := root.Agents[0].Models; len(m) != 1 || m[0].Id != "default" || m[0].Provider != "locala1" {
		t.Fatalf("models %+v", m)
	}
	createSession(t, c, sessionURI)
	c.next(t, func(ev ahp.ClientEvent) bool { _, ok := ev.Event.(ahp.SubscriptionEventSessionAdded); return ok })
	if _, _, err := c.Subscribe(context.Background(), sessionURI); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Dispatch(context.Background(), sessionURI, titleAction("Renamed")); err != nil {
		t.Fatal(err)
	}
	env := c.nextAction(t, ahptypes.ActionTypeSessionTitleChanged)
	if env.RejectionReason != nil || env.Origin == nil || env.Origin.ClientId != "titles" {
		t.Fatalf("echo %+v", env)
	}
	ev := c.next(t, func(ev ahp.ClientEvent) bool {
		_, ok := ev.Event.(ahp.SubscriptionEventSessionSummaryChanged)
		return ok
	})
	changes := ev.Event.(ahp.SubscriptionEventSessionSummaryChanged).Params.Changes
	if changes.Title == nil || *changes.Title != "Renamed" || changes.Resource != nil || changes.Provider != nil {
		t.Fatalf("summary changes %+v", changes)
	}
	var list ahptypes.ListSessionsResult
	if err := c.Request(context.Background(), "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Title != "Renamed" {
		t.Fatalf("listSessions %+v", list)
	}

	if _, err := c.Dispatch(context.Background(), ahptypes.RootResourceURI, ahptypes.StateAction{Value: &ahptypes.RootConfigChangedAction{
		Type: ahptypes.ActionTypeRootConfigChanged, Config: map[string]json.RawMessage{"x": json.RawMessage("1")},
	}}); err != nil {
		t.Fatal(err)
	}
	if env := c.nextAction(t, ahptypes.ActionTypeRootConfigChanged); env.RejectionReason != nil {
		t.Fatalf("root/configChanged refused: %s", *env.RejectionReason)
	}
}

func TestListSessionsPaging(t *testing.T) {
	fixed := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	hs := newHarness(t, harnessOptions{hostOpts: host.Options{Now: func() time.Time { return fixed }}})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	c, _ := hs.connect("pages")
	uris := []string{
		"ahp-session:/00000000-0000-4000-8000-000000000003",
		"ahp-session:/00000000-0000-4000-8000-000000000001",
		"ahp-session:/00000000-0000-4000-8000-000000000002",
	}
	for _, u := range uris {
		createSession(t, c, u)
	}
	var seen []string
	var cursor *string
	for {
		limit := int64(2)
		var page ahptypes.ListSessionsResult
		if err := c.Request(context.Background(), "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI, Limit: &limit, Cursor: cursor}, &page); err != nil {
			t.Fatal(err)
		}
		for _, s := range page.Items {
			seen = append(seen, s.Resource)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("paged %d sessions", len(seen))
	}
	for i := 1; i < len(seen); i++ {
		if seen[i-1] > seen[i] {
			t.Fatalf("equal modifiedAt must order by URI: %v", seen)
		}
	}
}

func TestReconnectReplay(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	a, _ := hs.connect("client-a")
	createSession(t, a, sessionURI)
	if _, _, err := a.Subscribe(context.Background(), sessionURI); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Dispatch(context.Background(), sessionURI, titleAction("one")); err != nil {
		t.Fatal(err)
	}
	last := a.nextAction(t, ahptypes.ActionTypeSessionTitleChanged).ServerSeq
	a.Shutdown(context.Background())

	b, _ := hs.connect("client-b")
	for _, title := range []string{"two", "three"} {
		if _, err := b.Dispatch(context.Background(), sessionURI, titleAction(title)); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := b.Subscribe(context.Background(), sessionURI); err != nil {
		t.Fatal(err)
	}

	a2 := hs.dial()
	res, err := a2.Reconnect(context.Background(), "client-a", last, []string{sessionURI, "ahp-session:/99999999-0000-4000-8000-000000000000"})
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
	if !ok {
		t.Fatalf("got %T, want replay", res.Value)
	}
	var titles []string
	prev := last
	for _, env := range replay.Actions {
		if env.ServerSeq <= prev {
			t.Fatalf("replay out of order: %d after %d", env.ServerSeq, prev)
		}
		prev = env.ServerSeq
		if a, ok := env.Action.Value.(*ahptypes.SessionTitleChangedAction); ok {
			titles = append(titles, a.Title)
		}
	}
	if strings.Join(titles, ",") != "two,three" {
		t.Fatalf("replayed titles %v", titles)
	}
	if len(replay.Missing) != 1 {
		t.Fatalf("missing %v", replay.Missing)
	}

	// The reconnected client keeps its clientSeq mark: clientSeq 1 was used.
	if err := a2.Notify(context.Background(), "dispatchAction", ahptypes.DispatchActionParams{Channel: sessionURI, ClientSeq: 1, Action: titleAction("stale")}); err != nil {
		t.Fatal(err)
	}
	if err := a2.Notify(context.Background(), "dispatchAction", ahptypes.DispatchActionParams{Channel: sessionURI, ClientSeq: 2, Action: titleAction("fresh")}); err != nil {
		t.Fatal(err)
	}
	a2.AttachSubscription(sessionURI)
	env := a2.nextAction(t, ahptypes.ActionTypeSessionTitleChanged)
	if got := env.Action.Value.(*ahptypes.SessionTitleChangedAction).Title; got != "fresh" {
		t.Fatalf("first applied title after reconnect %q, want fresh", got)
	}

	res, err = a2.Reconnect(context.Background(), "client-a", prev+1_000_000, []string{sessionURI})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Value.(*ahptypes.ReconnectSnapshotResult); !ok {
		t.Fatalf("a lastSeenServerSeq from the future got %T, want snapshot", res.Value)
	}
}

func TestReconnectAfterBufferGetsSnapshot(t *testing.T) {
	hs := newHarness(t, harnessOptions{hostOpts: host.Options{ReplayMaxEnvelopes: 3}})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	a, init := hs.connect("client-a")
	createSession(t, a, sessionURI)
	for i := range 5 {
		if _, err := a.Dispatch(context.Background(), sessionURI, titleAction(jsonInt(int64(i)))); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := hs.dial()
	res, err := b.Reconnect(context.Background(), "client-a", init.ServerSeq, []string{sessionURI})
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := res.Value.(*ahptypes.ReconnectSnapshotResult)
	if !ok {
		t.Fatalf("got %T, want snapshot", res.Value)
	}
	if len(snap.Snapshots) != 1 || snap.Snapshots[0].State.Session.Title != "4" {
		t.Fatalf("snapshot %+v", snap.Snapshots)
	}
}

func TestClientSeqDeduplication(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	c, _ := hs.connect("dedupe")
	createSession(t, c, sessionURI)
	if _, _, err := c.Subscribe(context.Background(), sessionURI); err != nil {
		t.Fatal(err)
	}
	notify := func(c *testClient, seq int64, title string) {
		t.Helper()
		if err := c.Notify(context.Background(), "dispatchAction", ahptypes.DispatchActionParams{Channel: sessionURI, ClientSeq: seq, Action: titleAction(title)}); err != nil {
			t.Fatal(err)
		}
	}
	notify(c, 5, "a")
	notify(c, 5, "b")
	notify(c, 4, "c")
	notify(c, 6, "d")
	var got []string
	for range 2 {
		env := c.nextAction(t, ahptypes.ActionTypeSessionTitleChanged)
		got = append(got, env.Action.Value.(*ahptypes.SessionTitleChangedAction).Title)
	}
	if strings.Join(got, ",") != "a,d" {
		t.Fatalf("applied %v, want a,d", got)
	}

	c2, _ := hs.connect("dedupe", sessionURI)
	notify(c2, 1, "after-initialize")
	env := c2.nextAction(t, ahptypes.ActionTypeSessionTitleChanged)
	if title := env.Action.Value.(*ahptypes.SessionTitleChangedAction).Title; title != "after-initialize" {
		t.Fatalf("clientSeq 1 after initialize applied %q", title)
	}
}

func TestNotificationsBeforeInitializeAreDropped(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	r := hs.raw()
	r.send(`{"jsonrpc":"2.0","method":"dispatchAction","params":{"channel":"ahp-root://","clientSeq":1,"action":{"type":"root/configChanged","config":{}}}}`)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if m := r.recv(); string(m["id"]) != "1" {
		t.Fatalf("a notification before initialize was answered: %v", m)
	}
}

func TestInUseFollowsSessions(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one"), readySandbox("cloud:b2", "two")})
	c, _ := hs.connect("usage")
	if got := hs.host.InUse("cloud"); len(got) != 0 {
		t.Fatalf("in use before any session: %v", got)
	}
	provider := "cloud:b2"
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{Channel: sessionURI, Provider: &provider}, nil); err != nil {
		t.Fatal(err)
	}
	got := hs.host.InUse("cloud")
	if len(got) != 1 || got[0].Sandbox != "cloud:b2" || time.Since(got[0].LastActivity) > time.Minute {
		t.Fatalf("in use after createSession: %+v", got)
	}
	if local := hs.host.InUse("local"); len(local) != 0 {
		t.Fatalf("local in use: %v", local)
	}
	if err := c.Request(context.Background(), "disposeSession", ahptypes.DisposeSessionParams{Channel: sessionURI}, nil); err != nil {
		t.Fatal(err)
	}
	if got := hs.host.InUse("cloud"); len(got) != 0 {
		t.Fatalf("in use after disposeSession: %v", got)
	}
}

func TestQueryToken(t *testing.T) {
	hs := newHarness(t, harnessOptions{queryToken: true, allowOrigins: []string{"vscode-file://vscode-app"}})
	other, _ := token.Generate()
	vscode := http.Header{"Origin": {"vscode-file://vscode-app"}}
	if got := dialStatus(t, hs.url+"?tkn="+hs.tok, vscode); got != http.StatusSwitchingProtocols {
		t.Fatalf("query token from VS Code's origin: %d", got)
	}
	if got := dialStatus(t, hs.url+"?tkn="+other, vscode); got != http.StatusUnauthorized {
		t.Fatalf("wrong query token: %d", got)
	}
	if got := dialStatus(t, hs.url+"?token="+hs.tok, vscode); got != http.StatusUnauthorized {
		t.Fatalf("token under another parameter name: %d", got)
	}
	if got := dialStatus(t, hs.url+"?tkn="+hs.tok, http.Header{"Origin": {"https://evil.example"}}); got != http.StatusForbidden {
		t.Fatalf("query token from a disallowed origin: %d", got)
	}
	if got := dialStatus(t, hs.url, hs.header()); got != http.StatusSwitchingProtocols {
		t.Fatalf("header token with query tokens on: %d", got)
	}
}

func TestLocalWorkingDirectoryIsIgnored(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	hs.host.SetSandboxes([]catalog.Sandbox{readySandbox("local:a1", "one")})
	c, _ := hs.connect("vscode")
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{
		Channel: sessionURI, WorkingDirectories: []string{"file:///Users/someone/project"},
	}, nil); err != nil {
		t.Fatalf("createSession with a local folder: %v", err)
	}
	res, _, err := c.Subscribe(context.Background(), sessionURI)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Snapshot.State.Session.WorkingDirectories; len(got) != 1 || got[0] != "file:///sandboxes/local:a1/work" {
		t.Fatalf("workingDirectories %v", got)
	}
}

func TestResolveSessionConfigIsEmpty(t *testing.T) {
	hs := newHarness(t, harnessOptions{})
	c, _ := hs.connect("config")
	var res ahptypes.ResolveSessionConfigResult
	err := c.Request(context.Background(), "resolveSessionConfig", ahptypes.ResolveSessionConfigParams{
		Channel: ahptypes.RootResourceURI, Config: map[string]json.RawMessage{"x": json.RawMessage(`1`)},
	}, &res)
	if err != nil {
		t.Fatal(err)
	}
	if res.Schema.Type != "object" || len(res.Schema.Properties) != 0 || string(res.Values["x"]) != "1" {
		t.Fatalf("result %+v", res)
	}
}
