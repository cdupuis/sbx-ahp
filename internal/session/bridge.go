package session

import (
	"context"
	"fmt"
	"slices"
	"strings"

	acp "github.com/coder/acp-go-sdk"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/host"
)

// bridge is one session's ACP client. It reaches only its own session:
// routing is by connection, and a message that names another ACP session id
// is dropped or refused.
type bridge struct{ a *agent }

var _ acp.Client = (*bridge)(nil)

func (b *bridge) ours(id acp.SessionId) bool {
	own := b.a.sessionID()
	return own != "" && id == own
}

func (b *bridge) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	if !b.ours(n.SessionId) {
		b.a.log.Debug("Dropped an update for another ACP session")
		return nil
	}
	if ev := translate(n.Update); ev != nil {
		b.a.host().AgentEvent(b.a.uri, ev)
	} else {
		b.a.log.Debug("Ignored an ACP session update")
	}
	return nil
}

func translate(u acp.SessionUpdate) host.AgentEvent {
	switch {
	case u.AgentMessageChunk != nil:
		return host.TextChunk{Text: blockText(u.AgentMessageChunk.Content)}
	case u.AgentThoughtChunk != nil:
		return host.TextChunk{Text: blockText(u.AgentThoughtChunk.Content), Thought: true}
	case u.ToolCall != nil:
		tc := u.ToolCall
		title := tc.Title
		ev := host.ToolCallEvent{ID: string(tc.ToolCallId), Start: true, Title: &title, Kind: string(tc.Kind), Status: string(tc.Status)}
		if len(tc.RawInput) > 0 {
			s := string(tc.RawInput)
			ev.RawInput = &s
		}
		if len(tc.Content) > 0 {
			s := renderContent(tc.Content)
			ev.Content = &s
		}
		return ev
	case u.ToolCallUpdate != nil:
		tc := u.ToolCallUpdate
		ev := host.ToolCallEvent{ID: string(tc.ToolCallId)}
		if v, ok := tc.Title.Value(); ok {
			ev.Title = &v
		}
		if v, ok := tc.Kind.Value(); ok {
			ev.Kind = string(v)
		}
		if v, ok := tc.Status.Value(); ok {
			ev.Status = string(v)
		}
		if v, ok := tc.RawInput.Value(); ok && len(v) > 0 {
			s := string(v)
			ev.RawInput = &s
		}
		if v, ok := tc.Content.Value(); ok {
			s := renderContent(v)
			ev.Content = &s
		}
		return ev
	case u.Plan != nil:
		var entries []host.PlanEntry
		for _, e := range u.Plan.Entries {
			entries = append(entries, host.PlanEntry{Content: e.Content, Done: e.Status == acp.PlanEntryStatusCompleted})
		}
		return host.PlanEvent{Entries: entries}
	case u.SessionInfoUpdate != nil:
		if v, ok := u.SessionInfoUpdate.Title.Value(); ok {
			return host.TitleEvent{Title: v}
		}
	}
	return nil
}

func blockText(c acp.ContentBlock) string {
	switch {
	case c.Text != nil:
		return c.Text.Text
	case c.Image != nil:
		return "[image]"
	case c.Audio != nil:
		return "[audio]"
	case c.ResourceLink != nil:
		return c.ResourceLink.Uri
	case c.Resource != nil:
		if c.Resource.Resource.TextResourceContents != nil {
			return c.Resource.Resource.TextResourceContents.Uri
		}
		if c.Resource.Resource.BlobResourceContents != nil {
			return c.Resource.Resource.BlobResourceContents.Uri
		}
	}
	return ""
}

func renderContent(content []acp.ToolCallContent) string {
	var parts []string
	for _, c := range content {
		switch {
		case c.Content != nil:
			parts = append(parts, blockText(c.Content.Content))
		case c.Diff != nil:
			parts = append(parts, "Edited "+c.Diff.Path)
		}
	}
	return strings.Join(parts, "\n")
}

