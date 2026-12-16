package catalog_test

import (
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
	"github.com/cdupuis/sbx-ahp/internal/testing/fakesbx"
)

const poll = 50 * time.Millisecond

func descriptor(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func claudeKits(t *testing.T) map[string][]byte {
	return map[string][]byte{
		"claude":     descriptor(t, "../kitacp/testdata/claude.yaml"),
		"claude-acp": descriptor(t, "../kitacp/testdata/claude-acp.yaml"),
	}
}

type published struct{ ch chan []catalog.Sandbox }

func (p *published) publish(list []catalog.Sandbox) { p.ch <- list }

// until waits for a published list that satisfies ok.
func (p *published) until(t *testing.T, what string, ok func([]catalog.Sandbox) bool) []catalog.Sandbox {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case list := <-p.ch:
			if ok(list) {
				return list
			}
		case <-timeout:
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func readyIDs(list []catalog.Sandbox) []string {
	var ids []string
	for _, sb := range list {
		if _, ok := sb.Agent.(catalog.Ready); ok {
			ids = append(ids, string(sb.ID))
		}
	}
	return ids
}

func has(list []catalog.Sandbox, id string) bool {
	for _, sb := range list {
		if string(sb.ID) == id {
			return true
		}
	}
	return false
}

func start(t *testing.T, filter []string, d *fakesbx.Daemon, cloud bool) (*catalog.Catalog, *published) {
	t.Helper()
	local, err := sbx.NewLocal(d.ServeUnix())
	if err != nil {
		t.Fatal(err)
	}
	backends := []catalog.Backend{{Client: local, PollInterval: poll}}
	if cloud {
		srv := d.ServeTLS()
		c, err := sbx.NewCloud(sbx.CloudConfig{Tag: sbx.CloudTag("x"), APIBaseURL: srv.URL, HTTPClient: srv.Client(), StaticToken: "t"})
		if err != nil {
			t.Fatal(err)
		}
		backends = append(backends, catalog.Backend{Client: c, PollInterval: poll})
	}
	return run(t, catalog.Options{Backends: backends, Filter: filter})
}

func run(t *testing.T, opts catalog.Options) (*catalog.Catalog, *published) {
	t.Helper()
	p := &published{ch: make(chan []catalog.Sandbox, 1000)}
	opts.Publish, opts.RetryAfter = p.publish, poll
	c := catalog.New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return c, p
}

func TestSandboxLifecycle(t *testing.T) {
	d := fakesbx.New(t)
	_, p := start(t, nil, d, false)
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Digests: []string{"d1"}, Kits: claudeKits(t), WorkingDir: "/home/agent/work"})
	list := p.until(t, "s1 is ready", func(l []catalog.Sandbox) bool { return len(readyIDs(l)) == 1 })
	launch := list[0].Agent.(catalog.Ready).Launch
	if list[0].ID != "local:s1" || launch.Agent != "com.docker.kit/claude" || launch.DefaultCwd != "/home/agent/work" {
		t.Fatalf("published %+v", list[0])
	}

	d.SetKits("s1", map[string][]byte{"claude-acp": descriptor(t, "../kitacp/testdata/claude-acp.yaml")}, "d2")
	p.until(t, "s1 has no agent after its kits changed", func(l []catalog.Sandbox) bool {
		return len(l) == 1 && len(readyIDs(l)) == 0
	})

	d.SetStatus("s1", "stopped")
	p.until(t, "s1 is gone after it stopped", func(l []catalog.Sandbox) bool { return !has(l, "local:s1") })
}

func TestFilterAndBackends(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "a1", Name: "a", Kits: claudeKits(t)})
	d.AddSandbox(fakesbx.Sandbox{ID: "b1", Name: "b", Kits: claudeKits(t)})
	c, p := start(t, []string{"a", "cloud:b"}, d, true)
	list := p.until(t, "the filtered sandboxes are ready", func(l []catalog.Sandbox) bool { return len(readyIDs(l)) == 3 })
	got := strings.Join(readyIDs(list), ",")
	if got != "cloud:a1,cloud:b1,local:a1" {
		t.Fatalf("exposed %s", got)
	}
	for _, e := range c.Entries() {
		if e.ID == "local:b1" && (e.Exposed || e.Reason != "not selected by --sandbox") {
			t.Fatalf("local:b1 entry %+v", e)
		}
	}
}

