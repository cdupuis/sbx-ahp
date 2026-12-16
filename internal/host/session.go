package host

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
)

// SessionPhase is where a session is in its life.
type SessionPhase int

const (
	PhaseCreating SessionPhase = iota
	PhaseReady
	PhaseFailed
	PhaseAgentLost
	PhaseDisposed
)

// SessionStart is what a Launcher needs to start a session's agent.
type SessionStart struct {
	URI     string
	Sandbox catalog.SandboxID
	Launch  catalog.Launch
	Cwd     string
}

// Waker starts stopped sandboxes. Wake may block; the host calls it off its
// goroutine.
type Waker interface {
	Wake(ctx context.Context, sandbox catalog.SandboxID) (catalog.Launch, error)
}

// Launcher starts the ACP side of sessions. StartSession is called on the
// host goroutine and must not block; the session reports back through the
// host's Session methods.
type Launcher interface {
	StartSession(start SessionStart) SessionPort
}

// SessionPort carries the host's requests to one session's agent. Every
// method is called on the host goroutine and must not block.
type SessionPort interface {
	// CanAccept reports whether the session's queue has room for a request.
	CanAccept() bool
	Prompt(turnID, text string)
	// AnswerPermission answers a permission request with an ACP option id,
	// or "" for cancelled.
	AnswerPermission(toolCallID, optionID string)
	// AnswerInput answers an elicitation.
	AnswerInput(requestID string, answer InputAnswer)
	// Cancel sends ACP session/cancel.
	Cancel()
	// Kill sends kill to the agent process.
	Kill()
	// Dispose sends term to the agent process, then kill after a grace period.
	Dispose()
}

type session struct {
	uri         string
	chatURI     string
	sandbox     catalog.SandboxID
	sandboxName string
	createdAt   string
	phase       SessionPhase
	disposed    bool
	waking      bool // the sandbox is starting; the agent starts after it
	port        SessionPort
	session     *ahptypes.SessionState
	chat        *ahptypes.ChatState
	lastSummary summaryFields
	turn        turnState
	title       titleState
}

type summaryFields struct {
	title      string
	status     ahptypes.SessionStatus
	modifiedAt string
}

func (s *session) summaryFields() summaryFields {
	return summaryFields{title: s.session.Title, status: s.session.Status, modifiedAt: s.chat.ModifiedAt}
}

func (s *session) summary() ahptypes.SessionSummary {
	chatStatus := s.chat.Status
	return ahptypes.SessionSummary{
		Provider:           s.session.Provider,
		Title:              s.session.Title,
		Status:             s.session.Status,
		WorkingDirectories: s.session.WorkingDirectories,
		Resource:           s.uri,
		CreatedAt:          s.createdAt,
		ModifiedAt:         s.chat.ModifiedAt,
		Chats:              []ahptypes.SessionChatSummary{{Resource: s.chatURI, Title: s.chat.Title, Status: &chatStatus}},
		DefaultChat:        s.session.DefaultChat,
	}
}