func (b *bridge) RequestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	cancelled := acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Cancelled: &acp.RequestPermissionOutcomeCancelled{Outcome: "cancelled"}}}
	if !b.ours(p.SessionId) {
		b.a.log.Debug("Refused a permission request for another ACP session")
		return cancelled, nil
	}
	id := string(p.ToolCall.ToolCallId)
	req := host.PermissionRequest{ToolCallID: id, Title: p.ToolCall.Title.Ptr()}
	if v, ok := p.ToolCall.Kind.Value(); ok {
		req.Kind = string(v)
	}
	if v, ok := p.ToolCall.RawInput.Value(); ok && len(v) > 0 {
		s := string(v)
		req.RawInput = &s
	}
	for _, o := range p.Options {
		req.Options = append(req.Options, host.PermissionOption{ID: string(o.OptionId), Name: o.Name, Kind: string(o.Kind)})
	}
	answer := make(chan string, 1)
	b.a.mu.Lock()
	if b.a.permissions[id] != nil {
		b.a.mu.Unlock()
		return cancelled, nil
	}
	b.a.permissions[id] = answer
	b.a.mu.Unlock()
	b.a.host().RequestPermission(b.a.uri, req)
	var option string
	select {
	case option = <-answer:
	case <-ctx.Done():
	case <-b.a.ctx.Done():
	}
	b.a.mu.Lock()
	delete(b.a.permissions, id)
	b.a.mu.Unlock()
	if option == "" {
		return cancelled, nil
	}
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Selected: &acp.RequestPermissionOutcomeSelected{
		Outcome: "selected", OptionId: acp.PermissionOptionId(option),
	}}}, nil
}

var (
	elicitCancel  = acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
	elicitDecline = acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}
)

func (b *bridge) CreateElicitation(ctx context.Context, p acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	if p.Form == nil {
		b.a.log.Info("Refused an agent question that is not a form")
		return elicitCancel, nil
	}
	if p.Form.Session != nil && !b.ours(p.Form.Session.SessionId) {
		b.a.log.Debug("Refused an agent question for another ACP session")
		return elicitCancel, nil
	}
	form, err := formOf(p.Form)
	if err != nil {
		b.a.log.Info("Refused an agent question sbx-ahp cannot show", "reason", err.Error())
		return elicitCancel, nil
	}
	answer := make(chan host.InputAnswer, 1)
	b.a.mu.Lock()
	b.a.elicitSeq++
	id := fmt.Sprintf("e%d", b.a.elicitSeq)
	b.a.inputs[id] = answer
	b.a.mu.Unlock()
	b.a.host().RequestInput(b.a.uri, id, form)
	var got host.InputAnswer
	select {
	case got = <-answer:
	case <-ctx.Done():
	case <-b.a.ctx.Done():
	}
	b.a.mu.Lock()
	delete(b.a.inputs, id)
	b.a.mu.Unlock()
	switch got.Response {
	case ahptypes.ChatInputResponseKindAccept:
		content := map[string]acp.ElicitationContentValue{}
		for k, v := range got.Content {
			switch v := v.(type) {
			case string:
				content[k] = acp.NewElicitationContentValueString(v)
			case int64:
				content[k] = acp.NewElicitationContentValueInteger(v)
			case float64:
				content[k] = acp.NewElicitationContentValueNumber(v)
			case bool:
				content[k] = acp.NewElicitationContentValueBoolean(v)
			case []string:
				content[k] = acp.NewElicitationContentValueStringArray(v...)
			}
		}
		return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "accept", Content: content}}, nil
	case ahptypes.ChatInputResponseKindDecline:
		return elicitDecline, nil
	}
	return elicitCancel, nil
}

