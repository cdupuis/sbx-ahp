package host

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const (
	maxPending         = 8
	maxOptions         = 8
	maxQuestions       = 16
	maxQuestionOptions = 64
	maxInputRequest    = 64 << 10
	maxToolText        = 16 << 10
	maxTitle           = 200
	titleInterval      = time.Second
)

// AgentEvent is something an agent reported, translated out of ACP.
type AgentEvent interface{ agentEvent() }

// TextChunk is message text, or reasoning when Thought is set.
type TextChunk struct {
	Text    string
	Thought bool
}

// ToolCallEvent is an ACP tool_call (Start) or tool_call_update. Nil fields
// did not change.
type ToolCallEvent struct {
	ID       string
	Start    bool
	Title    *string
	Kind     string
	Status   string // pending, in_progress, completed or failed
	RawInput *string
	Content  *string // the rendered result text
}

// PlanEvent is the agent's whole current plan.
type PlanEvent struct{ Entries []PlanEntry }

// PlanEntry is one plan item.
type PlanEntry struct {
	Content string
	Done    bool
}

// TitleEvent is a session title from the agent.
type TitleEvent struct{ Title string }

func (TextChunk) agentEvent()     {}
func (ToolCallEvent) agentEvent() {}
func (PlanEvent) agentEvent()     {}
func (TitleEvent) agentEvent()    {}

// PermissionRequest is an ACP session/request_permission.
type PermissionRequest struct {
	ToolCallID string
	Title      *string
	Kind       string
	RawInput   *string
	Options    []PermissionOption
}

// PermissionOption is one ACP permission option.
type PermissionOption struct{ ID, Name, Kind string }

type openPart struct {
	id        string
	reasoning bool
}

type toolTrack struct {
	ready bool
	done  bool
	title string
}

type turnContent struct {
	partSeq int
	open    *openPart
	tools   map[string]*toolTrack
	plan    []PlanEntry
}

type titleState struct {
	last    time.Time
	pending *string
	timer   bool
}

func (h *Host) session(uri string) *session {
	s := h.sessions[uri]
	if s == nil || s.disposed {
		return nil
	}
	return s
}

// SessionReady reports that the agent finished initialize and session/new.
func (h *Host) SessionReady(uri string) {
	h.do(func() {
		s := h.session(uri)
		if s == nil || s.phase != PhaseCreating {
			return
		}
		s.phase = PhaseReady
		h.log.Info("Agent ready", "session", uri, "sandbox", s.sandboxName)
		h.dispatch(uri, ahptypes.StateAction{Value: &ahptypes.SessionReadyAction{Type: ahptypes.ActionTypeSessionReady}})
		if q := s.turn.queued; q != nil {
			s.turn.queued = nil
			if q.turnID == s.turn.active {
				s.port.Prompt(q.turnID, q.text)
			}
		}
	})
}

// SessionFailed reports that the agent could not start.
func (h *Host) SessionFailed(uri, errorType, message string) {
	h.do(func() {
		s := h.session(uri)
		if s == nil || s.phase != PhaseCreating {
			return
		}
		h.failSession(s, errorType, message)
	})
}

// failSession ends a session whose agent could not start.
func (h *Host) failSession(s *session, errorType, message string) {
	s.phase = PhaseFailed
	h.log.Warn("Agent failed to start", "session", s.uri, "sandbox", s.sandboxName, "cause", errorType)
	h.dispatch(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionCreationFailedAction{
		Type: ahptypes.ActionTypeSessionCreationFailed, Error: ahptypes.ErrorInfo{ErrorType: errorType, Message: message},
	}})
	s.turn.queued = nil
	if s.turn.active != "" {
		h.endTurnWithError(s, errorType, message)
	}
}

// AgentEvent applies one agent update to the session's active turn.
func (h *Host) AgentEvent(uri string, ev AgentEvent) {
	h.do(func() {
		s := h.session(uri)
		if s == nil {
			return
		}
		if t, ok := ev.(TitleEvent); ok {
			h.agentTitle(s, t.Title)
			return
		}
		if s.turn.active == "" {
			h.log.Debug("Dropped an agent update outside a turn", "session", uri)
			return
		}
		switch ev := ev.(type) {
		case TextChunk:
			h.agentText(s, ev)
		case ToolCallEvent:
			h.agentToolCall(s, ev)
		case PlanEvent:
			s.turn.content.plan = ev.Entries
		}
	})
}

