package host

import (
	"encoding/json"
	"strings"

	"github.com/coder/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Conn is one client connection as the host sees it. Its fields belong to the
// host goroutine.
type Conn struct {
	h        *Host
	peer     Peer
	ready    bool
	clientID string
	version  string
	subs     map[string]bool
	closed   bool
	watches  int
}

// Open registers a connection.
func (h *Host) Open(peer Peer) *Conn {
	c := &Conn{h: h, peer: peer, subs: map[string]bool{}}
	h.do(func() { h.conns[c] = struct{}{} })
	return c
}

// Handle processes one inbound message in arrival order.
func (c *Conn) Handle(in Inbound) {
	c.h.do(func() {
		if !c.closed {
			c.handle(in)
		}
	})
}

// Close unregisters the connection. Its sessions and terminals stay.
func (c *Conn) Close() {
	c.h.do(func() {
		if c.closed {
			return
		}
		c.closed = true
		h := c.h
		delete(h.conns, c)
		for uri, ch := range h.channels {
			if ch.kind == kindWatch && ch.watcher == c {
				h.releaseWatch(c, uri)
			}
		}
		for uri := range c.subs {
			if ch := h.channels[uri]; ch != nil {
				delete(ch.subs, c)
			}
		}
		if m := h.marks[c.clientID]; m != nil && c.ready {
			m.conns--
			m.closedAt = h.now()
		}
		h.log.Info("Client disconnected", "remote", c.peer.RemoteAddr(), "client_id", c.clientID)
	})
}

type request struct {
	c       *Conn
	id      *uint64
	replied bool
}

func (r *request) ok(result any) {
	if r.replied || r.id == nil {
		r.replied = true
		return
	}
	r.replied = true
	if result == nil {
		result = json.RawMessage("null")
	}
	r.c.peer.Send(resultMessage(*r.id, result))
}

func (r *request) fail(e *rpcErr) {
	if r.replied || r.id == nil {
		r.replied = true
		return
	}
	r.replied = true
	r.c.h.log.Debug("Answered a client request with an error", "code", e.code, "message", e.message, "client_id", r.c.clientID)
	r.c.peer.Send(errorMessage(*r.id, e.code, e.message, e.data))
}

var unsupportedMethods = map[string]bool{
	"createChat": true, "disposeChat": true, "moveChat": true, "fetchTurns": true, "fetchDeferredTurns": true,
	"completions": true, "sessionConfigCompletions": true, "authenticate": true,
	"createSearch": true, "createTcpConnection": true, "invokeChangesetOperation": true,
	"listAutomationTriggerDefinitions": true, "runAutomation": true, "fetchAutomationRuns": true,
	"validateAutomation": true,
}

var fileMethods = map[string]bool{
	"resourceWrite": true, "resourceCopy": true,
	"resourceDelete": true, "resourceMove": true, "resourceMkdir": true,
	"resourceRequest": true,
}

func (c *Conn) handle(in Inbound) {
	h := c.h
	if strings.HasPrefix(in.Method, "resource") || in.Method == "createResourceWatch" {
		var p struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(in.Params, &p)
		h.log.Debug("Client message", "method", in.Method, "uri", p.URI, "client_id", c.clientID)
	} else {
		h.log.Debug("Client message", "method", in.Method, "request", in.ID != nil, "channel", in.Channel, "client_id", c.clientID)
	}
	r := &request{c: c, id: in.ID}
	if in.Method == "ping" {
		r.ok(nil)
		return
	}
	if !c.ready {
		switch in.Method {
		case "initialize":
			c.initialize(r, in)
		case "reconnect":
			c.reconnect(r, in)
		default:
			if in.ID == nil {
				h.log.Debug("Dropped a notification before initialize", "method", in.Method)
				return
			}
			r.fail(&rpcErr{code: ahptypes.ErrorCodeInvalidRequest, message: "initialize first"})
		}
		return
	}
	if in.ID == nil {
		c.notification(in)
		return
	}
	switch {
	case in.Method == "initialize":
		r.fail(&rpcErr{code: ahptypes.ErrorCodeInvalidRequest, message: "already initialized"})
	case in.Method == "reconnect":
		c.reconnect(r, in)
	case in.Method == "subscribe":
		c.subscribe(r, in)
	case in.Method == "listSessions":
		p, err := decodeParams[ahptypes.ListSessionsParams](in.Params)
		if err != nil {
			r.fail(err)
			return
		}
		r.ok(h.listSessions(p))
	case in.Method == "createSession":
		p, err := decodeParams[ahptypes.CreateSessionParams](in.Params)
		if err == nil {
			err = h.createSession(r, p)
		}
		if err != nil {
			r.fail(err)
		}
	case in.Method == "disposeSession":
		p, err := decodeParams[ahptypes.DisposeSessionParams](in.Params)
		if err == nil {
			err = h.disposeSession(p.Channel)
		}
		if err != nil {
			r.fail(err)
			return
		}
		r.ok(nil)
	case in.Method == "createTerminal":
		p, err := decodeParams[ahptypes.CreateTerminalParams](in.Params)
		if err == nil {
			err = h.createTerminal(r, p)
		}
		if err != nil {
			r.fail(err)
		}
	case in.Method == "disposeTerminal":
		p, err := decodeParams[ahptypes.DisposeTerminalParams](in.Params)
		if err == nil {
			err = h.disposeTerminal(p.Channel)
		}
		if err != nil {
			r.fail(err)
			return
		}
		r.ok(nil)
	case in.Method == "resolveSessionConfig":
		p, err := decodeParams[ahptypes.ResolveSessionConfigParams](in.Params)
		if err != nil {
			r.fail(err)
			return
		}
		values := p.Config
		if values == nil {
			values = map[string]json.RawMessage{}
		}
		r.ok(ahptypes.ResolveSessionConfigResult{
			Schema: ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{}},
			Values: values,
		})
	case in.Method == "resourceList":
		p, err := decodeParams[ahptypes.ResourceListParams](in.Params)
		if err == nil {
			err = h.resourceList(r, p)
		}
		if err != nil {
			r.fail(err)
		}
	case in.Method == "resourceRead":
		p, err := decodeParams[ahptypes.ResourceReadParams](in.Params)
		if err == nil {
			err = h.resourceRead(r, p)
		}
		if err != nil {
			r.fail(err)
		}
	case in.Method == "resourceResolve":
		p, err := decodeParams[ahptypes.ResourceResolveParams](in.Params)
		if err == nil {
			err = h.resourceResolve(r, p)
		}
		if err != nil {
			r.fail(err)
		}
	case in.Method == "createResourceWatch":
		p, err := decodeParams[ahptypes.CreateResourceWatchParams](in.Params)
		if err == nil {
			err = h.createResourceWatch(c, r, p)
		}
		if err != nil {
			r.fail(err)
		}
	case in.Method == "dispatchAction" || in.Method == "unsubscribe":
		r.fail(&rpcErr{code: ahptypes.ErrorCodeInvalidRequest, message: in.Method + " is a notification"})
	case fileMethods[in.Method]:
		r.fail(&rpcErr{code: ahptypes.ErrorCodePermissionDenied, message: "file access is not available through sbx-ahp"})
	case unsupportedMethods[in.Method]:
		r.fail(&rpcErr{code: ahptypes.ErrorCodeMethodNotFound, message: in.Method + " is not supported by sbx-ahp"})
	default:
		r.fail(&rpcErr{code: ahptypes.ErrorCodeMethodNotFound, message: "unknown method " + in.Method})
	}
}

