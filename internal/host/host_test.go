package host

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestClientDispatchableHasThe48Types(t *testing.T) {
	want := []string{
		"annotations/entryRemoved", "annotations/entrySet", "annotations/removed", "annotations/set", "annotations/updated",
		"automation/createRequested", "automation/removed", "automation/updateRequested", "automationRun/cancelRequested",
		"changeset/filesReviewChanged",
		"chat/configChanged", "chat/draftChanged", "chat/inputAnswerChanged", "chat/inputCompleted", "chat/isArchivedChanged",
		"chat/isReadChanged", "chat/pendingMessageRemoved", "chat/pendingMessageSet", "chat/queuedMessagesReordered",
		"chat/toolCallComplete", "chat/toolCallConfirmed", "chat/toolCallContentChanged", "chat/toolCallResultConfirmed",
		"chat/truncated", "chat/turnCancelled", "chat/turnResume", "chat/turnStarted", "chat/workingDirectoryRemoved",
		"chat/workingDirectorySet",
		"root/configChanged",
		"session/activeClientRemoved", "session/activeClientSet", "session/configChanged", "session/customizationToggled",
		"session/isArchivedChanged", "session/isReadChanged", "session/mcpServerBackgroundRequested",
		"session/mcpServerStartRequested", "session/mcpServerStopRequested", "session/titleChanged",
		"session/workingDirectoryRemoved", "session/workingDirectoryReplaced", "session/workingDirectorySet",
		"terminal/claimed", "terminal/cleared", "terminal/input", "terminal/resized", "terminal/titleChanged",
	}
	var got []string
	for t, ok := range clientDispatchable {
		if ok {
			got = append(got, string(t))
		}
	}
	slices.Sort(got)
	if len(got) != 48 || !slices.Equal(got, want) {
		t.Fatalf("clientDispatchable has %d types:\n%s", len(got), strings.Join(got, "\n"))
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		kind   channelKind
		action string
		policy actionPolicy
		reason string
	}{
		{kindSession, `{"type":"session/titleChanged","title":"x"}`, policyStateOnly, ""},
		{kindChat, `{"type":"chat/turnStarted","turnId":"t","startedAt":"s","message":{"text":"hi"}}`, policyEffect, ""},
		{kindChat, `{"type":"chat/inputAnswerChanged","requestId":"e1","questionId":"q"}`, policyStateOnly, ""},
		{kindChat, `{"type":"chat/inputCompleted","requestId":"e1","response":"decline"}`, policyEffect, ""},
		{kindTerminal, `{"type":"terminal/input","data":"ls\r"}`, policyEffect, ""},
		{kindChat, `{"type":"chat/truncated"}`, 0, "chat/truncated is not supported by sbx-ahp"},
		{kindSession, `{"type":"session/ready"}`, 0, "session/ready is dispatched by the server only"},
		{kindSession, `{"type":"chat/turnStarted","turnId":"t","startedAt":"s","message":{"text":"hi"}}`, 0, "chat/turnStarted does not apply to this channel"},
		{kindSession, `{"type":"annotations/set","annotations":{}}`, 0, "does not apply to this channel"},
		{kindSession, `{"type":"session/whatever"}`, 0, "unknown action type"},
		{kindSession, `{"title":"x"}`, 0, "malformed action"},
		{kindSession, `[]`, 0, "malformed action"},
		{kindChat, `{"type":"chat/turnStarted","turnId":7}`, 0, "malformed action"},
	} {
		_, _, policy, reason := classify(tc.kind, json.RawMessage(tc.action))
		if !strings.Contains(reason, tc.reason) || (tc.reason == "" && reason != "") {
			t.Errorf("%s: reason %q, want %q", tc.action, reason, tc.reason)
		}
		if tc.reason == "" && policy != tc.policy {
			t.Errorf("%s: policy %v, want %v", tc.action, policy, tc.policy)
		}
	}
}

func TestReplayBufferBounds(t *testing.T) {
	r := &replayBuffer{maxEntries: 3, maxBytes: 10}
	for seq := int64(1); seq <= 5; seq++ {
		r.add(replayEntry{seq: seq, channel: "c", data: []byte("ab")})
	}
	if len(r.entries) != 3 || r.entries[0].seq != 3 {
		t.Fatalf("kept %d entries from %d", len(r.entries), r.entries[0].seq)
	}
	if !r.covers(2, 5) || r.covers(1, 5) || !r.covers(5, 5) || r.covers(6, 5) {
		t.Fatal("covers is wrong")
	}
	if got := r.after(3, map[string]bool{"c": true}); len(got) != 2 {
		t.Fatalf("after(3) returned %d", len(got))
	}
	if got := r.after(3, map[string]bool{"other": true}); len(got) != 0 {
		t.Fatalf("after(3) for another channel returned %d", len(got))
	}
	r.add(replayEntry{seq: 6, channel: "c", data: []byte("0123456789")})
	if len(r.entries) != 1 || r.bytes != 10 {
		t.Fatalf("byte cap kept %d entries, %d bytes", len(r.entries), r.bytes)
	}
	r.add(replayEntry{seq: 7, channel: "c", data: []byte("0123456789abc")})
	if len(r.entries) != 1 || r.entries[0].seq != 7 {
		t.Fatal("an envelope above the byte cap must still be kept alone")
	}
}

