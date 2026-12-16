package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/config"
	"github.com/cdupuis/sbx-ahp/internal/runtimes"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
	"github.com/cdupuis/sbx-ahp/internal/token"
)

const (
	exitFeatures = 3
	exitLocked   = 4
	exitListen   = 5
	callTimeout  = 30 * time.Second
)

var requiredActions = []string{
	"sandbox.list", "sandbox.get", "process.exec", "process.start", "process.list", "process.signal", "process.interact",
}

// clientFactory builds the backends; tests replace the cloud constructor to
// reach a fake API.
type clientFactory struct {
	newLocal            func(socket string) (sbx.Client, error)
	newRunningOnlyLocal func(socket string) (sbx.Client, error)
	newCloud            func(cfg sbx.CloudConfig) (sbx.Client, error)
}

var defaultFactory = clientFactory{newLocal: sbx.NewLocal, newRunningOnlyLocal: sbx.NewRunningOnlyLocal, newCloud: sbx.NewCloud}

// backends builds the configured clients. It returns an exit code when it
// fails.
func (f clientFactory) backends(c config.Config, env config.Env, stderr io.Writer) ([]sbx.Client, int) {
	var clients []sbx.Client
	if c.Local {
		newLocal := f.newLocal
		if c.RunningOnly {
			newLocal = f.newRunningOnlyLocal
		}
		local, err := newLocal(c.Socket)
		if err != nil {
			fmt.Fprintf(stderr, "sbx-ahp: cannot reach the local sandbox daemon at %s: %v\n", socketDisplay(c.Socket, env), err)
			return nil, exitFeatures
		}
		clients = append(clients, local)
	}
	if c.Cloud {
		pat, err := token.LoadPAT(c.CloudPATFile)
		if err != nil {
			fmt.Fprintf(stderr, "sbx-ahp: cloud PAT file: %v\n", err)
			return nil, exitUsage
		}
		id, err := token.LoadOrCreateInstallationID(config.InstallationIDFile(env.ConfigDir))
		if err != nil {
			fmt.Fprintf(stderr, "sbx-ahp: installation id: %v\n", err)
			return nil, exitUsage
		}
		cloud, err := f.newCloud(sbx.CloudConfig{Username: c.CloudUsername, PAT: pat, Tag: sbx.CloudTag(id)})
		if err != nil {
			fmt.Fprintf(stderr, "sbx-ahp: cannot configure Docker Sandboxes cloud: %v\n", err)
			return nil, exitUsage
		}
		clients = append(clients, cloud)
	}
	return clients, exitOK
}

// socketDisplay names the daemon socket the SDK uses.
func socketDisplay(socket string, env config.Env) string {
	if socket != "" {
		return socket
	}
	home := ""
	if env.Getenv != nil {
		home = env.Getenv("HOME")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library/Application Support/com.docker.sandboxes/sandboxes/sandboxd/sandboxd.sock")
	}
	state := ""
	if env.Getenv != nil {
		state = env.Getenv("XDG_STATE_HOME")
	}
	if state == "" {
		state = filepath.Join(home, ".local/state")
	}
	return filepath.Join(state, "sandboxes/sandboxes/sandboxd/sandboxd.sock")
}

// checkFeatures verifies every backend serves what sbx-ahp needs.
func checkFeatures(ctx context.Context, clients []sbx.Client, c config.Config, env config.Env, stderr io.Writer) int {
	for _, client := range clients {
		fctx, cancel := context.WithTimeout(ctx, callTimeout)
		served, err := client.Features(fctx)
		cancel()
		local := client.Backend() == "local"
		if err != nil {
			switch {
			case c.RunningOnly && errors.Is(err, sbx.ErrAPINotServed):
				fmt.Fprintf(stderr, "sbx-ahp: the local sandbox daemon at %s does not serve the running-only process API.\n", socketDisplay(c.Socket, env))
			case local && errors.Is(err, sbx.ErrAPINotServed):
				fmt.Fprintf(stderr, "sbx-ahp: the local sandbox daemon at %s does not serve its public API, which sbx-ahp needs.\n", socketDisplay(c.Socket, env))
				printPublicAPISettings(stderr)
			case local:
				fmt.Fprintf(stderr, "sbx-ahp: cannot read the features of the local sandbox daemon at %s: %v\n", socketDisplay(c.Socket, env), err)
				fmt.Fprintln(stderr, "Is sbx running and signed in? Run `sbx login`, then start sbx-ahp again.")
			default:
				fmt.Fprintf(stderr, "sbx-ahp: cannot read the features of Docker Sandboxes cloud: %v\n", err)
				fmt.Fprintf(stderr, "Check --cloud-username and the personal access token in %s, then start sbx-ahp again.\n", c.CloudPATFile)
			}
			return exitFeatures
		}
		required := requiredActions
		if !local {
			required = append(append([]string{}, requiredActions...), "sandbox.renew_timeout")
		}
		for _, action := range required {
			if served[action] {
				continue
			}
			if local {
				fmt.Fprintf(stderr, "sbx-ahp: the local sandbox daemon does not serve %s, which sbx-ahp needs.\n", action)
				if action == "process.interact" {
					fmt.Fprintln(stderr, "It carries the agent's stdin and stdout and every terminal.")
				}
				printPublicAPISettings(stderr)
			} else {
				fmt.Fprintf(stderr, "sbx-ahp: Docker Sandboxes cloud does not serve %s, which sbx-ahp needs.\n", action)
			}
			return exitFeatures
		}
	}
	return exitOK
}