// formOf translates a form schema into questions, sorted by property name
// because the ACP SDK decodes properties into a map.
func formOf(f *acp.CreateElicitationForm) (*host.InputForm, error) {
	form := &host.InputForm{Message: f.Message}
	if t := f.RequestedSchema.Title; t != nil && *t != "" && form.Message == "" {
		form.Message = *t
	}
	required := map[string]bool{}
	for _, r := range f.RequestedSchema.Required {
		required[r] = true
	}
	names := make([]string, 0, len(f.RequestedSchema.Properties))
	for name := range f.RequestedSchema.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		q, err := questionOf(name, f.RequestedSchema.Properties[name])
		if err != nil {
			return nil, err
		}
		q.Required = required[name]
		form.Questions = append(form.Questions, q)
	}
	return form, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func questionOf(name string, p acp.ElicitationPropertySchema) (host.InputQuestion, error) {
	q := host.InputQuestion{ID: name}
	switch {
	case p.String != nil:
		s := p.String
		q.Title, q.Message = deref(s.Title), deref(s.Description)
		switch {
		case len(s.OneOf) > 0:
			q.Kind = ahptypes.ChatInputQuestionKindSingleSelect
			for _, o := range s.OneOf {
				q.Options = append(q.Options, ahptypes.ChatInputOption{Id: o.Const, Label: o.Title, Description: o.Description})
			}
		case len(s.Enum) > 0:
			q.Kind = ahptypes.ChatInputQuestionKindSingleSelect
			for _, v := range s.Enum {
				q.Options = append(q.Options, ahptypes.ChatInputOption{Id: v, Label: v})
			}
		default:
			q.Kind = ahptypes.ChatInputQuestionKindText
			q.MinLength, q.MaxLength, q.DefaultText = s.MinLength, s.MaxLength, s.Default
			if s.Format != nil {
				q.Format = string(*s.Format)
			}
		}
		if q.Kind == ahptypes.ChatInputQuestionKindSingleSelect && s.Default != nil {
			for i := range q.Options {
				if q.Options[i].Id == *s.Default {
					recommended := true
					q.Options[i].Recommended = &recommended
				}
			}
		}
	case p.Number != nil:
		n := p.Number
		q.Kind = ahptypes.ChatInputQuestionKindNumber
		q.Title, q.Message = deref(n.Title), deref(n.Description)
		q.Min, q.Max, q.DefaultNumber = n.Minimum, n.Maximum, n.Default
	case p.Integer != nil:
		n := p.Integer
		q.Kind = ahptypes.ChatInputQuestionKindInteger
		q.Title, q.Message = deref(n.Title), deref(n.Description)
		q.Min, q.Max, q.DefaultNumber = float(n.Minimum), float(n.Maximum), float(n.Default)
	case p.Boolean != nil:
		q.Kind = ahptypes.ChatInputQuestionKindBoolean
		q.Title, q.Message, q.DefaultBool = deref(p.Boolean.Title), deref(p.Boolean.Description), p.Boolean.Default
	case p.Array != nil:
		a := p.Array
		q.Kind = ahptypes.ChatInputQuestionKindMultiSelect
		q.Title, q.Message = deref(a.Title), deref(a.Description)
		q.MinItems, q.MaxItems = a.MinItems, a.MaxItems
		switch {
		case a.Items.String != nil:
			for _, v := range a.Items.String.Enum {
				q.Options = append(q.Options, ahptypes.ChatInputOption{Id: v, Label: v})
			}
		case a.Items.Titled != nil:
			for _, o := range a.Items.Titled.AnyOf {
				q.Options = append(q.Options, ahptypes.ChatInputOption{Id: o.Const, Label: o.Title, Description: o.Description})
			}
		default:
			return q, fmt.Errorf("property %s has items sbx-ahp cannot show", name)
		}
	default:
		return q, fmt.Errorf("property %s has a type sbx-ahp cannot show", name)
	}
	return q, nil
}

func float(n *int64) *float64 {
	if n == nil {
		return nil
	}
	f := float64(*n)
	return &f
}

func (b *bridge) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	b.a.log.Debug("Ignored elicitation/complete")
	return nil
}

func (b *bridge) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsReadTextFile)
}

func (b *bridge) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsWriteTextFile)
}

func (b *bridge) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalCreate)
}

func (b *bridge) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalKill)
}

func (b *bridge) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalOutput)
}

func (b *bridge) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalRelease)
}

func (b *bridge) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalWaitForExit)
}