// dispatchTurn dispatches an action of the active turn unless it would pass
// a content limit, in which case it stops the turn and returns false.
func (h *Host) dispatchTurn(s *session, a ahptypes.StateAction) bool {
	if s.turn.active == "" {
		return false
	}
	size := len(mustJSON(a))
	switch {
	case s.turn.turnBytes+size > turnContentLimit:
		h.contentLimit(s, "the agent's output for this turn passed sbx-ahp's 1 MiB limit, so sbx-ahp stopped the turn")
		return false
	case s.turn.chatBytes+size > chatContentLimit:
		s.turn.chatFull = true
		h.contentLimit(s, "this chat passed sbx-ahp's 3 MiB limit, so sbx-ahp stopped the turn; start a new session")
		return false
	}
	s.turn.turnBytes += size
	h.dispatch(s.chatURI, a)
	return true
}

func (h *Host) contentLimit(s *session, message string) {
	h.log.Info("Stopped a turn at a content limit", "session", s.uri, "sandbox", s.sandboxName)
	h.endTurnWithError(s, "contentLimitExceeded", message)
	h.beginStop(s)
}

func (h *Host) newPart(s *session, reasoning bool) (string, bool) {
	c := &s.turn.content
	c.partSeq++
	id := fmt.Sprintf("p%d", c.partSeq)
	var part ahptypes.ResponsePart
	if reasoning {
		part.Value = &ahptypes.ReasoningResponsePart{Kind: ahptypes.ResponsePartKindReasoning, Id: id}
	} else {
		part.Value = &ahptypes.MarkdownResponsePart{Kind: ahptypes.ResponsePartKindMarkdown, Id: id}
	}
	if !h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatResponsePartAction{
		Type: ahptypes.ActionTypeChatResponsePart, TurnId: s.turn.active, Part: part,
	}}) {
		return "", false
	}
	c.open = &openPart{id: id, reasoning: reasoning}
	return id, true
}

func (h *Host) agentText(s *session, ev TextChunk) {
	c := &s.turn.content
	id := ""
	if c.open != nil && c.open.reasoning == ev.Thought {
		id = c.open.id
	} else {
		var ok bool
		if id, ok = h.newPart(s, ev.Thought); !ok {
			return
		}
	}
	if ev.Thought {
		h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatReasoningAction{
			Type: ahptypes.ActionTypeChatReasoning, TurnId: s.turn.active, PartId: id, Content: ev.Text,
		}})
		return
	}
	h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatDeltaAction{
		Type: ahptypes.ActionTypeChatDelta, TurnId: s.turn.active, PartId: id, Content: ev.Text,
	}})
}

// cleanTitle removes C0 control characters and cuts to maxTitle characters.
func cleanTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > maxTitle {
		s = string([]rune(s)[:maxTitle])
	}
	return strings.TrimFunc(s, unicode.IsSpace)
}

func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n[cut by sbx-ahp]"
}

func (h *Host) toolInput(raw *string, cut bool) *ahptypes.ToolInput {
	if raw == nil {
		return nil
	}
	v := *raw
	if cut && len(v) > maxToolText {
		v = fmt.Sprintf("[tool input of %d bytes, not shown by sbx-ahp]", len(v))
	}
	return &ahptypes.ToolInput{Inline: &v}
}

func (h *Host) startTool(s *session, id, title, kind string) (*toolTrack, bool) {
	c := &s.turn.content
	c.open = nil
	if kind == "" {
		kind = "other"
	}
	if !h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatToolCallStartAction{
		Type: ahptypes.ActionTypeChatToolCallStart, TurnId: s.turn.active, ToolCallId: id, ToolName: kind, DisplayName: title,
	}}) {
		return nil, false
	}
	t := &toolTrack{title: title}
	c.tools[id] = t
	return t, true
}