func printPublicAPISettings(w io.Writer) {
	fmt.Fprintln(w, "sbx-ahp was built and tested against sbx v0.56.0 with its public API enabled:")
	fmt.Fprintln(w, "  sbx settings set platform.allowExperimentalFeatures true")
	fmt.Fprintln(w, "  sbx settings set feature.public-api true")
	fmt.Fprintln(w, "  sbx daemon restart")
}

// killOrphans stops the tagged processes a previous instance left in every
// running sandbox: term, then kill after two seconds.
func killOrphans(ctx context.Context, clients []sbx.Client, log *slog.Logger) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	killed := 0
	for _, client := range clients {
		lctx, cancel := context.WithTimeout(ctx, callTimeout)
		list, err := client.List(lctx)
		cancel()
		if err != nil {
			log.Warn("Could not list sandboxes to clean up orphaned processes", "backend", client.Backend(), "error", err)
			continue
		}
		for _, sb := range list {
			if sb.Status != sbx.StatusRunning {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				n := killTagged(ctx, client, sb.ID, log)
				mu.Lock()
				killed += n
				mu.Unlock()
			}()
		}
	}
	wg.Wait()
	if killed > 0 {
		log.Info("Stopped processes left by an earlier sbx-ahp", "count", killed)
	}
}

func killTagged(ctx context.Context, client sbx.Client, id string, log *slog.Logger) int {
	list := func() []sbx.Process {
		c, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		procs, err := client.TaggedRunning(c, id)
		if err != nil {
			log.Warn("Could not list orphaned processes", "backend", client.Backend(), "sandbox_id", id, "error", err)
		}
		return procs
	}
	signal := func(procs []sbx.Process, sig sbx.Signal) {
		for _, p := range procs {
			c, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := p.Signal(c, sig); err != nil {
				log.Debug("Could not signal an orphaned process", "sandbox_id", id, "process", p.ID(), "signal", string(sig), "error", err)
			}
			cancel()
		}
	}
	procs := list()
	if len(procs) == 0 {
		return 0
	}
	signal(procs, sbx.SignalTerm)
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return len(procs)
	}
	signal(list(), sbx.SignalKill)
	return len(procs)
}

// catalogBackends pairs each client with its poll interval.
func catalogBackends(clients []sbx.Client, c config.Config) []catalog.Backend {
	var out []catalog.Backend
	for _, client := range clients {
		interval := c.PollInterval
		if client.Backend() == "cloud" {
			interval = c.CloudPollInterval
		}
		out = append(out, catalog.Backend{Client: client, PollInterval: interval})
	}
	return out
}

func newLogger(c config.Config, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: c.LogLevel}
	if c.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

func wakeBackends(c config.Config) map[string]bool {
	return map[string]bool{"local": c.WakeLocal, "cloud": c.WakeCloud}
}

// catalogOptions are the options `serve` and `list` share. Only the local
// daemon can hold sandboxes on a runtime that cannot keep processes running.
func catalogOptions(clients []sbx.Client, c config.Config, env config.Env, log *slog.Logger) catalog.Options {
	store, err := runtimes.Open(config.RuntimesFile(env.ConfigDir))
	if err != nil {
		log.Warn("Could not read the remembered sandbox runtimes; probing sandboxes again", "error", err)
	}
	return catalog.Options{
		Backends: catalogBackends(clients, c),
		Filter:   c.Sandboxes,
		Logger:   log,
		Wake:     wakeBackends(c),
		Probe:    map[string]bool{"local": true},
		Runtimes: store,
	}
}
