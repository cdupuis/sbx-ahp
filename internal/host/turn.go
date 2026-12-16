package host

import (
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const (
	turnContentLimit = 1 << 20
	chatContentLimit = 3 << 20
	cancelKillAfter  = 5 * time.Second
)

type turnState struct {
	active     string // turnId of the active turn, "" between turns
	acceptedAt time.Time
	stopping   bool // a cancelled or stopped turn waits for session/prompt to return
	turnBytes  int
	chatBytes  int
	chatFull   bool                     // a turn stopped at the chat limit; no further turns
	queued     *queuedPrompt            // a prompt accepted while the agent was starting
	pending    map[string]*pendingInput // by toolCallId or elicitation request id
	answered   map[string]bool          // ids answered in the active turn
	stopGen    int                      // invalidates kill timers of earlier stops
	content    turnContent
}

type queuedPrompt struct{ turnID, text string }

type pendingKind int

const (
	pendingPermission pendingKind = iota
	pendingElicitation
)

type pendingInput struct {
	kind    pendingKind
	options []ahptypes.ConfirmationOption // permission
	acpKind map[string]string             // permission: option id -> ACP kind
	form    *InputForm                    // elicitation
	content map[string]any                // elicitation: the checked answers
}

func (h *Host) durationMs(s *session) int64 {
	return h.now().Sub(s.turn.acceptedAt).Milliseconds()
}

// precondition checks a client action with a side effect against the
// session or terminal state, and returns a rejection reason or "".
func (h *Host) precondition(ch *channel, a ahptypes.StateAction) string {
	if ch.kind == kindTerminal {
		return h.terminalPrecondition(ch, a)
	}
	s := ch.owner
	if s == nil {
		return "the session is not ready"
	}
	switch a := a.Value.(type) {
	case *ahptypes.ChatTurnStartedAction:
		switch {
		case s.phase == PhaseAgentLost:
			return "the agent process ended; create a new session"
		case s.phase == PhaseFailed:
			return "the agent failed to start; create a new session"
		case s.phase != PhaseReady && s.phase != PhaseCreating || s.port == nil && !s.waking:
			return "the session is not ready"
		case s.turn.active != "":
			return "a turn is in progress"
		case s.turn.stopping:
			return "the previous turn is still stopping"
		case len(a.Message.Attachments) > 0:
			return "attachments are not supported by sbx-ahp"
		case s.turn.chatFull || s.turn.chatBytes >= chatContentLimit:
			return "this chat has reached sbx-ahp's 3 MiB limit; start a new session"
		case s.phase == PhaseReady && !s.port.CanAccept():
			return "the session is not ready"
		}
	case *ahptypes.ChatTurnCancelledAction:
		if s.turn.active == "" || a.TurnId != s.turn.active {
			return "no such active turn"
		}
	case *ahptypes.ChatToolCallConfirmedAction:
		if a.EditedToolInput != nil {
			return "editing tool input is not supported by sbx-ahp"
		}
		if s.turn.answered[a.ToolCallId] {
			return "already answered"
		}
		p := s.turn.pending[a.ToolCallId]
		if a.TurnId != s.turn.active || p == nil || p.kind != pendingPermission {
			return "the tool call is not waiting for confirmation"
		}
	case *ahptypes.ChatInputCompletedAction:
		if s.turn.answered[a.RequestId] {
			return "already answered"
		}
		p := s.turn.pending[a.RequestId]
		if s.turn.active == "" || p == nil || p.kind != pendingElicitation {
			return "the input request is not pending"
		}
		if a.Response == ahptypes.ChatInputResponseKindAccept {
			content, reason := p.form.Answer(h.mergedAnswers(s, a.RequestId, a.Answers))
			if reason != "" {
				return reason
			}
			p.content = content
		}
	}
	return ""
}

// effect queues the side effect of an accepted client action.
func (h *Host) effect(ch *channel, a ahptypes.StateAction) {
	if ch.kind == kindTerminal {
		h.terminalEffect(ch, a)
		return
	}
	s := ch.owner
	switch a := a.Value.(type) {
	case *ahptypes.ChatTurnStartedAction:
		s.turn.active = a.TurnId
		s.turn.acceptedAt = h.now()
		s.turn.turnBytes = 0
		s.turn.pending = map[string]*pendingInput{}
		s.turn.answered = map[string]bool{}
		s.turn.content = turnContent{tools: map[string]*toolTrack{}}
		if s.phase == PhaseCreating {
			s.turn.queued = &queuedPrompt{turnID: a.TurnId, text: a.Message.Text}
			return
		}
		s.port.Prompt(a.TurnId, a.Message.Text)
	case *ahptypes.ChatTurnCancelledAction:
		h.stopTurn(s)
	case *ahptypes.ChatToolCallConfirmedAction:
		p := s.turn.pending[a.ToolCallId]
		optionID := choosePermissionOption(p, a.SelectedOptionId, a.Approved)
		delete(s.turn.pending, a.ToolCallId)
		s.turn.answered[a.ToolCallId] = true
		s.port.AnswerPermission(a.ToolCallId, optionID)
		h.removeInputNeeded(s, a.ToolCallId)
	case *ahptypes.ChatInputCompletedAction:
		p := s.turn.pending[a.RequestId]
		answer := InputAnswer{Response: a.Response}
		if a.Response == ahptypes.ChatInputResponseKindAccept {
			answer.Content = p.content
		}
		delete(s.turn.pending, a.RequestId)
		s.turn.answered[a.RequestId] = true
		s.port.AnswerInput(a.RequestId, answer)
		h.removeInputNeeded(s, a.RequestId)
	}
}

// stopTurn runs the cancel flow for a turn the AHP state already ended:
// pending requests are cancelled, ACP session/cancel is sent, and the agent
// is killed if session/prompt has not returned within cancelKillAfter.
func (h *Host) stopTurn(s *session) {
	h.cancelPending(s)
	s.turn.active = ""
	h.beginStop(s)
}

// beginStop sends ACP session/cancel for a turn that already ended in AHP
// state, and kills the agent if session/prompt does not return in time.
func (h *Host) beginStop(s *session) {
	s.turn.stopping = true
	s.turn.stopGen++
	gen := s.turn.stopGen
	if s.port != nil {
		s.port.Cancel()
	}
	time.AfterFunc(cancelKillAfter, func() {
		h.do(func() {
			if s.disposed || !s.turn.stopping || s.turn.stopGen != gen {
				return
			}
			h.log.Warn("Agent did not end a cancelled turn; killing it", "session", s.uri, "sandbox", s.sandboxName)
			if s.port != nil {
				s.port.Kill()
			}
			s.turn.stopping = false
			s.phase = PhaseAgentLost
		})
	})
}

// cancelPending answers every pending permission request and elicitation of
// the session with cancelled.
func (h *Host) cancelPending(s *session) {
	for _, id := range sortedKeys(s.turn.pending) {
		p := s.turn.pending[id]
		delete(s.turn.pending, id)
		if s.port != nil {
			if p.kind == pendingPermission {
				s.port.AnswerPermission(id, "")
			} else {
				s.port.AnswerInput(id, InputAnswer{Response: ahptypes.ChatInputResponseKindCancel})
			}
		}
		if !s.disposed {
			h.removeInputNeeded(s, id)
		}
	}
}

func (h *Host) removeInputNeeded(s *session, id string) {
	h.dispatch(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionInputNeededRemovedAction{
		Type: ahptypes.ActionTypeSessionInputNeededRemoved, Id: id,
	}})
}

// endTurnWithError ends the active turn with chat/error.
func (h *Host) endTurnWithError(s *session, errorType, message string) {
	turnID := s.turn.active
	h.cancelPending(s)
	h.dispatch(s.chatURI, ahptypes.StateAction{Value: &ahptypes.ChatErrorAction{
		Type: ahptypes.ActionTypeChatError, TurnId: turnID, Duration: h.durationMs(s),
		Part: ahptypes.ErrorResponsePart{Kind: ahptypes.ResponsePartKindError, Error: ahptypes.ErrorInfo{ErrorType: errorType, Message: message}},
	}})
	s.turn.active = ""
}

func choosePermissionOption(p *pendingInput, selected *string, approved bool) string {
	if selected != nil {
		for _, o := range p.options {
			if o.Id == *selected {
				return o.Id
			}
		}
	}
	for _, o := range p.options {
		k := p.acpKind[o.Id]
		if approved && (k == "allow_once" || k == "allow_always") || !approved && (k == "reject_once" || k == "reject_always") {
			return o.Id
		}
	}
	return ""
}
