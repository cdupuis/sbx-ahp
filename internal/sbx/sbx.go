// Package sbx is the only package that imports the Docker Sandboxes SDK. Its
// exported API carries no SDK type, so the rest of the gateway can be tested
// with a small fake.
package sbx

import (
	"context"
	"errors"
	"io"
	"iter"
)

// Status is a sandbox status as the API reports it.
type Status string

const (
	StatusRunning Status = "running"
	StatusStopped Status = "stopped"
)

type SandboxInfo struct {
	ID, Name   string
	Status     Status
	KitDigests []string // sorted, without empty ones
	Kits       []KitInfo
}

// KitInfo is one kit a sandbox was created with.
type KitInfo struct {
	Name string // from the kit's descriptor, when known
	Ref  string
	Kind string // "workload" or "mixin"
}

type ProcessSpec struct {
	Argv       []string
	Env        map[string]string // nil sends no env
	WorkingDir string            // "" sends none
	PTY        *TermSize         // nil: no PTY
	Label      string            // short ASCII
}

type Signal string

const (
	SignalTerm Signal = "term"
	SignalHup  Signal = "hup"
	SignalKill Signal = "kill"
)

type TermSize struct{ Rows, Cols int }

type Chunk struct {
	Stream string // "stdout", "stderr" or "pty"
	Data   []byte
}

type Exit struct {
	Code   int
	Reason string
}

// Client is one backend's sandboxes: the local daemon or the cloud API.
type Client interface {
	// Backend is "local" or "cloud".
	Backend() string
	// Features returns which actions the deployment serves.
	Features(ctx context.Context) (served map[string]bool, err error)
	List(ctx context.Context) ([]SandboxInfo, error)
	Exec(ctx context.Context, id string, argv []string) (stdout []byte, exitCode int, incomplete bool, err error)
	// Start starts a process tagged with this backend's process tag.
	Start(ctx context.Context, id string, spec ProcessSpec) (Process, error)
	// TaggedRunning lists the running processes that carry the process tag.
	TaggedRunning(ctx context.Context, id string) ([]Process, error)
	// RenewTimeout resets a sandbox's deadline to now plus seconds.
	RenewTimeout(ctx context.Context, id string, seconds int) error
	// StartSandbox starts a stopped sandbox and waits until it runs.
	StartSandbox(ctx context.Context, id string) error
}

type Process interface {
	ID() string
	Signal(ctx context.Context, sig Signal) error
	Attach(ctx context.Context) (Attachment, error)
}

type Attachment interface {
	Stdin() io.WriteCloser
	Streams() (stdout, stderr io.Reader) // no PTY
	Chunks() iter.Seq2[Chunk, error]     // PTY
	Resize(TermSize) error
	Wait() (Exit, error) // only after the output has ended
	Close() error
}

// ErrSandboxNotRunning and ErrOutputLost wrap the SDK's errors of those names.
var (
	ErrSandboxNotRunning = errors.New("sandbox is not running")
	ErrOutputLost        = errors.New("process output was lost")
)

// ErrNoLongRunningProcesses means the sandbox's backend, such as Docker
// Next, cannot keep a process running past the request that starts it.
var ErrNoLongRunningProcesses = errors.New("the sandbox's backend cannot keep a process running")

// ErrAPINotServed means the deployment answered 404 for its features: the
// local daemon's public API is turned off.
var ErrAPINotServed = errors.New("the public API is not served")
