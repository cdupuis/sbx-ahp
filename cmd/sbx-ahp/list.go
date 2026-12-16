package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"text/tabwriter"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/config"
)

func runList(args []string, stdout, stderr io.Writer) int {
	return list(context.Background(), args, processEnv(), defaultFactory, stdout, stderr)
}

type listEntry struct {
	Name    string `json:"name"`
	ID      string `json:"id"`
	Backend string `json:"backend"`
	Status  string `json:"status"`
	Exposed bool   `json:"exposed"`
	Agent   string `json:"agent,omitempty"`
	Kit     string `json:"kit,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func list(ctx context.Context, args []string, env config.Env, factory clientFactory, stdout, stderr io.Writer) int {
	c, err := config.ParseList(args, env, stderr)
	if err != nil {
		return usageError(stderr, err)
	}
	clients, code := factory.backends(c, env, stderr)
	if code != exitOK {
		return code
	}
	if code := checkFeatures(ctx, clients, c, env, stderr); code != exitOK {
		return code
	}
	cat := catalog.New(catalog.Options{Backends: catalogBackends(clients, c), Filter: c.Sandboxes, Logger: slog.New(slog.DiscardHandler), Wake: wakeBackends(c)})
	cat.PollOnce(ctx, initialDiscovery)
	entries := []listEntry{}
	for _, e := range cat.Entries() {
		le := listEntry{Name: e.Name, ID: string(e.ID), Backend: e.ID.Backend(), Status: string(e.Status), Exposed: e.Exposed}
		switch a := e.Agent.(type) {
		case catalog.Ready:
			if e.Exposed {
				le.Agent, le.Kit = a.Launch.Agent, a.Launch.Kit
			} else {
				le.Reason = e.Reason
			}
		case catalog.Asleep:
			le.Agent, le.Kit, le.Reason = a.Agent, a.Kit, e.Reason
		default:
			le.Reason = e.Reason
		}
		entries = append(entries, le)
	}
	if c.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(entries)
		return exitOK
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tSTATUS\tAGENT\tEXPOSED")
	for _, e := range entries {
		exposed := "yes"
		switch {
		case !e.Exposed:
			exposed = "no: " + e.Reason
		case e.Reason != "":
			exposed = "yes: " + e.Reason
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Name, e.ID, e.Status, e.Agent, exposed)
	}
	_ = tw.Flush()
	return exitOK
}
