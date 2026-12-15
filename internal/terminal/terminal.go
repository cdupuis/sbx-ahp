// Package terminal runs AHP terminals: one login shell on a pseudo-terminal
// in a sandbox per terminal.
package terminal

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

const (
	shellScript   = "if command -v bash >/dev/null 2>&1; then exec bash -l; else exec sh -l; fi"
	callTimeout   = 30 * time.Second
	signalTimeout = 10 * time.Second
	disposeGrace  = 2 * time.Second
	shutdownGrace = 5 * time.Second
	batchEvery    = 30 * time.Millisecond
	queueSize     = 256
	lostOutput    = "\r\n[sbx-ahp: output lost]\r\n"
)

// Host is what a terminal reports to.
type Host interface {
	TerminalData(uri, data string)
	TerminalExited(uri string, code *int)
}

// Starter starts terminals. Set Host before the first terminal.
type Starter struct {
	Host    Host
	Clients map[string]sbx.Client // by backend
	Logger  *slog.Logger

	mu    sync.Mutex
	terms map[*term]struct{}
}

// StartTerminal implements host.TerminalStarter.
func (s *Starter) StartTerminal(ctx context.Context, start host.TerminalStart) (host.TerminalPort, error) {
	if s.Logger == nil {
		s.Logger = slog.New(slog.DiscardHandler)
	}
	client := s.Clients[start.Sandbox.Backend()]
	if client == nil {
		return nil, errors.New("the sandbox's backend is not configured")
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	id := strings.TrimPrefix(start.URI, "ahp-terminal:/")
	proc, err := client.Start(cctx, start.Sandbox.Raw(), sbx.ProcessSpec{
		Argv: []string{"sh", "-c", shellScript}, WorkingDir: start.WorkingDir,
		PTY: &sbx.TermSize{Rows: start.Rows, Cols: start.Cols}, Label: "sbx-ahp terminal " + id,
	})
	if errors.Is(err, sbx.ErrNoLongRunningProcesses) {
		return nil, errors.New("this sandbox runs on a backend, such as Docker Next, that cannot keep a process running")
	}
	if err != nil {
		return nil, err
	}
	att, err := proc.Attach(cctx)
	if err != nil {
		signal(proc, sbx.SignalKill, s.Logger)
		return nil, err
	}
	t := &term{s: s, uri: start.URI, proc: proc, att: att, queue: make(chan func(), queueSize), exited: make(chan struct{}),
		log: s.Logger.With("terminal", start.URI, "sandbox_id", string(start.Sandbox))}
	s.mu.Lock()
	if s.terms == nil {
		s.terms = map[*term]struct{}{}
	}
	s.terms[t] = struct{}{}
	s.mu.Unlock()
	go t.work()
	go t.output()
	return t, nil
}

// Shutdown sends term to every shell, waits up to five seconds for them to
// exit, then kills the rest.
func (s *Starter) Shutdown() {
	s.mu.Lock()
	var all []*term
	for t := range s.terms {
		all = append(all, t)
	}
	s.mu.Unlock()
	for _, t := range all {
		signal(t.proc, sbx.SignalTerm, s.Logger)
	}
	deadline := time.After(shutdownGrace)
	for _, t := range all {
		select {
		case <-t.exited:
		case <-deadline:
			signal(t.proc, sbx.SignalKill, s.Logger)
		}
	}
}

func signal(p sbx.Process, sig sbx.Signal, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), signalTimeout)
	defer cancel()
	if err := p.Signal(ctx, sig); err != nil {
		log.Debug("Signal to a shell failed", "signal", string(sig), "error", err)
	}
}

type term struct {
	s      *Starter
	uri    string
	proc   sbx.Process
	att    sbx.Attachment
	queue  chan func()
	exited chan struct{}
	log    *slog.Logger

	closeOnce sync.Once
}

func (t *term) work() {
	for {
		select {
		case f := <-t.queue:
			f()
		case <-t.exited:
			return
		}
	}
}

// output batches the shell's output and reports it, then its exit.
func (t *term) output() {
	defer func() {
		t.s.mu.Lock()
		delete(t.s.terms, t)
		t.s.mu.Unlock()
	}()
	chunks := make(chan []byte, 64)
	errc := make(chan error, 1)
	go func() {
		for c, err := range t.att.Chunks() {
			if err != nil {
				errc <- err
				close(chunks)
				return
			}
			chunks <- c.Data
		}
		errc <- nil
		close(chunks)
	}()

	var b batcher
	tick := time.NewTicker(batchEvery)
	defer tick.Stop()
	flush := func(final bool) {
		for _, out := range b.take(final) {
			t.s.Host.TerminalData(t.uri, out)
		}
	}
	for {
		select {
		case data, ok := <-chunks:
			if !ok {
				flush(true)
				t.finish(<-errc)
				return
			}
			b.add(data)
			if b.len() >= maxBatch {
				flush(false)
			}
		case <-tick.C:
			flush(false)
		}
	}
}

func (t *term) finish(err error) {
	defer close(t.exited)
	if errors.Is(err, sbx.ErrOutputLost) {
		t.s.Host.TerminalData(t.uri, lostOutput)
		signal(t.proc, sbx.SignalKill, t.log)
		t.s.Host.TerminalExited(t.uri, nil)
		return
	}
	if err != nil {
		t.log.Info("Lost the shell's attachment", "error", err)
		signal(t.proc, sbx.SignalKill, t.log)
		t.s.Host.TerminalExited(t.uri, nil)
		return
	}
	exit, werr := t.att.Wait()
	if werr != nil {
		t.s.Host.TerminalExited(t.uri, nil)
		return
	}
	code := exit.Code
	t.s.Host.TerminalExited(t.uri, &code)
}

// CanAccept implements host.TerminalPort.
func (t *term) CanAccept() bool { return len(t.queue) < queueSize-1 }

func (t *term) enqueue(f func()) {
	select {
	case t.queue <- f:
	default:
	}
}

// Input implements host.TerminalPort.
func (t *term) Input(data string) {
	t.enqueue(func() {
		if _, err := t.att.Stdin().Write([]byte(data)); err != nil {
			t.log.Debug("Write to a shell failed", "error", err)
		}
	})
}

// Resize implements host.TerminalPort.
func (t *term) Resize(cols, rows int) {
	t.enqueue(func() {
		if err := t.att.Resize(sbx.TermSize{Rows: rows, Cols: cols}); err != nil {
			t.log.Debug("Resize of a shell failed", "error", err)
		}
	})
}

// Dispose implements host.TerminalPort.
func (t *term) Dispose() {
	t.closeOnce.Do(func() {
		go func() {
			select {
			case <-t.exited:
			default:
				signal(t.proc, sbx.SignalHup, t.log)
				select {
				case <-t.exited:
				case <-time.After(disposeGrace):
					signal(t.proc, sbx.SignalKill, t.log)
				}
			}
			_ = t.att.Close()
		}()
	})
}