func (c *Conn) notification(in Inbound) {
	switch {
	case in.Method == "dispatchAction":
		c.dispatchAction(in.Params)
	case in.Method == "unsubscribe":
		if ch := c.h.channels[in.Channel]; ch != nil {
			delete(ch.subs, c)
		}
		delete(c.subs, in.Channel)
		c.h.releaseWatch(c, in.Channel)
	default:
		c.h.log.Debug("Ignored a client notification", "method", in.Method)
	}
}

func (c *Conn) subscribeTo(ch *channel) {
	ch.subs[c] = struct{}{}
	c.subs[ch.uri] = true
}

func (c *Conn) initialize(r *request, in Inbound) {
	h := c.h
	p, perr := decodeParams[ahptypes.InitializeParams](in.Params)
	if perr != nil {
		r.fail(perr)
		return
	}
	version, err := ahptypes.NegotiateProtocolVersion(p.ProtocolVersions)
	if err != nil || version == "" {
		r.fail(&rpcErr{
			code:    ahptypes.ErrorCodeUnsupportedProtocolVersion,
			message: "no supported protocol version offered",
			data:    ahptypes.UnsupportedProtocolVersionErrorData{SupportedVersions: ahptypes.SupportedProtocolVersions()},
		})
		c.peer.Close(websocket.StatusProtocolError, "unsupported protocol version")
		return
	}
	c.becomeReady(p.ClientId, version, true)
	snapshots := []snapshot{}
	for _, uri := range p.InitialSubscriptions {
		if ch := h.channels[uri]; ch != nil {
			c.subscribeTo(ch)
			snapshots = append(snapshots, h.snapshotOf(ch))
		}
	}
	v := h.opts.Version
	var defaultDir *string
	if h.opts.Browser != nil {
		root := sandboxesRoot
		defaultDir = &root
	}
	r.ok(struct {
		ProtocolVersion  string                   `json:"protocolVersion"`
		ServerSeq        int64                    `json:"serverSeq"`
		ServerInfo       *ahptypes.Implementation `json:"serverInfo"`
		Snapshots        []snapshot               `json:"snapshots"`
		DefaultDirectory *string                  `json:"defaultDirectory,omitempty"`
	}{version, h.serverSeq, &ahptypes.Implementation{Name: "sbx-ahp", Version: &v}, snapshots, defaultDir})
}

