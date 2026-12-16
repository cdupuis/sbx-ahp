// Package fakeacp is a scripted ACP agent. It acts on the first word of each
// prompt; see Run.
package fakeacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// Config scripts the agent's setup.
type Config struct {
	SessionID      string        // returned by session/new; "" picks "fake-session"
	FailInitialize bool          // initialize answers an error
	AuthRequired   bool          // session/new answers ACP error -32000
	InitDelay      time.Duration // wait before answering initialize
	Getenv         func(string) string
	// Report, when set, receives every message the agent sends, every
	// permission outcome as it arrives, and "cancel received".
	Report func(string)
	// HoldCancel, when set, delays the end of a cancelled "slow" turn until
	// it is closed.
	HoldCancel chan struct{}
}

type agent struct {
	cfg  Config
	conn *acp.AgentSideConnection
	out  *lockedWriter

	done <-chan struct{} // closed when the process is told to stop; nil blocks forever

	mu        sync.Mutex
	cancelled chan struct{}
	toolSeq   int
	exitCode  chan int
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Run serves ACP on in and out until the client disconnects, done closes, or
// a "crash" prompt exits. It returns the exit code.
func Run(cfg Config, in io.Reader, out io.Writer, done <-chan struct{}) int {
	if cfg.SessionID == "" {
		cfg.SessionID = "fake-session"
	}
	if cfg.Getenv == nil {
		cfg.Getenv = func(string) string { return "" }
	}
	if cfg.Report == nil {
		cfg.Report = func(string) {}
	}
	a := &agent{cfg: cfg, out: &lockedWriter{w: out}, exitCode: make(chan int, 1), done: done}
	gate := make(chan struct{})
	a.conn = acp.NewAgentSideConnection(a, a.out, gatedReader{in, gate})
	a.conn.SetLogger(slog.New(slog.DiscardHandler))
	close(gate)
	select {
	case <-a.conn.Done():
		return 0
	case code := <-a.exitCode:
		return code
	case <-done:
		return 143
	}
}

func (a *agent) Initialize(ctx context.Context, p acp.InitializeRequest) (acp.InitializeResponse, error) {
	if a.cfg.InitDelay > 0 {
		select {
		case <-time.After(a.cfg.InitDelay):
		case <-ctx.Done():
		}
	}
	if a.cfg.FailInitialize {
		return acp.InitializeResponse{}, acp.NewInternalError("initialize failed on purpose")
	}
	return acp.InitializeResponse{ProtocolVersion: 1, AuthMethods: []acp.AuthMethod{}}, nil
}

func (a *agent) NewSession(ctx context.Context, p acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	if a.cfg.AuthRequired {
		return acp.NewSessionResponse{}, acp.NewRequestError(-32000, "Authentication required", nil)
	}
	return acp.NewSessionResponse{SessionId: acp.SessionId(a.cfg.SessionID)}, nil
}

func (a *agent) Cancel(ctx context.Context, p acp.CancelNotification) error {
	a.cfg.Report("cancel received")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancelled != nil {
		select {
		case <-a.cancelled:
		default:
			close(a.cancelled)
		}
	}
	return nil
}

func (a *agent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}
func (a *agent) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}
func (a *agent) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}
func (a *agent) DeleteSession(context.Context, acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	return acp.DeleteSessionResponse{}, nil
}
func (a *agent) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}
func (a *agent) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionResume)
}
func (a *agent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (a *agent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}

func (a *agent) update(ctx context.Context, sid string, u acp.SessionUpdate) {
	_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: acp.SessionId(sid), Update: u})
}

func (a *agent) say(ctx context.Context, sid, text string) {
	a.cfg.Report(text)
	a.update(ctx, sid, acp.UpdateAgentMessageText(text))
}

func (a *agent) toolID() acp.ToolCallId {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.toolSeq++
	return acp.ToolCallId(fmt.Sprintf("tool-%d", a.toolSeq))
}