func answered(v ahptypes.ChatInputAnswerValue) ahptypes.ChatInputAnswer {
	return ahptypes.ChatInputAnswer{Value: &ahptypes.ChatInputAnswered{State: ahptypes.ChatInputAnswerStateSubmitted, Value: v}}
}

func ptr[T any](v T) *T { return &v }

func TestInputFormAnswer(t *testing.T) {
	form := &InputForm{Message: "Pick", Questions: []InputQuestion{
		{ID: "name", Kind: ahptypes.ChatInputQuestionKindText, Required: true, MaxLength: ptr(int64(5))},
		{ID: "count", Kind: ahptypes.ChatInputQuestionKindInteger, Min: ptr(1.0), Max: ptr(10.0)},
		{ID: "ok", Kind: ahptypes.ChatInputQuestionKindBoolean},
		{ID: "color", Kind: ahptypes.ChatInputQuestionKindSingleSelect, Options: []ahptypes.ChatInputOption{{Id: "red", Label: "Red"}, {Id: "blue", Label: "Blue"}}},
		{ID: "tags", Kind: ahptypes.ChatInputQuestionKindMultiSelect, MaxItems: ptr(int64(2)), Options: []ahptypes.ChatInputOption{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}, {Id: "c", Label: "C"}}},
	}}
	good := map[string]ahptypes.ChatInputAnswer{
		"name":  answered(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputTextAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindText, Value: "Ann"}}),
		"count": answered(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindNumber, Value: 3}}),
		"ok":    answered(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputBooleanAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindBoolean, Value: true}}),
		"color": answered(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindSelected, Value: "blue"}}),
		"tags":  answered(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedManyAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindSelectedMany, Value: []string{"a", "c"}}}),
	}
	content, reason := form.Answer(good)
	if reason != "" {
		t.Fatal(reason)
	}
	if content["name"] != "Ann" || content["count"] != int64(3) || content["ok"] != true || content["color"] != "blue" ||
		!slices.Equal(content["tags"].([]string), []string{"a", "c"}) {
		t.Fatalf("content %#v", content)
	}

	bad := func(id string, v ahptypes.ChatInputAnswerValue) map[string]ahptypes.ChatInputAnswer {
		m := map[string]ahptypes.ChatInputAnswer{}
		for k, a := range good {
			m[k] = a
		}
		m[id] = answered(v)
		return m
	}
	for name, answers := range map[string]map[string]ahptypes.ChatInputAnswer{
		"too long":       bad("name", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputTextAnswerValue{Value: "Annabel"}}),
		"not whole":      bad("count", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Value: 2.5}}),
		"out of range":   bad("count", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Value: 11}}),
		"wrong kind":     bad("ok", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputTextAnswerValue{Value: "yes"}}),
		"unknown option": bad("color", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedAnswerValue{Value: "green"}}),
		"freeform":       bad("color", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedAnswerValue{Value: "red", FreeformValues: []string{"x"}}}),
		"too many":       bad("tags", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedManyAnswerValue{Value: []string{"a", "b", "c"}}}),
		"duplicate":      bad("tags", ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedManyAnswerValue{Value: []string{"a", "a"}}}),
	} {
		if _, reason := form.Answer(answers); reason == "" {
			t.Errorf("%s: accepted", name)
		}
	}
	missing := map[string]ahptypes.ChatInputAnswer{"name": {Value: &ahptypes.ChatInputSkipped{State: ahptypes.ChatInputAnswerStateSkipped}}}
	if _, reason := form.Answer(missing); !strings.Contains(reason, "needs an answer") {
		t.Fatalf("skipped required question: %q", reason)
	}
	content, reason = form.Answer(map[string]ahptypes.ChatInputAnswer{"name": good["name"]})
	if reason != "" || len(content) != 1 {
		t.Fatalf("optional questions left out: %v %q", content, reason)
	}

	req := form.Request("e1")
	if req.Id != "e1" || len(req.Questions) != 5 || req.Message == nil || *req.Message != "Pick" {
		t.Fatalf("request %+v", req)
	}
	b, _ := json.Marshal(req)
	var back ahptypes.ChatInputRequest
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("request does not round-trip: %v", err)
	}
}