// syncSummary sends root/sessionSummaryChanged with the summary fields that
// changed since the last one.
func (h *Host) syncSummary(s *session) {
	now := s.summaryFields()
	last := s.lastSummary
	if now == last {
		return
	}
	s.lastSummary = now
	var p ahptypes.PartialSessionSummary
	if now.title != last.title {
		p.Title = &now.title
	}
	if now.status != last.status {
		p.Status = &now.status
	}
	if now.modifiedAt != last.modifiedAt {
		p.ModifiedAt = &now.modifiedAt
	}
	h.notifyRoot("root/sessionSummaryChanged", ahptypes.SessionSummaryChangedParams{
		Channel: ahptypes.RootResourceURI, Session: s.uri, Changes: p,
	})
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const (
	sessionScheme = "ahp-session:/"
	chatScheme    = "ahp-chat:/"
	sandboxPrefix = "file:///sandboxes/"
)

// rpcErr is a JSON-RPC error a method answers with.
type rpcErr struct {
	code    int32
	message string
	data    any
}

func (e *rpcErr) Error() string { return e.message }

func invalidParams(format string, args ...any) *rpcErr {
	return &rpcErr{code: ahptypes.ErrorCodeInvalidParams, message: fmt.Sprintf(format, args...)}
}

// SetSandboxes replaces the exposed sandboxes. Sessions and terminals on a
// sandbox that is no longer listed end.
func (h *Host) SetSandboxes(list []catalog.Sandbox) {
	h.do(func() { h.setSandboxes(list) })
}

func (h *Host) setSandboxes(list []catalog.Sandbox) {
	next := map[catalog.SandboxID]*catalog.Sandbox{}
	for i := range list {
		sb := list[i]
		next[sb.ID] = &sb
	}
	running := func(id catalog.SandboxID) bool {
		sb, ok := next[id]
		if !ok {
			return false
		}
		_, asleep := sb.Agent.(catalog.Asleep)
		return !asleep
	}
	for _, uri := range sortedKeys(h.sessions) {
		s := h.sessions[uri]
		if !running(s.sandbox) && !s.waking {
			h.endSession(s, "sandboxGone", "the sandbox "+s.sandboxName+" stopped or is no longer exposed")
		}
	}
	for _, uri := range sortedKeys(h.terminals) {
		t := h.terminals[uri]
		if !running(t.sandbox) {
			h.endTerminal(t)
		}
	}
	h.sandboxes = next
	h.exposed = h.exposed[:0]
	for _, sb := range next {
		switch sb.Agent.(type) {
		case catalog.Ready, catalog.Asleep:
			h.exposed = append(h.exposed, sb)
		}
	}
	slices.SortFunc(h.exposed, func(a, b *catalog.Sandbox) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	agents := make([]ahptypes.AgentInfo, 0, len(h.exposed))
	for _, sb := range h.exposed {
		agents = append(agents, agentInfo(sb, h.providerID(sb.ID)))
	}
	if string(mustJSON(agents)) == string(mustJSON(h.root.Agents)) {
		return
	}
	h.dispatch(ahptypes.RootResourceURI, ahptypes.StateAction{Value: &ahptypes.RootAgentsChangedAction{
		Type: ahptypes.ActionTypeRootAgentsChanged, Agents: agents,
	}})
}

// providerID is a sandbox's AHP provider id: its backend-qualified id with
// only lowercase letters and digits kept. Clients such as VS Code build URI
// schemes from provider ids and split them at the last "-".
func (h *Host) providerID(id catalog.SandboxID) string {
	provider := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return -1
	}, string(id))
	// A stale client can only launch with this ID on a running-only gateway.
	if h.opts.RunningOnly {
		return "runningonly" + provider
	}
	return provider
}

func agentInfo(sb *catalog.Sandbox, provider string) ahptypes.AgentInfo {
	var short, kit string
	var asleep bool
	switch a := sb.Agent.(type) {
	case catalog.Ready:
		short, kit = a.Launch.ShortName(), a.Launch.Kit
	case catalog.Asleep:
		short, kit, asleep = a.Agent, a.Kit, true
	}
	name := short + " · " + sb.Name
	switch {
	case sb.ID.Backend() == "cloud" && asleep:
		name += " (cloud, stopped)"
	case sb.ID.Backend() == "cloud":
		name += " (cloud)"
	case asleep:
		name += " (stopped)"
	}
	return ahptypes.AgentInfo{
		Provider:    provider,
		DisplayName: name,
		Description: "Sandbox " + sb.Name + ", kit " + kit,
		// Clients such as VS Code send no prompt without a model to select.
		// The one model stands for the agent's own configured model; sbx-ahp
		// ignores the selection.
		Models: []ahptypes.SessionModelInfo{{Id: "default", Provider: provider, Name: "Agent default"}},
	}
}

// readySandbox returns the exposed sandbox named by x: an id, else a
// name unique among exposed sandboxes, optionally prefixed with its backend.
func (h *Host) readySandbox(x string) (*catalog.Sandbox, bool) {
	for _, sb := range h.exposed {
		if string(sb.ID) == x {
			return sb, true
		}
	}
	backend, name, qualified := strings.Cut(x, ":")
	if !qualified || (backend != "local" && backend != "cloud") {
		backend, name = "", x
	}
	var found *catalog.Sandbox
	for _, sb := range h.exposed {
		if sb.Name == name && (backend == "" || sb.ID.Backend() == backend) {
			if found != nil {
				return nil, false
			}
			found = sb
		}
	}
	return found, found != nil
}

// parseSandboxURI resolves file:///sandboxes/<x><path>.
func (h *Host) parseSandboxURI(raw string) (*catalog.Sandbox, string, error) {
	if !strings.HasPrefix(raw, sandboxPrefix) {
		return nil, "", invalidParams("%q is not a sandbox URI (file:///sandboxes/<sandbox>/<path>)", raw)
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", invalidParams("%q is not a sandbox URI", raw)
	}
	rest := strings.TrimPrefix(u.EscapedPath(), "/sandboxes/")
	segment, escapedPath, hasPath := strings.Cut(rest, "/")
	x, err := url.PathUnescape(segment)
	if err != nil || x == "" {
		return nil, "", invalidParams("name a sandbox: set cwd to file:///sandboxes/<sandbox>/")
	}
	path := ""
	if hasPath {
		if path, err = url.PathUnescape("/" + escapedPath); err != nil {
			return nil, "", invalidParams("%q has an invalid path", raw)
		}
		if path == "/" {
			path = ""
		}
	}
	sb, ok := h.readySandbox(x)
	if !ok {
		return nil, "", invalidParams("sandbox %q is not exposed by sbx-ahp, or its name is ambiguous", x)
	}
	return sb, path, nil
}

