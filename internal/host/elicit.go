package host

import (
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// InputForm is an agent's form elicitation, translated into AHP questions.
type InputForm struct {
	Message   string
	Questions []InputQuestion // in display order
}

// InputQuestion is one form field.
type InputQuestion struct {
	ID       string // the schema property name
	Kind     ahptypes.ChatInputQuestionKind
	Title    string
	Message  string
	Required bool
	Format   string
	Options  []ahptypes.ChatInputOption // single-select and multi-select

	MinLength, MaxLength *int64   // text
	Min, Max             *float64 // number and integer
	MinItems, MaxItems   *int64   // multi-select

	DefaultText   *string
	DefaultNumber *float64
	DefaultBool   *bool
}

// InputAnswer is the response to an elicitation. Content maps a property name
// to a string, float64, int64, bool or []string.
type InputAnswer struct {
	Response ahptypes.ChatInputResponseKind
	Content  map[string]any
}

// Request builds the AHP input request for the form.
func (f *InputForm) Request(id string) ahptypes.ChatInputRequest {
	req := ahptypes.ChatInputRequest{Id: id}
	if f.Message != "" {
		msg := f.Message
		req.Message = &msg
	}
	for _, q := range f.Questions {
		req.Questions = append(req.Questions, q.ahp())
	}
	return req
}

func optional[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func (q InputQuestion) ahp() ahptypes.ChatInputQuestion {
	title := optional(q.Title)
	required := &q.Required
	message := q.Message
	if message == "" {
		message = q.ID
	}
	switch q.Kind {
	case ahptypes.ChatInputQuestionKindNumber, ahptypes.ChatInputQuestionKindInteger:
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputNumberQuestion{
			Id: q.ID, Title: title, Message: message, Required: required, Kind: q.Kind,
			Min: q.Min, Max: q.Max, DefaultValue: q.DefaultNumber,
		}}
	case ahptypes.ChatInputQuestionKindBoolean:
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputBooleanQuestion{
			Id: q.ID, Title: title, Message: message, Required: required, Kind: q.Kind, DefaultValue: q.DefaultBool,
		}}
	case ahptypes.ChatInputQuestionKindSingleSelect:
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputSingleSelectQuestion{
			Id: q.ID, Title: title, Message: message, Required: required, Kind: q.Kind, Options: q.Options,
		}}
	case ahptypes.ChatInputQuestionKindMultiSelect:
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputMultiSelectQuestion{
			Id: q.ID, Title: title, Message: message, Required: required, Kind: q.Kind, Options: q.Options,
			Min: q.MinItems, Max: q.MaxItems,
		}}
	default:
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputTextQuestion{
			Id: q.ID, Title: title, Message: message, Required: required, Kind: ahptypes.ChatInputQuestionKindText,
			Format: optional(q.Format), Min: q.MinLength, Max: q.MaxLength, DefaultValue: q.DefaultText,
		}}
	}
}

// Answer checks the answers against the form and returns the content to send
// to the agent, or a reason to refuse them.
func (f *InputForm) Answer(answers map[string]ahptypes.ChatInputAnswer) (map[string]any, string) {
	content := map[string]any{}
	for _, q := range f.Questions {
		a, ok := answers[q.ID]
		var answered *ahptypes.ChatInputAnswered
		if ok {
			answered, _ = a.Value.(*ahptypes.ChatInputAnswered)
		}
		if answered == nil {
			if q.Required {
				return nil, fmt.Sprintf("the question %q needs an answer", q.ID)
			}
			continue
		}
		v, reason := q.check(answered.Value)
		if reason != "" {
			return nil, fmt.Sprintf("the answer to %q %s", q.ID, reason)
		}
		content[q.ID] = v
	}
	return content, ""
}

func (q InputQuestion) hasOption(id string) bool {
	for _, o := range q.Options {
		if o.Id == id {
			return true
		}
	}
	return false
}

func (q InputQuestion) check(v ahptypes.ChatInputAnswerValue) (any, string) {
	switch q.Kind {
	case ahptypes.ChatInputQuestionKindText:
		t, ok := v.Value.(*ahptypes.ChatInputTextAnswerValue)
		if !ok {
			return nil, "must be text"
		}
		n := int64(utf8.RuneCountInString(t.Value))
		if q.MinLength != nil && n < *q.MinLength || q.MaxLength != nil && n > *q.MaxLength {
			return nil, "has the wrong length"
		}
		return t.Value, ""
	case ahptypes.ChatInputQuestionKindNumber, ahptypes.ChatInputQuestionKindInteger:
		n, ok := v.Value.(*ahptypes.ChatInputNumberAnswerValue)
		if !ok || math.IsNaN(n.Value) || math.IsInf(n.Value, 0) {
			return nil, "must be a number"
		}
		if q.Min != nil && n.Value < *q.Min || q.Max != nil && n.Value > *q.Max {
			return nil, "is out of range"
		}
		if q.Kind == ahptypes.ChatInputQuestionKindInteger {
			if n.Value != math.Trunc(n.Value) || math.Abs(n.Value) > 1<<53 {
				return nil, "must be a whole number"
			}
			return int64(n.Value), ""
		}
		return n.Value, ""
	case ahptypes.ChatInputQuestionKindBoolean:
		b, ok := v.Value.(*ahptypes.ChatInputBooleanAnswerValue)
		if !ok {
			return nil, "must be true or false"
		}
		return b.Value, ""
	case ahptypes.ChatInputQuestionKindSingleSelect:
		s, ok := v.Value.(*ahptypes.ChatInputSelectedAnswerValue)
		if !ok || len(s.FreeformValues) > 0 || !q.hasOption(s.Value) {
			return nil, "must be one of the options"
		}
		return s.Value, ""
	case ahptypes.ChatInputQuestionKindMultiSelect:
		m, ok := v.Value.(*ahptypes.ChatInputSelectedManyAnswerValue)
		if !ok || len(m.FreeformValues) > 0 {
			return nil, "must be a selection of the options"
		}
		seen := map[string]bool{}
		for _, id := range m.Value {
			if !q.hasOption(id) || seen[id] {
				return nil, "must be a selection of the options"
			}
			seen[id] = true
		}
		n := int64(len(m.Value))
		if q.MinItems != nil && n < *q.MinItems || q.MaxItems != nil && n > *q.MaxItems {
			return nil, "selects the wrong number of options"
		}
		return append([]string{}, m.Value...), ""
	}
	return nil, "has an unsupported kind"
}

// mergedAnswers combines the answers synced with chat/inputAnswerChanged
// with the final ones, the way the reducer records them.
func (h *Host) mergedAnswers(s *session, requestID string, final map[string]ahptypes.ChatInputAnswer) map[string]ahptypes.ChatInputAnswer {
	merged := map[string]ahptypes.ChatInputAnswer{}
	if s.chat.ActiveTurn != nil {
		for _, part := range s.chat.ActiveTurn.ResponseParts {
			if in, ok := part.Value.(*ahptypes.InputRequestResponsePart); ok && in.Response == nil && in.Request.Id == requestID {
				for k, v := range in.Request.Answers {
					merged[k] = v
				}
			}
		}
	}
	for k, v := range final {
		merged[k] = v
	}
	return merged
}
