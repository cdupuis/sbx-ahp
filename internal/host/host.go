// Package host is the AHP host core. One goroutine owns every channel state,
// the global serverSeq and the replay buffer; everything else reaches them by
// sending closures to that goroutine.
package host

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"github.com/coder/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
)

const (
	clientMarkTTL = 10 * time.Minute
	timeLayout    = "2006-01-02T15:04:05.000Z"
)

// Peer is the host's view of one client connection.
type Peer interface {
	// Send queues one encoded JSON-RPC message. It never blocks; a peer
	// whose queue overflows closes itself.
	Send(msg []byte)
	// Close sends the queued messages, then closes with code and reason.
	Close(code websocket.StatusCode, reason string)
	// Initialized reports that the handshake finished.
	Initialized()
	// RemoteAddr is logged with connection events.
	RemoteAddr() string
}

// Options configure a Host.
type Options struct {
	Logger                 *slog.Logger
	Now                    func() time.Time
	Version                string // serverInfo.version
	RunningOnly            bool
	MaxSessionsPerSandbox  int
	MaxTerminalsPerSandbox int
	Launcher               Launcher
	Terminals              TerminalStarter
	Browser                Browser
	Waker                  Waker
	ReplayMaxEnvelopes     int // 0 keeps the default of 10,000
}

// Host is the AHP host core.
type Host struct {
	log  *slog.Logger
	now  func() time.Time
	opts Options
	cmds chan func()
	done chan struct{}

	// Owned by the Run goroutine.
	serverSeq int64
	replay    *replayBuffer
	root      *ahptypes.RootState
	channels  map[string]*channel
	conns     map[*Conn]struct{}
	marks     map[string]*clientMark
	sessions  map[string]*session  // by session URI
	terminals map[string]*terminal // by terminal URI
	sandboxes map[catalog.SandboxID]*catalog.Sandbox
	exposed   []*catalog.Sandbox // Ready and exposed, in agent order

	pendingTerminals   map[string]bool // terminal URIs whose shell is starting
	pendingTerminalsOn map[catalog.SandboxID]int
	lastActivity       map[catalog.SandboxID]time.Time
	watchSeq           int
}

type channel struct {
	uri      string
	kind     channelKind
	session  *ahptypes.SessionState
	chat     *ahptypes.ChatState
	terminal *ahptypes.TerminalState
	watch    *ahptypes.ResourceWatchState
	watcher  *Conn    // the connection that created a watch channel
	owner    *session // session and chat channels
	subs     map[*Conn]struct{}
}

type clientMark struct {
	seq      int64
	version  string
	conns    int
	closedAt time.Time
}

// New returns a host. Call Run to start it.
func New(opts Options) *Host {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxSessionsPerSandbox == 0 {
		opts.MaxSessionsPerSandbox = 8
	}
	if opts.MaxTerminalsPerSandbox == 0 {
		opts.MaxTerminalsPerSandbox = 4
	}
	zero := int64(0)
	h := &Host{
		log:       opts.Logger,
		now:       opts.Now,
		opts:      opts,
		cmds:      make(chan func(), 1024),
		done:      make(chan struct{}),
		serverSeq: opts.Now().UnixMicro(),
		replay:    newReplayBuffer(),
		root:      &ahptypes.RootState{Agents: []ahptypes.AgentInfo{}, ActiveSessions: &zero, Terminals: []ahptypes.TerminalInfo{}},
		channels:  map[string]*channel{},
		conns:     map[*Conn]struct{}{},
		marks:     map[string]*clientMark{},
		sessions:  map[string]*session{},
		terminals: map[string]*terminal{},
		sandboxes: map[catalog.SandboxID]*catalog.Sandbox{},

		pendingTerminals:   map[string]bool{},
		pendingTerminalsOn: map[catalog.SandboxID]int{},
		lastActivity:       map[catalog.SandboxID]time.Time{},
	}
	if opts.ReplayMaxEnvelopes > 0 {
		h.replay.maxEntries = opts.ReplayMaxEnvelopes
	}
	h.channels[ahptypes.RootResourceURI] = &channel{uri: ahptypes.RootResourceURI, kind: kindRoot, subs: map[*Conn]struct{}{}}
	return h
}

