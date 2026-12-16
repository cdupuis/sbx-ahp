// Package keepalive renews the deadline of cloud sandboxes while clients use
// them, and stops once a sandbox has been idle for the idle limit.
package keepalive

import (
	"context"
	"log/slog"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

// Usage reports which sandboxes of a backend are in use.
type Usage interface {
	InUse(backend string) []host.Use
}

// Options configure Run.
type Options struct {
	Client    sbx.Client
	Usage     Usage
	Keepalive time.Duration // the deadline each renewal sets
	IdleLimit time.Duration
	Logger    *slog.Logger
}

// Run renews in-use sandboxes every third of the keepalive until ctx ends.
func Run(ctx context.Context, o Options) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	seconds := int(o.Keepalive / time.Second)
	t := time.NewTicker(o.Keepalive / 3)
	defer t.Stop()
	for {
		renewOnce(ctx, o, seconds)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func renewOnce(ctx context.Context, o Options, seconds int) {
	backend := o.Client.Backend()
	for _, u := range o.Usage.InUse(backend) {
		if time.Since(u.LastActivity) > o.IdleLimit {
			o.Logger.Debug("Not renewing an idle sandbox", "sandbox_id", string(u.Sandbox), "idle", time.Since(u.LastActivity).Round(time.Second))
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := o.Client.RenewTimeout(rctx, u.Sandbox.Raw(), seconds)
		cancel()
		if err != nil {
			o.Logger.Warn("Could not renew a cloud sandbox's deadline", "sandbox_id", string(u.Sandbox), "error", err)
			continue
		}
		o.Logger.Debug("Renewed a cloud sandbox's deadline", "sandbox_id", string(u.Sandbox), "seconds", seconds)
	}
}
