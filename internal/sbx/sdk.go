package sbx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"sync"
	"time"

	sandbox "github.com/docker/sandbox-sdk/go"
)

// LocalTag tags the processes sbx-ahp starts in local sandboxes.
const LocalTag = "sbx-ahp"

// CloudTag tags the processes this installation starts in cloud sandboxes,
// so startup cleanup never touches another machine's gateway.
func CloudTag(installationID string) string { return "sbx-ahp-" + installationID }

// NewLocal returns the local daemon's sandboxes. An empty socket uses the
// SDK default.
func NewLocal(socket string) (Client, error) {
	return newLocal(socket, nil)
}

func NewRunningOnlyLocal(socket string) (Client, error) {
	return newLocal(socket, []sandbox.LocalOption{sandbox.WithRunningOnlyProcesses()})
}

func newLocal(socket string, opts []sandbox.LocalOption) (Client, error) {
	if socket != "" {
		opts = append(opts, sandbox.WithSocketPath(socket))
	}
	c, err := sandbox.NewLocalClient(opts...)
	if err != nil {
		return nil, err
	}
	return newSDKClient(c, "local", LocalTag), nil
}

// CloudConfig selects the cloud API and its credentials.
type CloudConfig struct {
	Username string
	PAT      string
	Tag      string

	// For tests: an API at another URL, an HTTP client that trusts it, and a
	// static bearer token instead of the PAT exchange.
	APIBaseURL  string
	HTTPClient  *http.Client
	StaticToken string
}

// NewCloud returns the cloud API's sandboxes.
func NewCloud(cfg CloudConfig) (Client, error) {
	auth := sandbox.PATAuth(cfg.Username, cfg.PAT)
	if cfg.StaticToken != "" {
		auth = sandbox.TokenAuth(sandbox.StaticToken(cfg.StaticToken))
	}
	var opts []sandbox.CloudOption
	if cfg.APIBaseURL != "" {
		opts = append(opts, sandbox.WithEndpoints(cfg.APIBaseURL, ""))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, sandbox.WithHTTPClient(cfg.HTTPClient))
	}
	c, err := sandbox.NewCloudClient(auth, opts...)
	if err != nil {
		return nil, err
	}
	return newSDKClient(c, "cloud", cfg.Tag), nil
}

type sdkClient struct {
	c       *sandbox.Client
	backend string
	tag     string

	mu      sync.Mutex
	handles map[string]*sandbox.Sandbox
}

func newSDKClient(c *sandbox.Client, backend, tag string) *sdkClient {
	return &sdkClient{c: c, backend: backend, tag: tag, handles: map[string]*sandbox.Sandbox{}}
}

func (s *sdkClient) Backend() string { return s.backend }

func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sandbox.ErrSandboxNotRunning):
		return fmt.Errorf("%w: %w", ErrSandboxNotRunning, err)
	case errors.Is(err, sandbox.ErrOutputLost):
		return fmt.Errorf("%w: %w", ErrOutputLost, err)
	}
	return err
}

func (s *sdkClient) Features(ctx context.Context) (map[string]bool, error) {
	f, err := s.c.Features.Get(ctx)
	var apiErr *sandbox.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %w", ErrAPINotServed, err)
	}
	if err != nil {
		return nil, err
	}
	served := map[string]bool{}
	for name, a := range f.Actions {
		served[name] = a.Served
	}
	return served, nil
}

func (s *sdkClient) List(ctx context.Context) ([]SandboxInfo, error) {
	var out []SandboxInfo
	handles := map[string]*sandbox.Sandbox{}
	for sb, err := range s.c.Sandboxes.List(ctx, sandbox.SandboxListOptions{}) {
		if err != nil {
			return nil, err
		}
		info := sb.Info()
		var digests []string
		var kits []KitInfo
		for _, k := range info.Kits {
			if k.Digest != "" {
				digests = append(digests, k.Digest)
			}
			kits = append(kits, KitInfo{Name: k.Name, Ref: k.Ref, Kind: string(k.Kind)})
		}
		slices.Sort(digests)
		out = append(out, SandboxInfo{ID: info.ID, Name: info.DisplayName, Status: Status(info.Status), KitDigests: digests, Kits: kits})
		handles[info.ID] = sb
	}
	s.mu.Lock()
	s.handles = handles
	s.mu.Unlock()
	return out, nil
}

func (s *sdkClient) handle(ctx context.Context, id string) (*sandbox.Sandbox, error) {
	s.mu.Lock()
	sb := s.handles[id]
	s.mu.Unlock()
	if sb != nil {
		return sb, nil
	}
	sb, err := s.c.Sandboxes.Get(ctx, id)
	if err != nil {
		return nil, mapErr(err)
	}
	s.mu.Lock()
	s.handles[id] = sb
	s.mu.Unlock()
	return sb, nil
}

