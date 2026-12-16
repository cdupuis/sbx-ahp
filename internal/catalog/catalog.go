// Package catalog keeps the list of sandboxes and the ACP agent each one
// declares. It polls every backend, discovers agents, and publishes the
// exposed sandboxes.
package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/kitacp"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

const (
	discoveryTimeout = 20 * time.Second
	callTimeout      = 30 * time.Second
	listWarnEvery    = time.Minute
)

// Backend is one source of sandboxes and how often to poll it.
type Backend struct {
	Client       sbx.Client
	PollInterval time.Duration
}

// Options configure a Catalog.
type Options struct {
	Backends []Backend
	// Filter lists names or ids, optionally prefixed with "local:" or
	// "cloud:". Empty exposes every running sandbox.
	Filter []string
	// Publish receives the exposed sandboxes after every change.
	Publish    func([]Sandbox)
	Logger     *slog.Logger
	RetryAfter time.Duration // 0 is 30 seconds
	// Wake lists the backends whose stopped sandboxes are offered and
	// started on first use.
	Wake map[string]bool
	// Probe lists the backends whose sandboxes may be unable to keep a
	// process running. With Runtimes set, each of their sandboxes is probed
	// once while running; one that cannot is unavailable, and a stopped one
	// is offered only after a probe succeeded.
	Probe    map[string]bool
	Runtimes Runtimes
}

// Runtimes remembers probe results by backend-qualified sandbox id.
type Runtimes interface {
	Lookup(id string) (longRunning, known bool)
	Remember(id string, longRunning bool) error
	Retain(backend string, ids map[string]bool) error
}

// Entry is a sandbox with its exposure, for `sbx-ahp list`.
type Entry struct {
	Sandbox
	Exposed bool
	Reason  string // why it is not exposed
	// Unsupported means the sandbox's runtime cannot keep an agent running,
	// so it is never exposed.
	Unsupported bool
}

type state struct {
	sb          Sandbox
	discovering bool      // a discovery is running
	retryAt     time.Time // a failed discovery retries after this
	gen         int       // invalidates discoveries started for older digests
	wokeAt      time.Time // lists fetched before this predate the wake
	note        string    // why a stopped sandbox is not offered
}

// Catalog tracks sandboxes across backends.
type Catalog struct {
	opts Options
	log  *slog.Logger

	mu        sync.Mutex
	waking    map[SandboxID]*wakeCall
	states    map[SandboxID]*state
	listWarn  map[string]time.Time
	published string
	inflight  sync.WaitGroup
}

// New returns a Catalog.
func New(opts Options) *Catalog {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.RetryAfter == 0 {
		opts.RetryAfter = 30 * time.Second
	}
	if opts.Publish == nil {
		opts.Publish = func([]Sandbox) {}
	}
	return &Catalog{opts: opts, log: opts.Logger, states: map[SandboxID]*state{}, listWarn: map[string]time.Time{}, waking: map[SandboxID]*wakeCall{}}
}

// Run polls every backend until ctx ends.
func (c *Catalog) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, b := range c.opts.Backends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(b.PollInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					c.poll(ctx, b.Client)
				}
			}
		}()
	}
	wg.Wait()
	c.inflight.Wait()
}

// PollOnce polls every backend once and waits until the discoveries it
// started finish, or until wait passes.
func (c *Catalog) PollOnce(ctx context.Context, wait time.Duration) {
	for _, b := range c.opts.Backends {
		c.poll(ctx, b.Client)
	}
	done := make(chan struct{})
	go func() { c.inflight.Wait(); close(done) }()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
	}
}

