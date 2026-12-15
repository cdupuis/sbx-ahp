package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
	"github.com/cdupuis/sbx-ahp/internal/token"
)

const waitTimeout = 5 * time.Second

type harness struct {
	t      *testing.T
	host   *host.Host
	srv    *httptest.Server
	server *Server
	tokens *TokenStore
	tok    string
	url    string
}

type harnessOptions struct {
	hostOpts     host.Options
	allowOrigins []string
	maxClients   int
	queryToken   bool
}

func newHarness(t *testing.T, o harnessOptions) *harness {
	t.Helper()
	tok, err := token.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := host.New(o.hostOpts)
	go h.Run(ctx)
	if o.maxClients == 0 {
		o.maxClients = 8
	}
	tokens := NewTokenStore(tok)
	s := New(Options{Host: h, Tokens: tokens, AllowOrigins: o.allowOrigins, AllowQueryToken: o.queryToken, MaxClients: o.maxClients})
	srv := httptest.NewServer(s)
	t.Cleanup(func() {
		h.CloseAll(websocket.StatusGoingAway, "test over")
		srv.Close()
		s.Wait()
		cancel()
	})
	return &harness{t: t, host: h, srv: srv, server: s, tokens: tokens, tok: tok,
		url: "ws" + strings.TrimPrefix(srv.URL, "http") + "/ahp"}
}

func (hs *harness) header() http.Header {
	return http.Header{"Authorization": {"Bearer " + hs.tok}}
}

// readySandbox returns an exposed sandbox whose agent is ready.
func readySandbox(id, name string) catalog.Sandbox {
	return catalog.Sandbox{
		ID: catalog.SandboxID(id), Name: name, Status: sbx.StatusRunning,
		Agent: catalog.Ready{Launch: catalog.Launch{Agent: "com.docker.kit/claude", Kit: "claude", Argv: []string{"claude-agent-acp"}, DefaultCwd: "/work"}},
	}
}

type testClient struct {
	*ahp.Client
	events *ahp.EventStream
}

// connect dials with the token and initializes as clientID.
func (hs *harness) connect(clientID string, subs ...string) (*testClient, *ahptypes.InitializeResult) {
	hs.t.Helper()
	c := hs.dial()
	res, err := c.Initialize(context.Background(), clientID, []string{ahptypes.ProtocolVersion}, subs)
	if err != nil {
		hs.t.Fatalf("initialize: %v", err)
	}
	for _, uri := range subs {
		c.AttachSubscription(uri)
	}
	return c, res
}

func (hs *harness) dial() *testClient {
	hs.t.Helper()
	tr, err := ahpws.Connect(context.Background(), hs.url, ahpws.DialOptions{HTTPHeader: hs.header()})
	if err != nil {
		hs.t.Fatalf("dial: %v", err)
	}
	cfg := ahp.DefaultConfig()
	cfg.SubscriptionBuffer = 4096
	cfg.DefaultRequestTimeout = waitTimeout
	c, err := ahp.Connect(context.Background(), tr, cfg)
	if err != nil {
		hs.t.Fatal(err)
	}
	hs.t.Cleanup(func() { c.Shutdown(context.Background()) })
	return &testClient{Client: c, events: c.Events()}
}

// next returns the next event that matches, or fails the test.
func (c *testClient) next(t *testing.T, match func(ahp.ClientEvent) bool) ahp.ClientEvent {
	t.Helper()
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-c.events.Events():
			if !ok {
				t.Fatal("event stream closed")
			}
			if match(ev) {
				return ev
			}
		case <-timer.C:
			t.Fatal("timed out waiting for an event")
		}
	}
}

// nextAction returns the next action envelope of the given type.
func (c *testClient) nextAction(t *testing.T, actionType ahptypes.ActionType) ahptypes.ActionEnvelope {
	t.Helper()
	ev := c.next(t, func(ev ahp.ClientEvent) bool {
		a, ok := ev.Event.(ahp.SubscriptionEventAction)
		return ok && envelopeType(a.Envelope) == actionType
	})
	return ev.Event.(ahp.SubscriptionEventAction).Envelope
}

func envelopeType(e ahptypes.ActionEnvelope) ahptypes.ActionType {
	b, _ := json.Marshal(e.Action)
	var probe struct {
		Type ahptypes.ActionType `json:"type"`
	}
	_ = json.Unmarshal(b, &probe)
	return probe.Type
}

func rpcCode(t *testing.T, err error) int32 {
	t.Helper()
	rpc, ok := err.(*ahp.RPCError)
	if !ok {
		t.Fatalf("error %v is not an RPC error", err)
	}
	return rpc.Code
}

const sessionURI = "ahp-session:/0b7e2a1c-3d4f-4a5b-8c6d-7e8f9a0b1c2d"

func createSession(t *testing.T, c *testClient, uri string) {
	t.Helper()
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{Channel: uri}, nil); err != nil {
		t.Fatalf("createSession: %v", err)
	}
}

// rawConn is a WebSocket connection that speaks JSON-RPC by hand.
type rawConn struct {
	t  *testing.T
	ws *websocket.Conn
}

func (hs *harness) raw() *rawConn {
	hs.t.Helper()
	ws, _, err := websocket.Dial(context.Background(), hs.url, &websocket.DialOptions{HTTPHeader: hs.header()})
	if err != nil {
		hs.t.Fatal(err)
	}
	hs.t.Cleanup(func() { ws.CloseNow() })
	return &rawConn{t: hs.t, ws: ws}
}

func (r *rawConn) send(s string) {
	r.t.Helper()
	if err := r.ws.Write(context.Background(), websocket.MessageText, []byte(s)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rawConn) recv() map[string]json.RawMessage {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	_, data, err := r.ws.Read(ctx)
	if err != nil {
		r.t.Fatalf("read: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		r.t.Fatal(err)
	}
	return m
}

// closeStatus reads until the server closes and returns the close code.
func (r *rawConn) closeStatus() websocket.StatusCode {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	for {
		if _, _, err := r.ws.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func errorCode(t *testing.T, m map[string]json.RawMessage) int32 {
	t.Helper()
	var e struct {
		Code int32 `json:"code"`
	}
	if err := json.Unmarshal(m["error"], &e); err != nil {
		t.Fatalf("not an error response: %s", m["error"])
	}
	return e.Code
}

func (r *rawConn) initialize() {
	r.t.Helper()
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"channel":"ahp-root://","clientId":"raw","protocolVersions":["1.1.0"]}}`)
	if m := r.recv(); m["result"] == nil {
		r.t.Fatalf("initialize failed: %s", m["error"])
	}
}