// Run executes host commands until ctx ends.
func (h *Host) Run(ctx context.Context) {
	defer close(h.done)
	prune := time.NewTicker(time.Minute)
	defer prune.Stop()
	for {
		select {
		case f := <-h.cmds:
			f()
		case <-prune.C:
			h.pruneMarks()
		case <-ctx.Done():
			return
		}
	}
}

// do runs f on the host goroutine. It returns false if the host has stopped.
func (h *Host) do(f func()) bool {
	select {
	case h.cmds <- f:
		return true
	case <-h.done:
		return false
	}
}

// call runs f on the host goroutine and waits for it.
func (h *Host) call(f func()) bool {
	finished := make(chan struct{})
	if !h.do(func() { f(); close(finished) }) {
		return false
	}
	select {
	case <-finished:
		return true
	case <-h.done:
		return false
	}
}

func (h *Host) timestamp() string { return h.now().UTC().Format(timeLayout) }

func (h *Host) pruneMarks() {
	now := h.now()
	for id, m := range h.marks {
		if m.conns == 0 && now.Sub(m.closedAt) > clientMarkTTL {
			delete(h.marks, id)
		}
	}
}

// emit assigns the next serverSeq to an envelope, buffers it for replay and
// sends it to every subscriber of the channel.
func (h *Host) emit(ch *channel, raw json.RawMessage, origin *ahptypes.ActionOrigin, reason *string) {
	h.serverSeq++
	data := mustJSON(envelope{Channel: ch.uri, Action: raw, ServerSeq: h.serverSeq, Origin: origin, RejectionReason: reason})
	h.replay.add(replayEntry{seq: h.serverSeq, channel: ch.uri, data: data})
	msg := make([]byte, 0, len(data)+48)
	msg = append(msg, `{"jsonrpc":"2.0","method":"action","params":`...)
	msg = append(msg, data...)
	msg = append(msg, '}')
	for c := range ch.subs {
		c.peer.Send(msg)
	}
}

func (h *Host) reduce(ch *channel, a ahptypes.StateAction) ahp.ReduceOutcome {
	switch ch.kind {
	case kindRoot:
		return ahp.ApplyActionToRoot(h.root, a)
	case kindSession:
		return ahp.ApplyActionToSession(ch.session, a)
	case kindChat:
		return ahp.ApplyActionToChat(ch.chat, a)
	case kindTerminal:
		return ahp.ApplyActionToTerminal(ch.terminal, a)
	case kindWatch:
		return ahp.ApplyActionToResourceWatch(ch.watch, a)
	}
	return ahp.ReduceOutcomeOutOfScope
}

// apply reduces an action into a channel and echoes it. Afterwards it keeps
// the session's chat summary and the root session summary in step.
func (h *Host) apply(ch *channel, a ahptypes.StateAction, raw json.RawMessage, origin *ahptypes.ActionOrigin) {
	var before chatFields
	if ch.kind == kindChat {
		before = chatFieldsOf(ch.chat)
	}
	if h.reduce(ch, a) == ahp.ReduceOutcomeOutOfScope {
		h.log.Error("Reducer refused an action for its channel", "channel", ch.uri, "action_type", actionType(a))
	}
	h.emit(ch, raw, origin, nil)
	s := ch.owner
	if s == nil || s.disposed {
		return
	}
	if ch.kind == kindChat {
		s.turn.chatBytes += len(raw)
		after := chatFieldsOf(ch.chat)
		if changes, ok := before.diff(after); ok {
			h.dispatch(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionChatUpdatedAction{
				Type: ahptypes.ActionTypeSessionChatUpdated, Chat: s.chatURI, Changes: changes,
			}})
		}
	}
	h.syncSummary(s)
}

// dispatch reduces and emits a server action. It does nothing if the channel
// no longer exists.
func (h *Host) dispatch(uri string, a ahptypes.StateAction) bool {
	ch := h.channels[uri]
	if ch == nil {
		return false
	}
	h.apply(ch, a, mustJSON(a), nil)
	return true
}

func actionType(a ahptypes.StateAction) string {
	var probe struct {
		Type string `json:"type"`
	}
	b, err := json.Marshal(a)
	if err == nil {
		_ = json.Unmarshal(b, &probe)
	}
	return probe.Type
}

type chatFields struct {
	title      string
	status     ahptypes.SessionStatus
	modifiedAt string
}