func (s *sdkClient) Exec(ctx context.Context, id string, argv []string) ([]byte, int, bool, error) {
	sb, err := s.handle(ctx, id)
	if err != nil {
		return nil, 0, false, err
	}
	res, err := sb.Command(argv[0], argv[1:]...).Exec(ctx)
	if err != nil {
		return nil, 0, false, mapErr(err)
	}
	return res.Stdout, res.ExitCode, res.Incomplete, nil
}

func (s *sdkClient) Start(ctx context.Context, id string, spec ProcessSpec) (Process, error) {
	sb, err := s.handle(ctx, id)
	if err != nil {
		return nil, err
	}
	cmd := sb.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Env = spec.Env
	cmd.WorkingDir = spec.WorkingDir
	opts := []sandbox.StartOption{sandbox.WithTag(s.tag)}
	if spec.Label != "" {
		opts = append(opts, sandbox.WithLabel(spec.Label))
	}
	if spec.PTY != nil {
		opts = append(opts, sandbox.WithPTY(sandbox.ProcessTerminalSize{Rows: spec.PTY.Rows, Cols: spec.PTY.Cols}))
	}
	p, err := cmd.Start(ctx, opts...)
	if errors.Is(err, sandbox.ErrUnimplemented) {
		return nil, fmt.Errorf("%w: %w", ErrNoLongRunningProcesses, err)
	}
	if err != nil {
		return nil, mapErr(err)
	}
	return &sdkProcess{p: p}, nil
}

func (s *sdkClient) TaggedRunning(ctx context.Context, id string) ([]Process, error) {
	sb, err := s.handle(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []Process
	for p, err := range sb.ListProcesses(ctx, sandbox.ProcessListOptions{Tag: s.tag, Status: sandbox.ProcessStatusRunning}) {
		if err != nil {
			return nil, mapErr(err)
		}
		out = append(out, &sdkProcess{p: p})
	}
	return out, nil
}

func (s *sdkClient) RenewTimeout(ctx context.Context, id string, seconds int) error {
	sb, err := s.handle(ctx, id)
	if err != nil {
		return err
	}
	return mapErr(sb.RenewTimeout(ctx, time.Duration(seconds)*time.Second))
}

func (s *sdkClient) StartSandbox(ctx context.Context, id string) error {
	sb, err := s.handle(ctx, id)
	if err != nil {
		return err
	}
	return mapErr(sb.Start(ctx))
}

type sdkProcess struct{ p *sandbox.Process }

func (p *sdkProcess) ID() string { return p.p.ID() }

func (p *sdkProcess) Signal(ctx context.Context, sig Signal) error {
	return mapErr(p.p.Signal(ctx, sandbox.Signal(sig)))
}

// Attach bounds the call by ctx. The attachment itself lives until Close,
// because the SDK ties an attachment and its reconnects to the context it
// was attached with.
func (p *sdkProcess) Attach(ctx context.Context) (Attachment, error) {
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	type result struct {
		a   *sandbox.Attachment
		err error
	}
	done := make(chan result, 1)
	go func() {
		a, err := p.p.Attach(life)
		done <- result{a, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			cancel()
			return nil, mapErr(r.err)
		}
		return &sdkAttachment{a: r.a, cancel: cancel}, nil
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
}

type sdkAttachment struct {
	a      *sandbox.Attachment
	cancel context.CancelFunc
}

func (a *sdkAttachment) Stdin() io.WriteCloser { return a.a.Stdin() }

func (a *sdkAttachment) Streams() (io.Reader, io.Reader) {
	stdout, stderr := a.a.Streams()
	return errReader{stdout}, errReader{stderr}
}

type errReader struct{ r io.Reader }

func (e errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		err = mapErr(err)
	}
	return n, err
}

func (a *sdkAttachment) Chunks() iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		for c, err := range a.a.OutputChunked() {
			if err != nil {
				yield(Chunk{}, mapErr(err))
				return
			}
			if !yield(Chunk{Stream: string(c.Stream), Data: c.Data}, nil) {
				return
			}
		}
	}
}

func (a *sdkAttachment) Resize(size TermSize) error {
	return a.a.Resize(sandbox.ProcessTerminalSize{Rows: size.Rows, Cols: size.Cols})
}

func (a *sdkAttachment) Wait() (Exit, error) {
	e, err := a.a.Wait()
	return Exit{Code: e.ExitCode, Reason: e.Reason}, mapErr(err)
}

func (a *sdkAttachment) Close() error {
	err := a.a.Close()
	a.cancel()
	return err
}
