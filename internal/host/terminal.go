package host

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
)

const (
	terminalContentKeep = 256 << 10
	terminalCutWindow   = 4 << 10
)

// terminalURIPattern accepts the client-chosen terminal URI: ahp-terminal:/
// as the spec names it, or another *-terminal scheme such as VS Code's
// agenthost-terminal:/.
var terminalURIPattern = regexp.MustCompile(`^[a-z][a-z0-9.+-]*-terminal:/[A-Za-z0-9._-]{1,128}$`)

// TerminalStart is what a TerminalStarter needs to start a shell.
type TerminalStart struct {
	URI        string
	Sandbox    catalog.SandboxID
	WorkingDir string // "" leaves the sandbox default
	Cols, Rows int
}

// TerminalStarter starts shells. StartTerminal may block; the host calls it
// off its goroutine. The terminal reports output and exit through the host's
// Terminal methods.
type TerminalStarter interface {
	StartTerminal(ctx context.Context, start TerminalStart) (TerminalPort, error)
}

// TerminalPort carries the host's requests to one shell. Every method is
// called on the host goroutine and must not block.
type TerminalPort interface {
	CanAccept() bool
	Input(data string)
	Resize(cols, rows int)
	// Dispose hangs up the shell, kills it if it outlives a grace period,
	// and releases its attachment.
	Dispose()
}

type terminal struct {
	uri     string
	sandbox catalog.SandboxID
	port    TerminalPort
	state   *ahptypes.TerminalState
	running bool
}

func (h *Host) runningTerminalsOn(id catalog.SandboxID) int {
	n := 0
	for _, t := range h.terminals {
		if t.sandbox == id && t.running {
			n++
		}
	}
	return n
}

func (h *Host) createTerminal(r *request, p ahptypes.CreateTerminalParams) *rpcErr {
	if !terminalURIPattern.MatchString(p.Channel) {
		return invalidParams("channel must be ahp-terminal:/<id> with 1 to 128 characters from [A-Za-z0-9._-]")
	}
	if _, exists := h.channels[p.Channel]; exists || h.pendingTerminals[p.Channel] {
		return &rpcErr{code: ahptypes.ErrorCodeAlreadyExists, message: "terminal " + p.Channel + " already exists"}
	}
	var sb *catalog.Sandbox
	workingDir := ""
	if sc, isSession := p.Claim.Value.(*ahptypes.TerminalSessionClaim); isSession {
		s := h.sessions[sc.Session]
		if s == nil {
			return invalidParams("no session %s", sc.Session)
		}
		named, ok := h.sandboxes[s.sandbox]
		if !ok {
			return invalidParams("the session's sandbox is not exposed")
		}
		sb = named
		if p.Cwd != nil && strings.HasPrefix(*p.Cwd, sandboxPrefix) {
			cwdSandbox, path, err := h.parseSandboxURI(*p.Cwd)
			if err != nil {
				return err.(*rpcErr)
			}
			if cwdSandbox.ID != sb.ID {
				return invalidParams("cwd names sandbox %s, not the session's sandbox %s", cwdSandbox.Name, sb.Name)
			}
			workingDir = path
		}
	} else if p.Cwd != nil && strings.HasPrefix(*p.Cwd, sandboxPrefix) && strings.TrimPrefix(*p.Cwd, sandboxPrefix) != "" {
		named, path, err := h.parseSandboxURI(*p.Cwd)
		if err != nil {
			return err.(*rpcErr)
		}
		sb, workingDir = named, path
	} else if len(h.exposed) == 1 {
		sb = h.exposed[0]
	} else {
		return invalidParams("name a sandbox: set cwd to file:///sandboxes/<sandbox>/")
	}
	if n := h.runningTerminalsOn(sb.ID) + h.pendingTerminalsOn[sb.ID]; n >= h.opts.MaxTerminalsPerSandbox {
		return &rpcErr{code: ahptypes.ErrorCodePermissionDenied,
			message: fmt.Sprintf("sandbox %s has reached its limit of %d terminals", sb.Name, h.opts.MaxTerminalsPerSandbox)}
	}
	cols, rows := int64(80), int64(24)
	if p.Cols != nil {
		cols = *p.Cols
	}
	if p.Rows != nil {
		rows = *p.Rows
	}
	if cols < 1 || cols > 1000 || rows < 1 || rows > 1000 {
		return invalidParams("cols and rows must be from 1 to 1000")
	}
	if h.opts.Terminals == nil {
		return &rpcErr{code: ahptypes.ErrorCodeInternalError, message: "could not start a shell: terminals are not available"}
	}

	start := TerminalStart{URI: p.Channel, Sandbox: sb.ID, WorkingDir: workingDir, Cols: int(cols), Rows: int(rows)}
	title := sb.Name + " shell"
	if p.Name != nil && *p.Name != "" {
		title = *p.Name
	}
	h.pendingTerminals[p.Channel] = true
	h.pendingTerminalsOn[sb.ID]++
	wake := h.awaken(sb)
	go func() {
		var port TerminalPort
		err := wake(context.Background())
		if err == nil {
			port, err = h.opts.Terminals.StartTerminal(context.Background(), start)
		}
		h.do(func() {
			delete(h.pendingTerminals, start.URI)
			h.pendingTerminalsOn[start.Sandbox]--
			if err == nil {
				if _, still := h.sandboxes[start.Sandbox]; !still {
					port.Dispose()
					err = fmt.Errorf("the sandbox stopped")
				}
			}
			if err != nil {
				h.log.Warn("Could not start a shell", "sandbox_id", string(start.Sandbox), "error", err)
				r.fail(&rpcErr{code: ahptypes.ErrorCodeInternalError, message: "could not start a shell: " + err.Error()})
				return
			}
			isPty := true
			state := &ahptypes.TerminalState{
				Title: title, Cols: &cols, Rows: &rows, Content: []ahptypes.TerminalContentPart{},
				Lifecycle: ahptypes.TerminalLifecycleState{Value: &ahptypes.TerminalRunningLifecycleState{Status: ahptypes.TerminalLifecycleStatusRunning}},
				Claim:     p.Claim, IsPty: &isPty,
			}
			if p.Cwd != nil && strings.HasPrefix(*p.Cwd, sandboxPrefix) {
				cwd := *p.Cwd
				state.Cwd = &cwd
			}
			t := &terminal{uri: start.URI, sandbox: start.Sandbox, port: port, state: state, running: true}
			h.terminals[t.uri] = t
			h.touch(t.sandbox)
			h.channels[t.uri] = &channel{uri: t.uri, kind: kindTerminal, terminal: state, subs: map[*Conn]struct{}{}}
			h.log.Info("Terminal started", "terminal", t.uri, "sandbox_id", string(t.sandbox))
			r.ok(nil)
			h.publishTerminals()
		})
	}()
	return nil
}