func chatFieldsOf(c *ahptypes.ChatState) chatFields {
	return chatFields{title: c.Title, status: c.Status, modifiedAt: c.ModifiedAt}
}

func (b chatFields) diff(a chatFields) (ahptypes.PartialChatSummary, bool) {
	var p ahptypes.PartialChatSummary
	changed := false
	if a.title != b.title {
		p.Title, changed = &a.title, true
	}
	if a.status != b.status {
		p.Status, changed = &a.status, true
	}
	if a.modifiedAt != b.modifiedAt {
		p.ModifiedAt, changed = &a.modifiedAt, true
	}
	return p, changed
}

func (h *Host) notifyRoot(method string, params any) {
	root := h.channels[ahptypes.RootResourceURI]
	if len(root.subs) == 0 {
		return
	}
	msg := notificationMessage(method, params)
	for c := range root.subs {
		c.peer.Send(msg)
	}
}

// removeChannel drops a channel and every subscription to it.
func (h *Host) removeChannel(uri string) {
	ch := h.channels[uri]
	if ch == nil {
		return
	}
	for c := range ch.subs {
		delete(c.subs, uri)
	}
	delete(h.channels, uri)
}

func (h *Host) setActiveSessions() {
	n := int64(0)
	for _, s := range h.sessions {
		if !s.disposed {
			n++
		}
	}
	if h.root.ActiveSessions != nil && *h.root.ActiveSessions == n {
		return
	}
	h.dispatch(ahptypes.RootResourceURI, ahptypes.StateAction{Value: &ahptypes.RootActiveSessionsChangedAction{
		Type: ahptypes.ActionTypeRootActiveSessionsChanged, ActiveSessions: n,
	}})
}

// snapshotState encodes a channel's state. The root state always carries
// terminals and activeSessions, even when empty.
func (h *Host) snapshotState(ch *channel) json.RawMessage {
	switch ch.kind {
	case kindRoot:
		b := mustJSON(h.root)
		if len(h.root.Terminals) == 0 {
			var m map[string]json.RawMessage
			_ = json.Unmarshal(b, &m)
			m["terminals"] = json.RawMessage("[]")
			b = mustJSON(m)
		}
		return b
	case kindSession:
		return mustJSON(ch.session)
	case kindChat:
		return mustJSON(ch.chat)
	case kindTerminal:
		return mustJSON(ch.terminal)
	case kindWatch:
		return mustJSON(ch.watch)
	}
	return json.RawMessage("{}")
}

type snapshot struct {
	Resource string          `json:"resource"`
	State    json.RawMessage `json:"state"`
	FromSeq  int64           `json:"fromSeq"`
}

func (h *Host) snapshotOf(ch *channel) snapshot {
	return snapshot{Resource: ch.uri, State: h.snapshotState(ch), FromSeq: h.serverSeq}
}

// CloseAll closes every connection.
func (h *Host) CloseAll(code websocket.StatusCode, reason string) {
	h.call(func() {
		for c := range h.conns {
			c.peer.Close(code, reason)
		}
	})
}

func sortedKeys[M ~map[K]V, K ~string, V any](m M) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Use is a sandbox with open sessions or running terminals.
type Use struct {
	Sandbox      catalog.SandboxID
	LastActivity time.Time // the last client action on its sessions or terminals
}

// InUse lists the sandboxes of a backend that have a session that is not
// disposed or a running terminal.
func (h *Host) InUse(backend string) []Use {
	var out []Use
	h.call(func() {
		used := map[catalog.SandboxID]bool{}
		for _, s := range h.sessions {
			if !s.disposed {
				used[s.sandbox] = true
			}
		}
		for _, t := range h.terminals {
			if t.running {
				used[t.sandbox] = true
			}
		}
		for _, id := range sortedKeys(used) {
			if id.Backend() == backend {
				out = append(out, Use{Sandbox: id, LastActivity: h.lastActivity[id]})
			}
		}
	})
	return out
}

func (h *Host) touch(id catalog.SandboxID) { h.lastActivity[id] = h.now() }

func (h *Host) sandboxOf(ch *channel) (catalog.SandboxID, bool) {
	if ch.owner != nil {
		return ch.owner.sandbox, true
	}
	if t := h.terminals[ch.uri]; t != nil {
		return t.sandbox, true
	}
	return "", false
}