func (a *agent) isCancelled(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

var permissionOptions = []acp.PermissionOption{
	{OptionId: "allow-once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
	{OptionId: "allow-always", Name: "Allow always", Kind: acp.PermissionOptionKindAllowAlways},
	{OptionId: "reject-once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
}

func (a *agent) askPermission(ctx context.Context, sid string, id acp.ToolCallId, rawInput json.RawMessage) string {
	tc := acp.ToolCallUpdate{ToolCallId: id, Title: acp.PatchSet("Run a command")}
	if rawInput != nil {
		tc.RawInput = acp.PatchSet(rawInput)
	}
	res, err := a.conn.RequestPermission(ctx, acp.RequestPermissionRequest{SessionId: acp.SessionId(sid), ToolCall: tc, Options: permissionOptions})
	outcome := "cancelled"
	switch {
	case err != nil && ctx.Err() == nil:
		outcome = "error"
	case res.Outcome.Selected != nil:
		outcome = string(res.Outcome.Selected.OptionId)
	}
	a.cfg.Report("permission " + outcome)
	return outcome
}

func (a *agent) Prompt(ctx context.Context, p acp.PromptRequest) (acp.PromptResponse, error) {
	sid := string(p.SessionId)
	text := ""
	for _, b := range p.Prompt {
		if b.Text != nil {
			text += b.Text.Text
		}
	}
	word, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	cancelled := make(chan struct{})
	a.mu.Lock()
	a.cancelled = cancelled
	a.mu.Unlock()
	end := func() (acp.PromptResponse, error) { return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil }
	stop := func(r acp.StopReason) (acp.PromptResponse, error) { return acp.PromptResponse{StopReason: r}, nil }

	switch word {
	case "echo":
		half := len(rest) / 2
		a.say(ctx, sid, rest[:half])
		a.say(ctx, sid, rest[half:])
		return end()
	case "think":
		a.update(ctx, sid, acp.UpdateAgentThoughtText("thinking"))
		a.say(ctx, sid, "thought")
		return end()
	case "tool":
		id := a.toolID()
		a.update(ctx, sid, acp.StartToolCall(id, "List files", acp.WithStartKind(acp.ToolKindExecute),
			acp.WithStartStatus(acp.ToolCallStatusInProgress), acp.WithStartRawInput(map[string]string{"command": "ls"})))
		a.update(ctx, sid, acp.UpdateToolCall(id, acp.WithUpdateStatus(acp.ToolCallStatusCompleted),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("a.txt"))})))
		return end()
	case "failtool":
		id := a.toolID()
		a.update(ctx, sid, acp.StartToolCall(id, "Break", acp.WithStartStatus(acp.ToolCallStatusInProgress)))
		a.update(ctx, sid, acp.UpdateToolCall(id, acp.WithUpdateStatus(acp.ToolCallStatusFailed)))
		return end()
	case "bigtool":
		id := a.toolID()
		a.update(ctx, sid, acp.StartToolCall(id, "Big output", acp.WithStartStatus(acp.ToolCallStatusInProgress)))
		a.update(ctx, sid, acp.UpdateToolCall(id, acp.WithUpdateStatus(acp.ToolCallStatusCompleted),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(strings.Repeat("x", 100<<10)))})))
		return end()
	case "permission":
		id := a.toolID()
		a.update(ctx, sid, acp.StartToolCall(id, "Run a command", acp.WithStartStatus(acp.ToolCallStatusPending)))
		outcome := a.askPermission(ctx, sid, id, nil)
		a.say(ctx, sid, outcome)
		if outcome == "cancelled" {
			return stop(acp.StopReasonCancelled)
		}
		return end()
	case "bigpermission":
		raw, _ := json.Marshal(map[string]string{"data": strings.Repeat("y", 2<<20)})
		outcome := a.askPermission(ctx, sid, a.toolID(), raw)
		a.say(ctx, sid, outcome)
		if outcome == "cancelled" {
			return stop(acp.StopReasonCancelled)
		}
		return end()
	case "manyperms":
		outcomes := make([]string, 9)
		var wg sync.WaitGroup
		for i := range outcomes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outcomes[i] = a.askPermission(ctx, sid, a.toolID(), nil)
			}()
		}
		wg.Wait()
		sort.Strings(outcomes)
		a.say(ctx, sid, strings.Join(outcomes, ","))
		return end()
	case "slow":
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-cancelled:
			case <-ctx.Done():
			case <-t.C:
				a.say(ctx, sid, ".")
				continue
			}
			if a.cfg.HoldCancel != nil {
				<-a.cfg.HoldCancel
			}
			return stop(acp.StopReasonCancelled)
		}
	case "flood":
		chunk := strings.Repeat("z", 64<<10)
		for !a.isCancelled(cancelled) && ctx.Err() == nil {
			a.say(ctx, sid, chunk)
		}
		return stop(acp.StopReasonCancelled)
	case "hang":
		<-a.done
		return stop(acp.StopReasonCancelled)
	case "crash":
		a.say(ctx, sid, "about to crash")
		a.exitCode <- 3
		<-ctx.Done()
		return stop(acp.StopReasonCancelled)
	case "fs":
		_, err := a.conn.ReadTextFile(ctx, acp.ReadTextFileRequest{SessionId: acp.SessionId(sid), Path: "/etc/hostname"})
		var rerr *acp.RequestError
		if errors.As(err, &rerr) {
			a.say(ctx, sid, fmt.Sprintf("fs error %d", rerr.Code))
		} else {
			a.say(ctx, sid, fmt.Sprintf("fs returned %v", err))
		}
		return end()
	case "refusal":
		a.say(ctx, sid, "no")
		return stop(acp.StopReasonRefusal)
	case "maxtokens":
		a.say(ctx, sid, "long")
		return stop(acp.StopReasonMaxTokens)
	case "plan":
		a.update(ctx, sid, acp.UpdatePlan(
			acp.PlanEntry{Content: "first", Status: acp.PlanEntryStatusPending, Priority: acp.PlanEntryPriorityMedium},
			acp.PlanEntry{Content: "second", Status: acp.PlanEntryStatusPending, Priority: acp.PlanEntryPriorityMedium}))
		a.update(ctx, sid, acp.UpdatePlan(
			acp.PlanEntry{Content: "first", Status: acp.PlanEntryStatusCompleted, Priority: acp.PlanEntryPriorityMedium},
			acp.PlanEntry{Content: "second", Status: acp.PlanEntryStatusPending, Priority: acp.PlanEntryPriorityMedium}))
		a.say(ctx, sid, "planned")
		return end()
	case "image":
		a.update(ctx, sid, acp.UpdateAgentMessage(acp.ImageBlock("aGk=", "image/png")))
		return end()
	case "env":
		path := "unset"
		if a.cfg.Getenv("PATH") != "" {
			path = "set"
		}
		a.say(ctx, sid, fmt.Sprintf("PATH %s, SBX_AHP_E2E=%s", path, a.cfg.Getenv("SBX_AHP_E2E")))
		return end()
	case "title":
		a.update(ctx, sid, acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{Title: acp.PatchSet(rest)}})
		return end()
	case "garbage":
		for _, line := range []string{"not json " + rest, `{"jsonrpc":"2.0","result":"` + rest + `"}`, `{"jsonrpc":"2.0","method":"` + rest + `"}`} {
			_, _ = a.out.Write([]byte(line + "\n"))
		}
		a.say(ctx, sid, "garbage sent")
		return end()
	case "foreign":
		a.update(ctx, rest, acp.UpdateAgentMessageText("from a foreign session"))
		id := a.toolID()
		outcome := a.askPermission(ctx, rest, id, nil)
		a.say(ctx, sid, "foreign permission: "+outcome)
		return end()
	case "ask":
		res, err := a.conn.CreateElicitation(ctx, askForm(sid))
		if err != nil && ctx.Err() != nil {
			a.cfg.Report("cancel")
			return stop(acp.StopReasonCancelled)
		}
		a.say(ctx, sid, describeElicitation(res, err))
		if a.isCancelled(cancelled) {
			return stop(acp.StopReasonCancelled)
		}
		return end()
	case "askurl":
		res, err := a.conn.CreateElicitation(ctx, acp.CreateElicitationRequest{Url: &acp.CreateElicitationUrl{
			ElicitationId: "url-1", Message: "Open this", Url: "https://example.com/login",
			Session: &acp.ElicitationSessionScope{SessionId: acp.SessionId(sid)},
		}})
		a.say(ctx, sid, describeElicitation(res, err))
		return end()
	}
	a.say(ctx, sid, "unknown prompt")
	return end()
}