// becomeReady finishes the handshake. initialize restarts the client's
// clientSeq; reconnect keeps it.
func (c *Conn) becomeReady(clientID, version string, reset bool) {
	h := c.h
	h.pruneMarks()
	m := h.marks[clientID]
	if m == nil {
		m = &clientMark{version: ahptypes.ProtocolVersion}
		h.marks[clientID] = m
	}
	if reset {
		m.seq = 0
		m.version = version
	}
	if !c.ready {
		m.conns++
	}
	c.ready = true
	c.clientID = clientID
	c.version = m.version
	c.peer.Initialized()
	h.log.Info("Client connected", "remote", c.peer.RemoteAddr(), "client_id", clientID, "protocol_version", c.version)
}

func (c *Conn) reconnect(r *request, in Inbound) {
	h := c.h
	p, perr := decodeParams[ahptypes.ReconnectParams](in.Params)
	if perr != nil {
		r.fail(perr)
		return
	}
	version := ahptypes.ProtocolVersion
	if m := h.marks[p.ClientId]; m != nil {
		version = m.version
	}
	c.becomeReady(p.ClientId, version, false)
	wanted := map[string]bool{}
	var missing []string
	for _, uri := range p.Subscriptions {
		ch := h.channels[uri]
		if ch == nil {
			missing = append(missing, uri)
			continue
		}
		wanted[uri] = true
		c.subscribeTo(ch)
	}
	if h.replay.covers(p.LastSeenServerSeq, h.serverSeq) {
		actions := []json.RawMessage{}
		for _, data := range h.replay.after(p.LastSeenServerSeq, wanted) {
			actions = append(actions, data)
		}
		if missing == nil {
			missing = []string{}
		}
		r.ok(struct {
			Type    string            `json:"type"`
			Actions []json.RawMessage `json:"actions"`
			Missing []string          `json:"missing"`
		}{"replay", actions, missing})
		return
	}
	snapshots := []snapshot{}
	for _, uri := range p.Subscriptions {
		if wanted[uri] {
			snapshots = append(snapshots, h.snapshotOf(h.channels[uri]))
		}
	}
	r.ok(struct {
		Type      string     `json:"type"`
		Snapshots []snapshot `json:"snapshots"`
	}{"snapshot", snapshots})
}

func (c *Conn) subscribe(r *request, in Inbound) {
	h := c.h
	ch := h.channels[in.Channel]
	if ch == nil {
		if strings.HasPrefix(in.Channel, sessionScheme) {
			r.fail(&rpcErr{code: ahptypes.ErrorCodeSessionNotFound, message: "no session " + in.Channel})
			return
		}
		r.fail(&rpcErr{code: ahptypes.ErrorCodeNotFound, message: "no channel " + in.Channel})
		return
	}
	c.subscribeTo(ch)
	r.ok(struct {
		Snapshot snapshot `json:"snapshot"`
	}{h.snapshotOf(ch)})
}

type dispatchParams struct {
	Channel   string          `json:"channel"`
	ClientSeq int64           `json:"clientSeq"`
	Action    json.RawMessage `json:"action"`
}

func (c *Conn) dispatchAction(raw json.RawMessage) {
	h := c.h
	var p dispatchParams
	if err := json.Unmarshal(raw, &p); err != nil || len(p.Action) == 0 {
		h.log.Debug("Dropped a malformed dispatchAction")
		return
	}
	ch := h.channels[p.Channel]
	if ch == nil {
		return
	}
	m := h.marks[c.clientID]
	if p.ClientSeq <= m.seq {
		return
	}
	m.seq = p.ClientSeq
	origin := &ahptypes.ActionOrigin{ClientId: c.clientID, ClientSeq: p.ClientSeq}
	if id, ok := h.sandboxOf(ch); ok {
		h.touch(id)
	}

	t, action, policy, reason := classify(ch.kind, p.Action)
	if reason == "" && policy == policyEffect {
		reason = h.precondition(ch, action)
	}
	if reason != "" {
		h.log.Info("Refused a client action", "channel", ch.uri, "action_type", string(t), "reason", reason, "client_id", c.clientID)
		h.emit(ch, p.Action, origin, &reason)
		return
	}
	h.apply(ch, action, p.Action, origin)
	if policy == policyEffect {
		h.effect(ch, action)
	}
}
