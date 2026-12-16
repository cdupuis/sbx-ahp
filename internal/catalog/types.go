package catalog

import (
	"strings"

	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

// SandboxID is a backend-qualified sandbox id, "local:<id>" or "cloud:<id>".
// It is also the AHP provider id.
type SandboxID string

// NewSandboxID qualifies a backend's own sandbox id.
func NewSandboxID(backend, id string) SandboxID { return SandboxID(backend + ":" + id) }

// Backend returns "local" or "cloud".
func (id SandboxID) Backend() string {
	b, _, _ := strings.Cut(string(id), ":")
	return b
}

// Raw returns the id the backend itself uses.
func (id SandboxID) Raw() string {
	_, raw, _ := strings.Cut(string(id), ":")
	return raw
}

type Sandbox struct {
	ID         SandboxID
	Name       string
	Status     sbx.Status
	KitDigests string // sorted digests joined with ","; a change triggers rediscovery
	Agent      AgentState
}

// AgentState is a closed sum type. Exactly one variant holds.
type AgentState interface{ agentState() }

type Discovering struct{}

type Ready struct{ Launch Launch }

// Unavailable is shown by `sbx-ahp list` and logged; it never reaches clients.
type Unavailable struct{ Reason string }

// Asleep is a stopped sandbox whose kits look like they declare an ACP
// agent. Agent and Kit are guessed from kit names; waking the sandbox runs
// discovery and replaces the guess.
type Asleep struct {
	Agent string // short agent name, such as "claude"
	Kit   string
}

func (Asleep) agentState()      {}
func (Discovering) agentState() {}
func (Ready) agentState()       {}
func (Unavailable) agentState() {}

type Launch struct {
	Agent      string            // normalized agent name, e.g. "com.docker.kit/claude"
	Kit        string            // kit stem that declared it
	Argv       []string          // complete command line
	Env        map[string]string // from acp@1 config.env; never logged
	DefaultCwd string            // working directory reported by discovery
}

// ShortName is the agent name without its namespace.
func (l Launch) ShortName() string {
	if i := strings.LastIndex(l.Agent, "/"); i >= 0 {
		return l.Agent[i+1:]
	}
	return l.Agent
}
