package keepalive

import (
	"context"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

type renewal struct {
	id      string
	seconds int
	at      time.Time
}

type fakeClient struct {
	mu       sync.Mutex
	renewals []renewal
}

func (f *fakeClient) Backend() string                                              { return "cloud" }
func (f *fakeClient) Features(context.Context) (map[string]bool, error)            { return nil, nil }
func (f *fakeClient) List(context.Context) ([]sbx.SandboxInfo, error)              { return nil, nil }
func (f *fakeClient) TaggedRunning(context.Context, string) ([]sbx.Process, error) { return nil, nil }
func (f *fakeClient) Exec(context.Context, string, []string) ([]byte, int, bool, error) {
	return nil, 0, false, nil
}
func (f *fakeClient) Start(context.Context, string, sbx.ProcessSpec) (sbx.Process, error) {
	return nil, io.EOF
}
func (f *fakeClient) StartSandbox(context.Context, string) error { return nil }

func (f *fakeClient) RenewTimeout(_ context.Context, id string, seconds int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewals = append(f.renewals, renewal{id, seconds, time.Now()})
	return nil
}

func (f *fakeClient) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.renewals {
		out = append(out, r.id)
	}
	return out
}

type fakeUsage struct {
	mu   sync.Mutex
	uses []host.Use
}

func (f *fakeUsage) InUse(backend string) []host.Use {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.uses)
}

func (f *fakeUsage) set(uses ...host.Use) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uses = uses
}

func TestRenewsInUseSandboxesUntilIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &fakeClient{}
		usage := &fakeUsage{}
		start := time.Now()
		usage.set(
			host.Use{Sandbox: catalog.NewSandboxID("cloud", "busy"), LastActivity: start},
			host.Use{Sandbox: catalog.NewSandboxID("cloud", "idle"), LastActivity: start.Add(-3 * time.Hour)},
		)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			Run(ctx, Options{Client: client, Usage: usage, Keepalive: 30 * time.Minute, IdleLimit: 2 * time.Hour})
			close(done)
		}()
		synctest.Wait()
		if got := client.ids(); !slices.Equal(got, []string{"busy"}) {
			t.Fatalf("first round renewed %v", got)
		}
		client.mu.Lock()
		seconds := client.renewals[0].seconds
		client.mu.Unlock()
		if seconds != 1800 {
			t.Fatalf("renewal seconds %d", seconds)
		}

		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if got := client.ids(); !slices.Equal(got, []string{"busy", "busy"}) {
			t.Fatalf("after 10 minutes renewed %v", got)
		}

		// No client action for two hours: renewals stop.
		time.Sleep(2*time.Hour - 10*time.Minute)
		synctest.Wait()
		n := len(client.ids())
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if got := len(client.ids()); got != n {
			t.Fatalf("renewed an idle sandbox: %d renewals, then %d", n, got)
		}

		// A sandbox no longer in use is never renewed.
		usage.set()
		time.Sleep(time.Hour)
		synctest.Wait()
		if got := len(client.ids()); got != n {
			t.Fatalf("renewed a sandbox that is not in use")
		}
		cancel()
		<-done
	})
}