func (h *Host) readyTool(s *session, id string, t *toolTrack, rawInput *string) bool {
	notNeeded := ahptypes.ToolCallConfirmationReasonNotNeeded
	if !h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
		Type: ahptypes.ActionTypeChatToolCallReady, TurnId: s.turn.active, ToolCallId: id,
		InvocationMessage: ahptypes.NewStringOrMarkdownPlain(t.title), ToolInput: h.toolInput(rawInput, true), Confirmed: &notNeeded,
	}}) {
		return false
	}
	t.ready = true
	return true
}

func (h *Host) completeTool(s *session, id string, t *toolTrack, success bool, content *string) {
	result := ahptypes.ToolCallResult{Success: success, PastTenseMessage: ahptypes.NewStringOrMarkdownPlain(t.title)}
	if content != nil && *content != "" {
		result.Content = []ahptypes.ToolResultContent{{Value: &ahptypes.ToolResultTextContent{
			Type: ahptypes.ToolResultContentTypeText, Text: cutText(*content, maxToolText),
		}}}
	}
	if h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{
		Type: ahptypes.ActionTypeChatToolCallComplete, TurnId: s.turn.active, ToolCallId: id, Result: result,
	}}) {
		t.done = true
	}
}

func (h *Host) agentToolCall(s *session, ev ToolCallEvent) {
	c := &s.turn.content
	title := ""
	if ev.Title != nil {
		title = cleanTitle(*ev.Title)
	}
	t := c.tools[ev.ID]
	if t == nil {
		display := title
		if display == "" {
			display = "Tool call"
		}
		var ok bool
		if t, ok = h.startTool(s, ev.ID, display, ev.Kind); !ok {
			return
		}
	} else if ev.Start {
		return
	}
	if title != "" {
		t.title = title
	}
	if t.done {
		return
	}
	switch ev.Status {
	case "in_progress":
		if !t.ready {
			h.readyTool(s, ev.ID, t, ev.RawInput)
		}
	case "completed", "failed":
		if !t.ready && !h.readyTool(s, ev.ID, t, ev.RawInput) {
			return
		}
		h.completeTool(s, ev.ID, t, ev.Status == "completed", ev.Content)
	}
}

func (h *Host) agentTitle(s *session, raw string) {
	title := cleanTitle(raw)
	if title == "" {
		return
	}
	if s.turn.active != "" {
		h.setTitle(s, title)
		return
	}
	now := h.now()
	ts := &s.title
	if now.Sub(ts.last) >= titleInterval && !ts.timer {
		h.setTitle(s, title)
		return
	}
	ts.pending = &title
	if ts.timer {
		return
	}
	ts.timer = true
	wait := titleInterval - now.Sub(ts.last)
	time.AfterFunc(max(wait, 0), func() {
		h.do(func() {
			ts.timer = false
			if s.disposed || ts.pending == nil {
				return
			}
			title := *ts.pending
			ts.pending = nil
			h.setTitle(s, title)
		})
	})
}

func (h *Host) setTitle(s *session, title string) {
	s.title.last = h.now()
	h.dispatch(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{Type: ahptypes.ActionTypeSessionTitleChanged, Title: title}})
}

// planPart adds the plan checklist before the gateway ends a turn. It
// returns false if the turn ended at a content limit instead.
func (h *Host) planPart(s *session) bool {
	plan := s.turn.content.plan
	if len(plan) == 0 {
		return true
	}
	var b strings.Builder
	for _, e := range plan {
		mark := " "
		if e.Done {
			mark = "x"
		}
		fmt.Fprintf(&b, "- [%s] %s\n", mark, strings.ReplaceAll(e.Content, "\n", " "))
	}
	id, ok := h.newPart(s, false)
	if !ok {
		return false
	}
	return h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatDeltaAction{
		Type: ahptypes.ActionTypeChatDelta, TurnId: s.turn.active, PartId: id, Content: b.String(),
	}})
}

// PromptDone reports how session/prompt returned for turnID. A stopReason of
// "" means the request failed with errMessage.
func (h *Host) PromptDone(uri, turnID, stopReason, errMessage string) {
	h.do(func() {
		s := h.session(uri)
		if s == nil {
			return
		}
		if turnID != s.turn.active {
			if s.turn.stopping {
				s.turn.stopping = false
			}
			return
		}
		h.endTurn(s, stopReason, errMessage)
	})
}