// Entries returns every known sandbox, ordered by name then id.
func (c *Catalog) Entries() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Entry
	for _, st := range c.states {
		e := Entry{Sandbox: st.sb}
		if c.probes(st.sb.ID.Backend()) {
			longRunning, known := c.opts.Runtimes.Lookup(string(st.sb.ID))
			e.Unsupported = known && !longRunning
		}
		switch a := st.sb.Agent.(type) {
		case Ready:
			e.Exposed = c.selected(st.sb)
			if !e.Exposed {
				e.Reason = "not selected by --sandbox"
			}
		case Unavailable:
			e.Reason = a.Reason
		case Discovering:
			e.Reason = "agent discovery has not finished"
		}
		if _, asleep := st.sb.Agent.(Asleep); asleep {
			e.Exposed = c.selected(st.sb)
			e.Reason = "the sandbox is " + string(st.sb.Status) + "; sbx-ahp starts it on first use"
			if !e.Exposed {
				e.Reason = "not selected by --sandbox"
			}
		} else if st.sb.Status != sbx.StatusRunning {
			e.Exposed, e.Reason = false, "the sandbox is "+string(st.sb.Status)
			if st.note != "" {
				e.Reason += "; " + st.note
			}
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Entry) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return out
}

func (c *Catalog) selected(sb Sandbox) bool {
	if len(c.opts.Filter) == 0 {
		return true
	}
	backend := sb.ID.Backend()
	for _, f := range c.opts.Filter {
		if f == sb.Name || f == sb.ID.Raw() || f == string(sb.ID) || f == backend+":"+sb.Name {
			return true
		}
	}
	return false
}

func (c *Catalog) poll(ctx context.Context, client sbx.Client) {
	backend := client.Backend()
	listedAt := time.Now()
	lctx, cancel := context.WithTimeout(ctx, callTimeout)
	list, err := client.List(lctx)
	cancel()
	if err != nil {
		c.mu.Lock()
		last := c.listWarn[backend]
		warn := time.Since(last) >= listWarnEvery
		if warn {
			c.listWarn[backend] = time.Now()
		}
		c.mu.Unlock()
		if warn {
			c.log.Warn("Could not list sandboxes; keeping the last known list", "backend", backend, "error", err)
		}
		return
	}

	c.mu.Lock()
	seen := map[SandboxID]bool{}
	var discover []*state
	for _, info := range list {
		id := NewSandboxID(backend, info.ID)
		seen[id] = true
		digests := strings.Join(info.KitDigests, ",")
		st := c.states[id]
		if st == nil {
			st = &state{sb: Sandbox{ID: id, Name: info.Name, Status: info.Status, KitDigests: digests, Agent: Discovering{}}}
			c.states[id] = st
		}
		if c.waking[id] != nil || st.wokeAt.After(listedAt) {
			continue
		}
		wasRunning := st.sb.Status == sbx.StatusRunning
		st.sb.Name = info.Name
		st.sb.Status = info.Status
		st.note = ""
		if info.Status != sbx.StatusRunning {
			st.sb.Agent = Discovering{}
			if info.Status == sbx.StatusStopped && c.opts.Wake[backend] {
				if agent, kit, ok := guessACP(info.Kits); ok {
					if st.note = c.sleepNote(id); st.note == "" {
						st.sb.Agent = Asleep{Agent: agent, Kit: kit}
					}
				}
			}
			continue
		}
		if _, asleep := st.sb.Agent.(Asleep); asleep {
			wasRunning = false
		}
		switch {
		case !wasRunning:
			st.sb.Agent = Discovering{}
			st.sb.KitDigests = digests
			st.gen++
			discover = append(discover, st)
		case st.sb.KitDigests != digests:
			st.sb.KitDigests = digests
			st.gen++
			discover = append(discover, st)
		case !st.discovering && !st.retryAt.IsZero() && time.Now().After(st.retryAt):
			discover = append(discover, st)
		case !st.discovering && isDiscovering(st.sb.Agent):
			discover = append(discover, st)
		}
	}
	for id, st := range c.states {
		if id.Backend() == backend && !seen[id] {
			c.log.Info("Sandbox is gone", "sandbox", st.sb.Name, "sandbox_id", string(id))
			delete(c.states, id)
		}
	}
	for _, f := range c.opts.Filter {
		if !c.filterMatchesAny(f) && filterBackendMatches(f, backend) {
			c.log.Warn("--sandbox matches no sandbox", "sandbox", f)
		}
	}
	for _, st := range discover {
		if st.discovering {
			continue
		}
		st.discovering = true
		st.retryAt = time.Time{}
		c.inflight.Add(1)
		go c.discover(ctx, client, st.sb.ID, st.gen)
	}
	c.publishLocked()
	c.mu.Unlock()
	if c.probes(backend) {
		ids := map[string]bool{}
		for id := range seen {
			ids[string(id)] = true
		}
		if err := c.opts.Runtimes.Retain(backend, ids); err != nil {
			c.log.Debug("Could not forget the runtimes of deleted sandboxes", "backend", backend, "error", err)
		}
	}
}