func askForm(sid string) acp.CreateElicitationRequest {
	maxLen := int64(20)
	minCount, maxCount := int64(1), int64(10)
	maxTags := int64(2)
	return acp.CreateElicitationRequest{Form: &acp.CreateElicitationForm{
		Message: "Tell me more",
		Session: &acp.ElicitationSessionScope{SessionId: acp.SessionId(sid)},
		RequestedSchema: acp.ElicitationSchema{
			Type:     acp.ElicitationSchemaTypeObject,
			Required: []string{"name", "color"},
			Properties: map[string]acp.ElicitationPropertySchema{
				"name":  {String: &acp.ElicitationPropertySchemaString{Type: "string", Title: acp.Ptr("Name"), MaxLength: &maxLen}},
				"count": {Integer: &acp.ElicitationPropertySchemaInteger{Type: "integer", Minimum: &minCount, Maximum: &maxCount}},
				"ok":    {Boolean: &acp.ElicitationPropertySchemaBoolean{Type: "boolean"}},
				"color": {String: &acp.ElicitationPropertySchemaString{Type: "string", OneOf: []acp.EnumOption{
					{Const: "red", Title: "Red"}, {Const: "blue", Title: "Blue"},
				}}},
				"tags": {Array: &acp.ElicitationPropertySchemaArray{Type: "array", MaxItems: &maxTags,
					Items: acp.MultiSelectItems{String: &acp.MultiSelectItemsString{Type: "string", Enum: []string{"a", "b", "c"}}}}},
			},
		},
	}}
}

func describeElicitation(res acp.CreateElicitationResponse, err error) string {
	switch {
	case err != nil:
		return "elicitation error"
	case res.Accept != nil:
		b, _ := json.Marshal(res.Accept.Content)
		return "accept " + string(b)
	case res.Decline != nil:
		return "decline"
	case res.Cancel != nil:
		return "cancel"
	}
	return "elicitation unknown"
}

// gatedReader holds reads until the connection is built: the ACP SDK starts
// reading inside its constructor.
type gatedReader struct {
	r    io.Reader
	gate chan struct{}
}

func (g gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	return g.r.Read(p)
}
