package terminal

import (
	"context"
	"fmt"
	"io"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

type recorder struct {
	mu     sync.Mutex
	data   string
	exited chan *int
}

func (r *recorder) TerminalData(_, data string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data += data
}

func (r *recorder) TerminalExited(_ string, code *int) { r.exited <- code }

type lostAttachment struct{}

func (lostAttachment) Stdin() io.WriteCloser           { return nopWriter{} }
func (lostAttachment) Streams() (io.Reader, io.Reader) { return nil, nil }
func (lostAttachment) Resize(sbx.TermSize) error       { return nil }
func (lostAttachment) Wait() (sbx.Exit, error)         { return sbx.Exit{}, sbx.ErrOutputLost }
func (lostAttachment) Close() error                    { return nil }
func (lostAttachment) Chunks() iter.Seq2[sbx.Chunk, error] {
	return func(yield func(sbx.Chunk, error) bool) {
		if yield(sbx.Chunk{Stream: "pty", Data: []byte("before ")}, nil) {
			yield(sbx.Chunk{}, fmt.Errorf("%w: gap", sbx.ErrOutputLost))
		}
	}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriter) Close() error                { return nil }

type fakeProcess struct {
	mu      sync.Mutex
	signals []sbx.Signal
}

func (p *fakeProcess) ID() string { return "p1" }
func (p *fakeProcess) Signal(_ context.Context, sig sbx.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.signals = append(p.signals, sig)
	return nil
}
func (p *fakeProcess) Attach(context.Context) (sbx.Attachment, error) { return lostAttachment{}, nil }

type fakeClient struct{ proc *fakeProcess }

func (c fakeClient) Backend() string                                              { return "local" }
func (c fakeClient) Features(context.Context) (map[string]bool, error)            { return nil, nil }
func (c fakeClient) List(context.Context) ([]sbx.SandboxInfo, error)              { return nil, nil }
func (c fakeClient) TaggedRunning(context.Context, string) ([]sbx.Process, error) { return nil, nil }
func (c fakeClient) RenewTimeout(context.Context, string, int) error              { return nil }
func (c fakeClient) StartSandbox(context.Context, string) error                   { return nil }
func (c fakeClient) Exec(context.Context, string, []string) ([]byte, int, bool, error) {
	return nil, 0, false, nil
}
func (c fakeClient) Start(context.Context, string, sbx.ProcessSpec) (sbx.Process, error) {
	return c.proc, nil
}

func TestOutputLost(t *testing.T) {
	rec := &recorder{exited: make(chan *int, 1)}
	proc := &fakeProcess{}
	s := &Starter{Host: rec, Clients: map[string]sbx.Client{"local": fakeClient{proc}}}
	if _, err := s.StartTerminal(context.Background(), host.TerminalStart{URI: "ahp-terminal:/x", Sandbox: catalog.NewSandboxID("local", "s"), Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-rec.exited:
		if code != nil {
			t.Fatalf("exit code %d after lost output", *code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit")
	}
	rec.mu.Lock()
	data := rec.data
	rec.mu.Unlock()
	if data != "before "+lostOutput {
		t.Fatalf("data %q", data)
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if len(proc.signals) != 1 || proc.signals[0] != sbx.SignalKill {
		t.Fatalf("signals %v", proc.signals)
	}
}