func (h *Host) endTurn(s *session, stopReason, errMessage string) {
	turnID := s.turn.active
	switch stopReason {
	case "cancelled":
		h.cancelPending(s)
		h.dispatch(s.chatURI, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
			Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID, Duration: h.durationMs(s),
		}})
		s.turn.active = ""
		return
	case "refusal":
		if h.planPart(s) {
			h.endTurnWithError(s, "refusal", "The agent refused to continue.")
		}
		return
	case "":
		if h.planPart(s) {
			h.endTurnWithError(s, "agentError", cutText(cleanMessage(errMessage), 1000))
		}
		return
	}
	if !h.planPart(s) {
		return
	}
	if stopReason != "end_turn" {
		text := "The agent stopped: " + cleanTitle(stopReason) + "."
		if !h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatResponsePartAction{
			Type: ahptypes.ActionTypeChatResponsePart, TurnId: turnID,
			Part: ahptypes.ResponsePart{Value: &ahptypes.SystemNotificationResponsePart{
				Kind: ahptypes.ResponsePartKindSystemNotification, Content: ahptypes.NewStringOrMarkdownPlain(text),
			}},
		}}) {
			return
		}
	}
	h.cancelPending(s)
	h.dispatch(s.chatURI, ahptypes.StateAction{Value: &ahptypes.ChatTurnCompleteAction{
		Type: ahptypes.ActionTypeChatTurnComplete, TurnId: turnID, Duration: h.durationMs(s),
	}})
	s.turn.active = ""
}

func cleanMessage(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// AgentExited reports that the session's agent process ended; code is nil
// when unknown.
func (h *Host) AgentExited(uri string, code *int) {
	h.do(func() {
		s := h.session(uri)
		if s == nil || s.phase == PhaseCreating || s.phase == PhaseFailed {
			return
		}
		h.log.Info("Agent exited", "session", uri, "sandbox", s.sandboxName, "exit_code", code)
		if s.turn.active != "" {
			msg := "the agent process exited"
			if code != nil {
				msg = fmt.Sprintf("the agent process exited with code %d", *code)
			}
			h.endTurnWithError(s, "agentExited", msg)
		}
		h.cancelPending(s)
		s.turn.stopping = false
		s.phase = PhaseAgentLost
	})
}

// RequestPermission records a permission request and asks the clients. The
// answer goes to the session's port.
func (h *Host) RequestPermission(uri string, req PermissionRequest) {
	h.do(func() {
		s := h.session(uri)
		if s == nil {
			return
		}
		refuse := func(why string) {
			h.log.Info("Answered a permission request with cancelled", "session", uri, "reason", why)
			s.port.AnswerPermission(req.ToolCallID, "")
		}
		switch {
		case s.turn.active == "":
			h.log.Warn("Agent asked for permission outside a turn", "session", uri)
			s.port.AnswerPermission(req.ToolCallID, "")
			return
		case len(s.turn.pending) >= maxPending:
			refuse("too many pending requests")
			return
		case len(req.Options) > maxOptions:
			refuse("too many options")
			return
		case s.turn.pending[req.ToolCallID] != nil:
			refuse("a request for this tool call is already pending")
			return
		}
		title := ""
		if req.Title != nil {
			title = cleanTitle(*req.Title)
		}
		t := s.turn.content.tools[req.ToolCallID]
		if t == nil {
			display := title
			if display == "" {
				display = "Permission request"
			}
			var ok bool
			if t, ok = h.startTool(s, req.ToolCallID, display, req.Kind); !ok {
				s.port.AnswerPermission(req.ToolCallID, "")
				return
			}
		}
		if title != "" {
			t.title = title
		}
		p := &pendingInput{kind: pendingPermission, acpKind: map[string]string{}}
		for _, o := range req.Options {
			kind := ahptypes.ConfirmationOptionKindDeny
			if o.Kind == "allow_once" || o.Kind == "allow_always" {
				kind = ahptypes.ConfirmationOptionKindApprove
			}
			p.options = append(p.options, ahptypes.ConfirmationOption{Id: o.ID, Label: cleanTitle(o.Name), Kind: kind})
			p.acpKind[o.ID] = o.Kind
		}
		if !h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
			Type: ahptypes.ActionTypeChatToolCallReady, TurnId: s.turn.active, ToolCallId: req.ToolCallID,
			InvocationMessage: ahptypes.NewStringOrMarkdownPlain(t.title), ToolInput: h.toolInput(req.RawInput, false), Options: p.options,
		}}) {
			s.port.AnswerPermission(req.ToolCallID, "")
			return
		}
		t.ready = true
		s.turn.pending[req.ToolCallID] = p
		state := h.pendingConfirmation(s, req.ToolCallID)
		h.dispatch(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionInputNeededSetAction{
			Type: ahptypes.ActionTypeSessionInputNeededSet,
			Request: ahptypes.SessionInputRequest{Value: &ahptypes.SessionToolConfirmationRequest{
				Id: req.ToolCallID, Chat: s.chatURI, Kind: ahptypes.SessionInputRequestKindToolConfirmation,
				TurnId: s.turn.active, ToolCall: state,
			}},
		}})
	})
}