func (c *Catalog) probes(backend string) bool {
	return c.opts.Runtimes != nil && c.opts.Probe[backend]
}

// sleepNote says why a stopped sandbox with an ACP kit is not offered, or
// returns "" when it is.
func (c *Catalog) sleepNote(id SandboxID) string {
	if !c.probes(id.Backend()) {
		return ""
	}
	switch longRunning, known := c.opts.Runtimes.Lookup(string(id)); {
	case !known:
		return "sbx-ahp offers a stopped sandbox only after it has seen its runtime keep an agent running"
	case !longRunning:
		return noLongRunning
	}
	return ""
}

const noLongRunning = "its runtime (Docker Next) cannot keep an agent running"

// checkRuntime makes a Ready agent unavailable when its sandbox cannot keep
// a process running, probing the sandbox the first time.
func (c *Catalog) checkRuntime(ctx context.Context, client sbx.Client, id SandboxID, agent AgentState) AgentState {
	if _, ready := agent.(Ready); !ready || !c.probes(id.Backend()) {
		return agent
	}
	longRunning, known := c.opts.Runtimes.Lookup(string(id))
	if !known {
		var err error
		if longRunning, err = probeLongRunning(ctx, client, id.Raw()); err != nil {
			c.log.Debug("Could not probe whether a sandbox keeps processes running", "sandbox_id", string(id), "error", err)
			return agent
		}
		if err := c.opts.Runtimes.Remember(string(id), longRunning); err != nil {
			c.log.Warn("Could not remember a sandbox's runtime", "sandbox_id", string(id), "error", err)
		}
	}
	if !longRunning {
		return Unavailable{Reason: noLongRunning}
	}
	return agent
}