func (h *Host) publishTerminals() {
	list := []ahptypes.TerminalInfo{}
	for _, uri := range sortedKeys(h.terminals) {
		t := h.terminals[uri]
		list = append(list, ahptypes.TerminalInfo{Resource: t.uri, Title: t.state.Title, Claim: t.state.Claim, Lifecycle: t.state.Lifecycle})
	}
	h.dispatch(ahptypes.RootResourceURI, ahptypes.StateAction{Value: &ahptypes.RootTerminalsChangedAction{
		Type: ahptypes.ActionTypeRootTerminalsChanged, Terminals: list,
	}})
}

func (h *Host) disposeTerminal(uri string) *rpcErr {
	t := h.terminals[uri]
	if t == nil {
		return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: "no terminal " + uri}
	}
	t.port.Dispose()
	delete(h.terminals, uri)
	h.removeChannel(uri)
	h.log.Info("Terminal disposed", "terminal", uri)
	h.publishTerminals()
	return nil
}

// endTerminal ends a terminal whose sandbox went away.
func (h *Host) endTerminal(t *terminal) {
	if t.running {
		h.markExited(t, nil)
	}
	t.port.Dispose()
	delete(h.terminals, t.uri)
	h.removeChannel(t.uri)
	h.publishTerminals()
}

func (h *Host) markExited(t *terminal, code *int) {
	t.running = false
	a := &ahptypes.TerminalExitedAction{Type: ahptypes.ActionTypeTerminalExited}
	if code != nil {
		c := int64(*code)
		a.ExitCode = &c
	}
	h.dispatch(t.uri, ahptypes.StateAction{Value: a})
}

func (h *Host) terminalPrecondition(ch *channel, a ahptypes.StateAction) string {
	t := h.terminals[ch.uri]
	if t == nil || !t.running {
		return "the terminal has exited"
	}
	switch a := a.Value.(type) {
	case *ahptypes.TerminalInputAction:
		if !t.port.CanAccept() {
			return "terminal input is backed up"
		}
	case *ahptypes.TerminalResizedAction:
		if a.Cols < 1 || a.Cols > 1000 || a.Rows < 1 || a.Rows > 1000 {
			return "size out of range"
		}
		if !t.port.CanAccept() {
			return "terminal input is backed up"
		}
	}
	return ""
}

func (h *Host) terminalEffect(ch *channel, a ahptypes.StateAction) {
	t := h.terminals[ch.uri]
	switch a := a.Value.(type) {
	case *ahptypes.TerminalInputAction:
		t.port.Input(a.Data)
	case *ahptypes.TerminalResizedAction:
		t.port.Resize(int(a.Cols), int(a.Rows))
	}
}

// TerminalData records output from a shell.
func (h *Host) TerminalData(uri, data string) {
	h.do(func() {
		t := h.terminals[uri]
		if t == nil {
			return
		}
		h.dispatch(uri, ahptypes.StateAction{Value: &ahptypes.TerminalDataAction{Type: ahptypes.ActionTypeTerminalData, Data: data}})
		trimTerminalContent(t.state)
	})
}

// TerminalExited records that a shell ended; code is nil when unknown.
func (h *Host) TerminalExited(uri string, code *int) {
	h.do(func() {
		t := h.terminals[uri]
		if t == nil || !t.running {
			return
		}
		h.log.Info("Terminal exited", "terminal", uri, "exit_code", code)
		h.markExited(t, code)
		h.publishTerminals()
	})
}

// trimTerminalContent keeps the last terminalContentKeep bytes of output,
// cut just after a line feed near the start when there is one.
func trimTerminalContent(st *ahptypes.TerminalState) {
	var all strings.Builder
	total := 0
	for _, p := range st.Content {
		if u, ok := p.Value.(*ahptypes.TerminalUnclassifiedPart); ok {
			total += len(u.Value)
		}
	}
	if total <= terminalContentKeep {
		return
	}
	for _, p := range st.Content {
		if u, ok := p.Value.(*ahptypes.TerminalUnclassifiedPart); ok {
			all.WriteString(u.Value)
		}
	}
	s := all.String()
	keep := s[len(s)-terminalContentKeep:]
	window := keep[:min(terminalCutWindow, len(keep))]
	if i := strings.IndexByte(window, '\n'); i >= 0 {
		keep = keep[i+1:]
	}
	for len(keep) > 0 && !utf8.RuneStart(keep[0]) {
		keep = keep[1:]
	}
	st.Content = []ahptypes.TerminalContentPart{{Value: &ahptypes.TerminalUnclassifiedPart{Type: "unclassified", Value: keep}}}
}