func (h *Host) pendingConfirmation(s *session, id string) ahptypes.ToolCallConfirmationState {
	if s.chat.ActiveTurn != nil {
		for _, part := range s.chat.ActiveTurn.ResponseParts {
			tc, ok := part.Value.(*ahptypes.ToolCallResponsePart)
			if !ok {
				continue
			}
			if p, ok := tc.ToolCall.Value.(*ahptypes.ToolCallPendingConfirmationState); ok && p.ToolCallId == id {
				return ahptypes.ToolCallConfirmationState{Value: p}
			}
		}
	}
	return ahptypes.ToolCallConfirmationState{}
}

// RequestInput records a form elicitation under id and asks the clients.
// The answer goes to the session's port.
func (h *Host) RequestInput(uri, id string, form *InputForm) {
	h.do(func() {
		s := h.session(uri)
		if s == nil {
			return
		}
		cancel := func(why string) {
			h.log.Info("Answered an agent question with cancel", "session", uri, "reason", why)
			s.port.AnswerInput(id, InputAnswer{Response: ahptypes.ChatInputResponseKindCancel})
		}
		switch {
		case s.turn.active == "":
			cancel("no turn is active")
			return
		case len(s.turn.pending) >= maxPending:
			cancel("too many pending requests")
			return
		case len(form.Questions) > maxQuestions:
			cancel("too many questions")
			return
		}
		form.Message = cutText(cleanMessage(form.Message), maxToolText)
		for i := range form.Questions {
			q := &form.Questions[i]
			if len(q.Options) > maxQuestionOptions {
				cancel("too many options")
				return
			}
			q.Title = cleanTitle(q.Title)
			q.Message = cutText(cleanMessage(q.Message), 2000)
			for j := range q.Options {
				q.Options[j].Label = cleanTitle(q.Options[j].Label)
			}
		}
		req := form.Request(id)
		if len(mustJSON(req)) > maxInputRequest {
			cancel("the request is too large")
			return
		}
		s.turn.content.open = nil
		if !h.dispatchTurn(s, ahptypes.StateAction{Value: &ahptypes.ChatInputRequestedAction{
			Type: ahptypes.ActionTypeChatInputRequested, Request: req,
		}}) {
			s.port.AnswerInput(id, InputAnswer{Response: ahptypes.ChatInputResponseKindCancel})
			return
		}
		s.turn.pending[id] = &pendingInput{kind: pendingElicitation, form: form}
		h.dispatch(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionInputNeededSetAction{
			Type: ahptypes.ActionTypeSessionInputNeededSet,
			Request: ahptypes.SessionInputRequest{Value: &ahptypes.SessionChatInputRequest{
				Id: id, Chat: s.chatURI, Kind: ahptypes.SessionInputRequestKindChatInput, Request: req,
			}},
		}})
	})
}

// Shutdown sends ACP session/cancel for every active turn.
func (h *Host) Shutdown() {
	h.call(func() {
		for _, uri := range sortedKeys(h.sessions) {
			s := h.sessions[uri]
			if s.turn.active != "" && s.port != nil {
				s.port.Cancel()
			}
		}
	})
}