func TestUnavailableReasons(t *testing.T) {
	d := fakesbx.New(t)
	two := claudeKits(t)
	two["other"] = descriptor(t, "../kitacp/testdata/other-acp.yaml")
	d.AddSandbox(fakesbx.Sandbox{ID: "two", Name: "two", Kits: two})
	d.AddSandbox(fakesbx.Sandbox{ID: "none", Name: "none"})
	d.AddSandbox(fakesbx.Sandbox{ID: "nosh", Name: "nosh"})
	d.AddSandbox(fakesbx.Sandbox{ID: "big", Name: "big"})
	d.Exec = func(sb *fakesbx.Sandbox, argv []string) fakesbx.ExecResult {
		switch sb.ID {
		case "nosh":
			return fakesbx.ExecResult{ExitCode: 127}
		case "big":
			return fakesbx.ExecResult{Incomplete: true}
		}
		return fakesbx.ExecResult{Stdout: fakesbx.DiscoveryOutput(sb)}
	}
	c, p := start(t, nil, d, false)
	p.until(t, "every sandbox is discovered", func(l []catalog.Sandbox) bool {
		for _, sb := range l {
			if _, ok := sb.Agent.(catalog.Unavailable); !ok {
				return false
			}
		}
		return len(l) == 4
	})
	reasons := map[string]string{}
	for _, e := range c.Entries() {
		if e.Exposed {
			t.Fatalf("%s is exposed", e.Name)
		}
		reasons[e.Name] = e.Reason
	}
	for name, want := range map[string]string{
		"two":  "declares ACP agents com.docker.kit/claude, com.docker.kit/other",
		"none": "no kit declares com.docker.sandbox/acp@1",
		"nosh": "the sandbox image has no sh",
		"big":  "exceed the daemon's output cap",
	} {
		if !strings.Contains(reasons[name], want) {
			t.Errorf("%s: reason %q, want %q", name, reasons[name], want)
		}
	}
}

func TestListFailureKeepsState(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Kits: claudeKits(t)})
	c, p := start(t, nil, d, false)
	p.until(t, "s1 is ready", func(l []catalog.Sandbox) bool { return len(readyIDs(l)) == 1 })
	d.FailList(true)
	d.RemoveSandbox("s1")
	time.Sleep(4 * poll)
	select {
	case list := <-p.ch:
		t.Fatalf("published %v while List failed", list)
	default:
	}
	if e := c.Entries(); len(e) != 1 || !e[0].Exposed {
		t.Fatalf("entries while List failed %+v", e)
	}
	d.FailList(false)
	p.until(t, "s1 is gone once List works", func(l []catalog.Sandbox) bool { return len(l) == 0 })
}

func TestPollOnceWaitsForDiscovery(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Kits: claudeKits(t)})
	local, err := sbx.NewLocal(d.ServeUnix())
	if err != nil {
		t.Fatal(err)
	}
	c := catalog.New(catalog.Options{Backends: []catalog.Backend{{Client: local, PollInterval: time.Hour}}})
	c.PollOnce(context.Background(), 30*time.Second)
	e := c.Entries()
	if len(e) != 1 || !e[0].Exposed {
		t.Fatalf("entries after PollOnce %+v", e)
	}
}

func startWaking(t *testing.T, d *fakesbx.Daemon, wake bool) (*catalog.Catalog, *published) {
	t.Helper()
	local, err := sbx.NewLocal(d.ServeUnix())
	if err != nil {
		t.Fatal(err)
	}
	return run(t, catalog.Options{Backends: []catalog.Backend{{Client: local, PollInterval: poll}}, Wake: map[string]bool{"local": wake}})
}

func TestWakeStoppedSandbox(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Status: "stopped", Kits: claudeKits(t), WorkingDir: "/home/agent/work"})
	d.AddSandbox(fakesbx.Sandbox{ID: "s2", Name: "two", Status: "stopped",
		Kits: map[string][]byte{"claude": descriptor(t, "../kitacp/testdata/claude.yaml")}})
	c, p := startWaking(t, d, true)
	list := p.until(t, "s1 is offered asleep", func(l []catalog.Sandbox) bool { return has(l, "local:s1") })
	if len(list) != 1 || list[0].Agent != (catalog.Asleep{Agent: "claude", Kit: "claude-acp"}) {
		t.Fatalf("published %+v", list)
	}
	for _, e := range c.Entries() {
		if e.ID == "local:s1" && (!e.Exposed || !strings.Contains(e.Reason, "starts it on first use")) {
			t.Fatalf("s1 entry %+v", e)
		}
		if e.ID == "local:s2" && e.Exposed {
			t.Fatalf("s2 without an ACP kit is exposed: %+v", e)
		}
	}

	results := make(chan error, 2)
	launches := make(chan catalog.Launch, 2)
	for range 2 {
		go func() {
			launch, err := c.Wake(context.Background(), "local:s1")
			launches <- launch
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
		if launch := <-launches; launch.Agent != "com.docker.kit/claude" || launch.DefaultCwd != "/home/agent/work" {
			t.Fatalf("launch %+v", launch)
		}
	}
	if n := d.SandboxStarts("s1"); n != 1 {
		t.Fatalf("%d starts, want 1", n)
	}
	p.until(t, "s1 is ready", func(l []catalog.Sandbox) bool { return len(readyIDs(l)) == 1 })
}