func sandboxURI(id catalog.SandboxID, path string) string {
	return sandboxPrefix + url.PathEscape(string(id)) + (&url.URL{Path: path}).EscapedPath()
}

func (h *Host) sessionsOn(id catalog.SandboxID) int {
	n := 0
	for _, s := range h.sessions {
		if s.sandbox == id && !s.disposed {
			n++
		}
	}
	return n
}

func (h *Host) createSession(r *request, p ahptypes.CreateSessionParams) *rpcErr {
	uuid, ok := strings.CutPrefix(p.Channel, sessionScheme)
	if !ok || !uuidPattern.MatchString(uuid) {
		return invalidParams("channel must be ahp-session:/<uuid>")
	}
	if _, exists := h.channels[p.Channel]; exists {
		return &rpcErr{code: ahptypes.ErrorCodeSessionAlreadyExists, message: "session " + p.Channel + " already exists"}
	}
	var sb *catalog.Sandbox
	if p.Provider == nil {
		if len(h.exposed) != 1 {
			return &rpcErr{code: ahptypes.ErrorCodeProviderNotFound, message: "name a provider: sbx-ahp exposes " + fmt.Sprint(len(h.exposed)) + " agents"}
		}
		sb = h.exposed[0]
	} else {
		for _, e := range h.exposed {
			if h.providerID(e.ID) == *p.Provider || string(e.ID) == *p.Provider {
				if sb != nil {
					return invalidParams("provider %s matches more than one sandbox", *p.Provider)
				}
				sb = e
			}
		}
		if sb == nil {
			return &rpcErr{code: ahptypes.ErrorCodeProviderNotFound, message: "provider " + *p.Provider + " is not an exposed sandbox"}
		}
	}
	if n := h.sessionsOn(sb.ID); n >= h.opts.MaxSessionsPerSandbox {
		return &rpcErr{code: ahptypes.ErrorCodePermissionDenied,
			message: fmt.Sprintf("sandbox %s has reached its limit of %d sessions", sb.Name, h.opts.MaxSessionsPerSandbox)}
	}
	ready, isReady := sb.Agent.(catalog.Ready)
	launch := ready.Launch
	cwd := launch.DefaultCwd
	wd := sandboxURI(sb.ID, launch.DefaultCwd)
	if !isReady {
		if h.opts.RunningOnly || h.opts.Waker == nil {
			return &rpcErr{code: ahptypes.ErrorCodeProviderNotFound, message: "sandbox " + sb.Name + " is stopped"}
		}
		cwd, wd = "", sandboxURI(sb.ID, "/")
	}
	if len(p.WorkingDirectories) > 0 && strings.HasPrefix(p.WorkingDirectories[0], sandboxPrefix) {
		named, path, err := h.parseSandboxURI(p.WorkingDirectories[0])
		if err != nil {
			return err.(*rpcErr)
		}
		if named.ID != sb.ID {
			return invalidParams("the working directory names sandbox %s, not the provider's sandbox %s", named.Name, sb.Name)
		}
		wd = p.WorkingDirectories[0]
		if path != "" {
			cwd = path
		}
	}

	now := h.timestamp()
	chatURI := chatScheme + uuid
	title := "New session"
	s := &session{
		uri: p.Channel, chatURI: chatURI, sandbox: sb.ID, sandboxName: sb.Name, createdAt: now, phase: PhaseCreating,
	}
	s.session = &ahptypes.SessionState{
		Provider:           h.providerID(sb.ID),
		Title:              title,
		Status:             ahptypes.SessionStatusIdle,
		Lifecycle:          ahptypes.SessionLifecycleCreating,
		WorkingDirectories: []string{wd},
		ActiveClients:      []ahptypes.SessionActiveClient{},
		Chats:              []ahptypes.ChatSummary{{Resource: chatURI, Title: title, Status: ahptypes.SessionStatusIdle, ModifiedAt: now}},
		DefaultChat:        &chatURI,
	}
	provider := h.providerID(sb.ID)
	s.chat = &ahptypes.ChatState{
		Resource: chatURI, Title: title, Status: ahptypes.SessionStatusIdle, ModifiedAt: now,
		Provider: &provider, Turns: []ahptypes.Turn{},
	}
	s.lastSummary = s.summaryFields()
	h.sessions[s.uri] = s
	h.touch(sb.ID)
	h.channels[s.uri] = &channel{uri: s.uri, kind: kindSession, session: s.session, owner: s, subs: map[*Conn]struct{}{}}
	h.channels[chatURI] = &channel{uri: chatURI, kind: kindChat, chat: s.chat, owner: s, subs: map[*Conn]struct{}{}}
	h.log.Info("Session created", "session", s.uri, "sandbox", s.sandboxName, "sandbox_id", string(s.sandbox))

	r.ok(nil)
	h.notifyRoot("root/sessionAdded", ahptypes.SessionAddedParams{Channel: ahptypes.RootResourceURI, Summary: s.summary()})
	h.setActiveSessions()
	switch {
	case h.opts.Launcher == nil:
	case isReady:
		s.port = h.opts.Launcher.StartSession(SessionStart{URI: s.uri, Sandbox: sb.ID, Launch: launch, Cwd: cwd})
	default:
		h.wakeForSession(s, sb.ID, cwd)
	}
	return nil
}