// probeLongRunning starts a process that exits at once. The API refuses the
// start when the sandbox's runtime cannot keep a process running.
func probeLongRunning(ctx context.Context, client sbx.Client, id string) (bool, error) {
	pctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	_, err := client.Start(pctx, id, sbx.ProcessSpec{Argv: []string{"sh", "-c", ":"}, Label: "sbx-ahp probe"})
	switch {
	case errors.Is(err, sbx.ErrNoLongRunningProcesses):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

func isDiscovering(a AgentState) bool { _, ok := a.(Discovering); return ok }

func (c *Catalog) filterMatchesAny(f string) bool {
	for _, st := range c.states {
		if c.matchOne(f, st.sb) {
			return true
		}
	}
	return false
}

func (c *Catalog) matchOne(f string, sb Sandbox) bool {
	return f == sb.Name || f == sb.ID.Raw() || f == string(sb.ID) || f == sb.ID.Backend()+":"+sb.Name
}

func filterBackendMatches(f, backend string) bool {
	prefix, _, ok := strings.Cut(f, ":")
	if !ok || (prefix != "local" && prefix != "cloud") {
		return backend == "local" || backend == "cloud"
	}
	return prefix == backend
}

func (c *Catalog) discover(ctx context.Context, client sbx.Client, id SandboxID, gen int) {
	defer c.inflight.Done()
	agent, retry := discoverAgent(ctx, client, id.Raw())
	agent = c.checkRuntime(ctx, client, id, agent)

	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[id]
	if st == nil {
		return
	}
	st.discovering = false
	if st.gen != gen {
		return
	}
	switch {
	case agent == nil && retry:
		st.retryAt = time.Now().Add(c.opts.RetryAfter)
		return
	case agent == nil:
		return
	}
	if u, ok := agent.(Unavailable); ok && retry {
		st.retryAt = time.Now().Add(c.opts.RetryAfter)
		if _, wasReady := st.sb.Agent.(Ready); wasReady {
			return
		}
		st.sb.Agent = u
	} else {
		st.sb.Agent = agent
	}
	switch a := st.sb.Agent.(type) {
	case Ready:
		c.log.Info("Sandbox agent discovered", "sandbox", st.sb.Name, "sandbox_id", string(id), "agent", a.Launch.Agent, "kit", a.Launch.Kit)
	case Unavailable:
		c.log.Info("Sandbox has no usable ACP agent", "sandbox", st.sb.Name, "sandbox_id", string(id), "reason", a.Reason)
	}
	c.publishLocked()
}

// discoverAgent runs discovery in one sandbox. A nil state with retry means
// the sandbox stopped running; retry with a state means a transient failure.
func discoverAgent(ctx context.Context, client sbx.Client, id string) (AgentState, bool) {
	dctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	out, code, incomplete, err := client.Exec(dctx, id, kitacp.Argv(kitacp.KitRoot))
	switch {
	case errors.Is(err, sbx.ErrSandboxNotRunning):
		return nil, false
	case errors.Is(err, context.DeadlineExceeded) || dctx.Err() != nil:
		return Unavailable{Reason: "discovery timed out"}, true
	case err != nil:
		return Unavailable{Reason: "discovery failed: " + oneLine(err.Error())}, true
	case incomplete:
		return Unavailable{Reason: "the kit descriptors exceed the daemon's output cap"}, false
	case len(out) > kitacp.MaxOutput:
		return Unavailable{Reason: "the kit descriptors exceed 1 MiB"}, false
	case code == 127:
		return Unavailable{Reason: "the sandbox image has no sh"}, false
	case code != 0:
		return Unavailable{Reason: "could not read kit descriptors: the script exited with " + strconv.Itoa(code)}, false
	}
	parsed, err := kitacp.Parse(out, kitacp.KitRoot)
	if errors.Is(err, kitacp.ErrInvalidWorkingDir) {
		return Unavailable{Reason: err.Error()}, false
	}
	if err != nil {
		return Unavailable{Reason: "could not read kit descriptors: " + err.Error()}, false
	}
	launch, reason := kitacp.Choose(parsed.Kits)
	if reason != "" {
		return Unavailable{Reason: reason}, false
	}
	return Ready{Launch: Launch{Agent: launch.Agent, Kit: launch.Kit, Argv: launch.Argv, Env: launch.Env, DefaultCwd: parsed.WorkingDir}}, false
}

func (c *Catalog) publishLocked() {
	var exposed []Sandbox
	for _, st := range c.states {
		_, asleep := st.sb.Agent.(Asleep)
		if (st.sb.Status == sbx.StatusRunning || asleep) && c.selected(st.sb) {
			exposed = append(exposed, st.sb)
		}
	}
	slices.SortFunc(exposed, func(a, b Sandbox) int { return cmp.Compare(a.ID, b.ID) })
	key := publishKey(exposed)
	if key == c.published {
		return
	}
	c.published = key
	c.opts.Publish(exposed)
}

func publishKey(list []Sandbox) string {
	var b strings.Builder
	for _, sb := range list {
		b.WriteString(string(sb.ID))
		b.WriteByte(0)
		b.WriteString(sb.Name)
		b.WriteByte(0)
		switch a := sb.Agent.(type) {
		case Ready:
			b.WriteString("ready\x00" + a.Launch.Agent + "\x00" + a.Launch.Kit + "\x00" + strings.Join(a.Launch.Argv, "\x01") + "\x00" + a.Launch.DefaultCwd)
			for _, k := range slices.Sorted(maps.Keys(a.Launch.Env)) {
				b.WriteString("\x00" + k + "=" + a.Launch.Env[k])
			}
		case Unavailable:
			b.WriteString("unavailable")
		case Asleep:
			b.WriteString("asleep\x00" + a.Agent + "\x00" + a.Kit)
		default:
			b.WriteString("discovering")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

const (
	wakeTimeout = 3 * time.Minute
	maxKitName  = 100
)

type wakeCall struct {
	done   chan struct{}
	launch Launch
	err    error
}

// guessACP reports whether a sandbox's kits look like they declare an ACP
// agent: a kit named like "claude-acp". It returns the agent's short name,
// taken from the workload kit when there is one, and the ACP kit's name.
func guessACP(kits []sbx.KitInfo) (agent, kit string, ok bool) {
	for _, k := range kits {
		name := kitName(k)
		if len(name) > maxKitName {
			continue
		}
		if base, found := strings.CutSuffix(name, "-acp"); found && base != "" {
			agent, kit, ok = base, name, true
		}
	}
	if !ok {
		return "", "", false
	}
	for _, k := range kits {
		if k.Kind == "workload" && kitName(k) != "" && len(kitName(k)) <= maxKitName {
			agent = kitName(k)
		}
	}
	return agent, kit, true
}

// kitName is a kit's descriptor name, else the last path element of its
// reference without a tag or digest.
func kitName(k sbx.KitInfo) string {
	if k.Name != "" {
		return k.Name
	}
	ref := k.Ref
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.LastIndex(ref, ":"); i >= 0 {
		ref = ref[:i]
	}
	return ref
}

// Wake starts a stopped sandbox, discovers its agent and publishes it. A
// running sandbox only has its agent read. Concurrent calls for one sandbox
// share one start.
func (c *Catalog) Wake(ctx context.Context, id SandboxID) (Launch, error) {
	c.mu.Lock()
	if call := c.waking[id]; call != nil {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.launch, call.err
		case <-ctx.Done():
			return Launch{}, ctx.Err()
		}
	}
	st := c.states[id]
	if st == nil {
		c.mu.Unlock()
		return Launch{}, errors.New("the sandbox is gone")
	}
	if r, ok := st.sb.Agent.(Ready); ok && st.sb.Status == sbx.StatusRunning {
		c.mu.Unlock()
		return r.Launch, nil
	}
	call := &wakeCall{done: make(chan struct{})}
	c.waking[id] = call
	c.mu.Unlock()

	call.launch, call.err = c.wake(ctx, id)
	c.mu.Lock()
	delete(c.waking, id)
	c.mu.Unlock()
	close(call.done)
	return call.launch, call.err
}

func (c *Catalog) client(backend string) sbx.Client {
	for _, b := range c.opts.Backends {
		if b.Client.Backend() == backend {
			return b.Client
		}
	}
	return nil
}

func (c *Catalog) wake(ctx context.Context, id SandboxID) (Launch, error) {
	client := c.client(id.Backend())
	if client == nil {
		return Launch{}, errors.New("the sandbox's backend is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	c.log.Info("Starting a stopped sandbox for a client", "sandbox_id", string(id))
	if err := client.StartSandbox(ctx, id.Raw()); err != nil {
		c.log.Warn("Could not start a stopped sandbox", "sandbox_id", string(id), "error", err)
		return Launch{}, fmt.Errorf("could not start the sandbox: %w", err)
	}
	agent, _ := discoverAgent(ctx, client, id.Raw())
	agent = c.checkRuntime(ctx, client, id, agent)
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[id]
	if st == nil {
		return Launch{}, errors.New("the sandbox is gone")
	}
	st.sb.Status = sbx.StatusRunning
	st.wokeAt = time.Now()
	st.gen++
	switch a := agent.(type) {
	case Ready:
		st.sb.Agent = a
		c.log.Info("Sandbox agent discovered", "sandbox", st.sb.Name, "sandbox_id", string(id), "agent", a.Launch.Agent, "kit", a.Launch.Kit)
		c.publishLocked()
		return a.Launch, nil
	case Unavailable:
		st.sb.Agent = a
		c.publishLocked()
		return Launch{}, errors.New("the sandbox started, but " + a.Reason)
	}
	st.sb.Agent = Discovering{}
	c.publishLocked()
	return Launch{}, errors.New("the sandbox started, but its agent could not be read")
}