func TestStoppedSandboxNotOfferedWithoutWake(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Status: "stopped", Kits: claudeKits(t)})
	d.AddSandbox(fakesbx.Sandbox{ID: "r1", Name: "run", Kits: claudeKits(t)})
	c, p := startWaking(t, d, false)
	list := p.until(t, "r1 is ready", func(l []catalog.Sandbox) bool { return len(readyIDs(l)) == 1 })
	if has(list, "local:s1") {
		t.Fatalf("stopped sandbox published: %+v", list)
	}
	for _, e := range c.Entries() {
		if e.ID == "local:s1" && (e.Exposed || e.Reason != "the sandbox is stopped") {
			t.Fatalf("s1 entry %+v", e)
		}
	}
}

type memRuntimes struct {
	mu sync.Mutex
	m  map[string]bool
}

func (r *memRuntimes) Lookup(id string) (bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.m[id]
	return v, ok
}

func (r *memRuntimes) Remember(id string, v bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[id] = v
	return nil
}

func (r *memRuntimes) Retain(backend string, ids map[string]bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.m, func(id string, _ bool) bool { return strings.HasPrefix(id, backend+":") && !ids[id] })
	return nil
}

func (r *memRuntimes) snapshot() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.m)
}

// probing returns a catalog that tests drive with PollOnce, which waits for
// the discoveries each poll starts.
func probing(t *testing.T, d *fakesbx.Daemon, mem *memRuntimes) *catalog.Catalog {
	t.Helper()
	local, err := sbx.NewLocal(d.ServeUnix())
	if err != nil {
		t.Fatal(err)
	}
	return catalog.New(catalog.Options{
		Backends: []catalog.Backend{{Client: local, PollInterval: poll}},
		Wake:     map[string]bool{"local": true}, Probe: map[string]bool{"local": true}, Runtimes: mem,
	})
}

func probes(d *fakesbx.Daemon, id string) int {
	n := 0
	for _, s := range d.Started() {
		if s.SandboxID == id && slices.Equal(s.Argv, []string{"sh", "-c", ":"}) {
			n++
		}
	}
	return n
}

func entry(t *testing.T, c *catalog.Catalog, id string) catalog.Entry {
	t.Helper()
	for _, e := range c.Entries() {
		if string(e.ID) == id {
			return e
		}
	}
	t.Fatalf("no entry %s", id)
	return catalog.Entry{}
}

func TestProbeRuntime(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "dn", Name: "dn", Digests: []string{"d1"}, Kits: claudeKits(t), NoProcesses: true})
	d.AddSandbox(fakesbx.Sandbox{ID: "rt", Name: "rt", Digests: []string{"d1"}, Kits: claudeKits(t)})
	d.AddSandbox(fakesbx.Sandbox{ID: "unseen", Name: "unseen", Status: "stopped", Kits: claudeKits(t)})
	d.AddSandbox(fakesbx.Sandbox{ID: "known", Name: "known", Status: "stopped", Kits: claudeKits(t)})
	mem := &memRuntimes{m: map[string]bool{"local:known": true, "local:deleted": true}}
	c := probing(t, d, mem)
	pollOnce := func() { c.PollOnce(context.Background(), 5*time.Second) }
	pollOnce()

	if _, ready := entry(t, c, "local:rt").Agent.(catalog.Ready); !ready {
		t.Fatalf("rt entry %+v", entry(t, c, "local:rt"))
	}
	if e := entry(t, c, "local:dn"); e.Exposed || !strings.Contains(e.Reason, "Docker Next") {
		t.Fatalf("dn entry %+v", e)
	}
	if e := entry(t, c, "local:unseen"); e.Exposed || !strings.Contains(e.Reason, "only after it has seen") {
		t.Fatalf("unseen entry %+v", e)
	}
	if e := entry(t, c, "local:known"); !e.Exposed {
		t.Fatalf("remembered stopped sandbox not offered: %+v", e)
	}
	if got := mem.snapshot(); len(got) != 3 || !got["local:rt"] || got["local:dn"] || !got["local:known"] {
		t.Fatalf("remembered %v", got)
	}

	d.SetKits("rt", map[string][]byte{"claude-acp": descriptor(t, "../kitacp/testdata/claude-acp.yaml")}, "d2")
	pollOnce()
	d.SetKits("rt", claudeKits(t), "d3")
	pollOnce()
	if _, ready := entry(t, c, "local:rt").Agent.(catalog.Ready); !ready {
		t.Fatalf("rt after its kits changed back: %+v", entry(t, c, "local:rt"))
	}
	d.SetStatus("rt", "stopped")
	pollOnce()
	if _, asleep := entry(t, c, "local:rt").Agent.(catalog.Asleep); !asleep {
		t.Fatalf("stopped rt entry %+v", entry(t, c, "local:rt"))
	}
	if n := probes(d, "rt"); n != 1 {
		t.Fatalf("rt probed %d times, want 1", n)
	}
}