// awaken returns a function that starts sb if it is asleep. Call it on the
// host goroutine and run the result off it.
func (h *Host) awaken(sb *catalog.Sandbox) func(context.Context) error {
	if _, asleep := sb.Agent.(catalog.Asleep); !asleep || h.opts.Waker == nil {
		return func(context.Context) error { return nil }
	}
	id := sb.ID
	return func(ctx context.Context) error {
		_, err := h.opts.Waker.Wake(ctx, id)
		return err
	}
}

// wakeForSession starts a stopped sandbox, then the session's agent.
func (h *Host) wakeForSession(s *session, id catalog.SandboxID, cwd string) {
	s.waking = true
	go func() {
		launch, err := h.opts.Waker.Wake(context.Background(), id)
		h.do(func() {
			s.waking = false
			if s.disposed || s.phase != PhaseCreating {
				return
			}
			if err != nil {
				h.failSession(s, "sandboxStartFailed", err.Error())
				return
			}
			if cwd == "" {
				cwd = launch.DefaultCwd
			}
			s.port = h.opts.Launcher.StartSession(SessionStart{URI: s.uri, Sandbox: id, Launch: launch, Cwd: cwd})
		})
	}()
}

func (h *Host) disposeSession(uri string) *rpcErr {
	s := h.sessions[uri]
	if s == nil || s.disposed {
		return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: "no session " + uri}
	}
	if s.turn.active != "" {
		h.stopTurn(s)
	}
	h.removeSession(s, true)
	return nil
}

// endSession ends a session whose sandbox went away.
func (h *Host) endSession(s *session, errorType, message string) {
	if s.turn.active != "" {
		h.endTurnWithError(s, errorType, message)
	}
	h.removeSession(s, false)
}

func (h *Host) removeSession(s *session, graceful bool) {
	h.cancelPending(s)
	if s.port != nil {
		if graceful {
			s.port.Dispose()
		} else {
			s.port.Kill()
		}
	}
	s.disposed = true
	s.phase = PhaseDisposed
	h.removeChannel(s.uri)
	h.removeChannel(s.chatURI)
	delete(h.sessions, s.uri)
	h.log.Info("Session removed", "session", s.uri, "sandbox", s.sandboxName)
	h.notifyRoot("root/sessionRemoved", ahptypes.SessionRemovedParams{Channel: ahptypes.RootResourceURI, Session: s.uri})
	h.setActiveSessions()
}

func (h *Host) listSessions(p ahptypes.ListSessionsParams) ahptypes.ListSessionsResult {
	all := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b *session) int {
		return cmp.Or(cmp.Compare(b.chat.ModifiedAt, a.chat.ModifiedAt), cmp.Compare(a.uri, b.uri))
	})
	offset := 0
	if p.Cursor != nil {
		offset = min(decodeCursor(*p.Cursor), len(all))
	}
	end := len(all)
	if p.Limit != nil && *p.Limit > 0 && offset+int(*p.Limit) < end {
		end = offset + int(*p.Limit)
	}
	res := ahptypes.ListSessionsResult{Items: []ahptypes.SessionSummary{}}
	for _, s := range all[offset:end] {
		res.Items = append(res.Items, s.summary())
	}
	if end < len(all) {
		next := encodeCursor(end)
		res.NextCursor = &next
	}
	return res
}

func decodeParams[T any](raw json.RawMessage) (T, *rpcErr) {
	var v T
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, invalidParams("invalid params: %v", err)
	}
	return v, nil
}
