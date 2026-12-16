package host

import (
	"encoding/json"
	"strings"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// clientDispatchable is IS_CLIENT_DISPATCHABLE from AHP v1.1.0
// types/action-origin.generated.ts: the 48 action types a client may send.
var clientDispatchable = map[ahptypes.ActionType]bool{
	ahptypes.ActionTypeRootConfigChanged:                   true,
	ahptypes.ActionTypeSessionTitleChanged:                 true,
	ahptypes.ActionTypeSessionActiveClientSet:              true,
	ahptypes.ActionTypeSessionActiveClientRemoved:          true,
	ahptypes.ActionTypeSessionWorkingDirectorySet:          true,
	ahptypes.ActionTypeSessionWorkingDirectoryRemoved:      true,
	ahptypes.ActionTypeSessionWorkingDirectoryReplaced:     true,
	ahptypes.ActionTypeSessionCustomizationToggled:         true,
	ahptypes.ActionTypeSessionMcpServerStartRequested:      true,
	ahptypes.ActionTypeSessionMcpServerStopRequested:       true,
	ahptypes.ActionTypeSessionMcpServerBackgroundRequested: true,
	ahptypes.ActionTypeSessionIsReadChanged:                true,
	ahptypes.ActionTypeSessionIsArchivedChanged:            true,
	ahptypes.ActionTypeSessionConfigChanged:                true,
	ahptypes.ActionTypeChatTurnStarted:                     true,
	ahptypes.ActionTypeChatToolCallConfirmed:               true,
	ahptypes.ActionTypeChatToolCallComplete:                true,
	ahptypes.ActionTypeChatToolCallResultConfirmed:         true,
	ahptypes.ActionTypeChatToolCallContentChanged:          true,
	ahptypes.ActionTypeChatTurnCancelled:                   true,
	ahptypes.ActionTypeChatTurnResume:                      true,
	ahptypes.ActionTypeChatWorkingDirectorySet:             true,
	ahptypes.ActionTypeChatWorkingDirectoryRemoved:         true,
	ahptypes.ActionTypeChatPendingMessageSet:               true,
	ahptypes.ActionTypeChatPendingMessageRemoved:           true,
	ahptypes.ActionTypeChatQueuedMessagesReordered:         true,
	ahptypes.ActionTypeChatDraftChanged:                    true,
	ahptypes.ActionTypeChatIsReadChanged:                   true,
	ahptypes.ActionTypeChatIsArchivedChanged:               true,
	ahptypes.ActionTypeChatConfigChanged:                   true,
	ahptypes.ActionTypeChatInputAnswerChanged:              true,
	ahptypes.ActionTypeChatInputCompleted:                  true,
	ahptypes.ActionTypeChatTruncated:                       true,
	ahptypes.ActionTypeChangesetFilesReviewChanged:         true,
	ahptypes.ActionTypeAnnotationsSet:                      true,
	ahptypes.ActionTypeAnnotationsUpdated:                  true,
	ahptypes.ActionTypeAnnotationsRemoved:                  true,
	ahptypes.ActionTypeAnnotationsEntrySet:                 true,
	ahptypes.ActionTypeAnnotationsEntryRemoved:             true,
	ahptypes.ActionTypeTerminalInput:                       true,
	ahptypes.ActionTypeTerminalResized:                     true,
	ahptypes.ActionTypeTerminalClaimed:                     true,
	ahptypes.ActionTypeTerminalTitleChanged:                true,
	ahptypes.ActionTypeTerminalCleared:                     true,
	ahptypes.ActionTypeAutomationCreateRequested:           true,
	ahptypes.ActionTypeAutomationUpdateRequested:           true,
	ahptypes.ActionTypeAutomationRemoved:                   true,
	ahptypes.ActionTypeAutomationRunCancelRequested:        true,
}

type actionPolicy int

const (
	policyReject    actionPolicy = iota // client-dispatchable but outside v1
	policyStateOnly                     // reduce and echo, no side effect
	policyEffect                        // reduce, echo, then a side effect
)

var actionPolicies = map[ahptypes.ActionType]actionPolicy{
	ahptypes.ActionTypeChatTurnStarted:            policyEffect,
	ahptypes.ActionTypeChatTurnCancelled:          policyEffect,
	ahptypes.ActionTypeChatToolCallConfirmed:      policyEffect,
	ahptypes.ActionTypeChatInputCompleted:         policyEffect,
	ahptypes.ActionTypeTerminalInput:              policyEffect,
	ahptypes.ActionTypeTerminalResized:            policyEffect,
	ahptypes.ActionTypeChatInputAnswerChanged:     policyStateOnly,
	ahptypes.ActionTypeRootConfigChanged:          policyStateOnly,
	ahptypes.ActionTypeSessionConfigChanged:       policyStateOnly,
	ahptypes.ActionTypeChatConfigChanged:          policyStateOnly,
	ahptypes.ActionTypeSessionTitleChanged:        policyStateOnly,
	ahptypes.ActionTypeSessionActiveClientSet:     policyStateOnly,
	ahptypes.ActionTypeSessionActiveClientRemoved: policyStateOnly,
	ahptypes.ActionTypeSessionIsReadChanged:       policyStateOnly,
	ahptypes.ActionTypeSessionIsArchivedChanged:   policyStateOnly,
	ahptypes.ActionTypeChatDraftChanged:           policyStateOnly,
	ahptypes.ActionTypeChatIsReadChanged:          policyStateOnly,
	ahptypes.ActionTypeChatIsArchivedChanged:      policyStateOnly,
	ahptypes.ActionTypeTerminalClaimed:            policyStateOnly,
	ahptypes.ActionTypeTerminalTitleChanged:       policyStateOnly,
	ahptypes.ActionTypeTerminalCleared:            policyStateOnly,
}

type channelKind int

const (
	kindRoot channelKind = iota
	kindSession
	kindChat
	kindTerminal
	kindWatch
)

// kindOfAction returns the channel kind an action type applies to, or false
// for a type that applies to no channel sbx-ahp serves.
func kindOfAction(t ahptypes.ActionType) (channelKind, bool) {
	prefix, _, _ := strings.Cut(string(t), "/")
	switch prefix {
	case "root":
		return kindRoot, true
	case "session":
		return kindSession, true
	case "chat":
		return kindChat, true
	case "terminal":
		return kindTerminal, true
	}
	return 0, false
}

// classify decodes a client action and returns the reason to reject it, or
// "" with its policy.
func classify(kind channelKind, raw json.RawMessage) (ahptypes.ActionType, ahptypes.StateAction, actionPolicy, string) {
	var probe struct {
		Type *string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.Type == nil {
		return "", ahptypes.StateAction{}, 0, "malformed action"
	}
	t := ahptypes.ActionType(*probe.Type)
	var action ahptypes.StateAction
	if err := json.Unmarshal(raw, &action); err != nil {
		return t, action, 0, "malformed action"
	}
	if _, unknown := action.Value.(*ahptypes.StateActionUnknown); unknown || action.Value == nil {
		return t, action, 0, "unknown action type"
	}
	if !clientDispatchable[t] {
		return t, action, 0, string(t) + " is dispatched by the server only"
	}
	if k, ok := kindOfAction(t); !ok || k != kind {
		return t, action, 0, string(t) + " does not apply to this channel"
	}
	policy, ok := actionPolicies[t]
	if !ok || policy == policyReject {
		return t, action, 0, string(t) + " is not supported by sbx-ahp"
	}
	return t, action, policy, ""
}
