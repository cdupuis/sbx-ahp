package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/cdupuis/sbx-ahp/internal/browse"
	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/config"
	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/instance"
	"github.com/cdupuis/sbx-ahp/internal/keepalive"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
	"github.com/cdupuis/sbx-ahp/internal/server"
	"github.com/cdupuis/sbx-ahp/internal/session"
	"github.com/cdupuis/sbx-ahp/internal/terminal"
	"github.com/cdupuis/sbx-ahp/internal/token"
)

const (
	tokenCheckInterval = 2 * time.Second
	initialDiscovery   = 30 * time.Second
	shutdownLimit      = 15 * time.Second
)

func resolveHost(host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(context.Background(), "ip", host)
}

func runServe(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, args, processEnv(), defaultFactory, stderr)
}

// serve runs the gateway until ctx ends.
func serve(ctx context.Context, args []string, env config.Env, factory clientFactory, stderr io.Writer) int {
	c, err := config.ParseServe(args, env, stderr)
	if err != nil {
		return usageError(stderr, err)
	}
	if err := config.CheckListen(c.Listen, c.AllowRemote, resolveHost); err != nil {
		fmt.Fprintf(stderr, "sbx-ahp: %v\n", err)
		return exitUsage
	}
	log := newLogger(c, stderr)
	slog.SetDefault(log)

	lock, err := instance.Acquire(config.LockFile(env.ConfigDir))
	if err != nil {
		fmt.Fprintf(stderr, "sbx-ahp: %v\n", err)
		if errors.Is(err, instance.ErrHeld) {
			return exitLocked
		}
		return exitInternal
	}
	defer lock.Release()

	tok, err := token.LoadOrCreate(c.TokenFile)
	if err != nil {
		fmt.Fprintf(stderr, "sbx-ahp: token file: %v\n", err)
		return exitUsage
	}
	var tlsConfig *tls.Config
	if c.TLSCert != "" {
		if tlsConfig, err = loadTLS(c.TLSCert, c.TLSKey, time.Now()); err != nil {
			fmt.Fprintf(stderr, "sbx-ahp: TLS: %v\n", err)
			return exitUsage
		}
	}
	clients, code := factory.backends(c, env, stderr)
	if code != exitOK {
		return code
	}
	if code := checkFeatures(ctx, clients, c, env, stderr); code != exitOK {
		return code
	}
	log.Info("Starting sbx-ahp", "listen", c.Listen, "socket", socketDisplay(c.Socket, env), "token_file", c.TokenFile,
		"sandboxes", c.Sandboxes, "local", c.Local, "cloud", c.Cloud, "allow_query_token", c.AllowQueryToken, "tls", tlsConfig != nil)
	if c.AllowRemote && tlsConfig == nil {
		log.Warn("listening on " + c.Listen + " without TLS; anyone who can reach it and holds the token controls the exposed sandboxes")
	}
	killOrphans(ctx, clients, log)

	byBackend := map[string]sbx.Client{}
	for _, client := range clients {
		byBackend[client.Backend()] = client
	}
	launcher := &session.Launcher{Clients: byBackend, Version: readBuild().version, Logger: log}
	terminals := &terminal.Starter{Clients: byBackend, Logger: log}
	var h *host.Host
	catOpts := catalogOptions(clients, c, env, log)
	catOpts.Publish = func(list []catalog.Sandbox) { h.SetSandboxes(list) }
	cat := catalog.New(catOpts)
	hostCtx, stopHost := context.WithCancel(context.Background())
	defer stopHost()
	h = host.New(host.Options{
		Logger:                 log,
		Version:                readBuild().version,
		RunningOnly:            c.RunningOnly,
		MaxSessionsPerSandbox:  c.MaxSessionsPerSandbox,
		MaxTerminalsPerSandbox: c.MaxTerminalsPerSandbox,
		Launcher:               launcher,
		Terminals:              terminals,
		Browser:                &browse.Browser{Clients: byBackend},
		Waker:                  cat,
	})
	launcher.Host = h
	terminals.Host = h
	go h.Run(hostCtx)

	cat.PollOnce(ctx, initialDiscovery)
	catCtx, stopCatalog := context.WithCancel(context.Background())
	defer stopCatalog()
	go cat.Run(catCtx)
	for _, client := range clients {
		if client.Backend() == "cloud" {
			go keepalive.Run(catCtx, keepalive.Options{
				Client: client, Usage: h, Keepalive: c.CloudKeepalive, IdleLimit: c.CloudIdleLimit, Logger: log,
			})
		}
	}

	tokens := server.NewTokenStore(tok)
	srv := server.New(server.Options{Host: h, Tokens: tokens, AllowOrigins: c.AllowOrigins, AllowQueryToken: c.AllowQueryToken, MaxClients: c.MaxClients, Logger: log})
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		fmt.Fprintf(stderr, "sbx-ahp: cannot listen on %s: %v\n", c.Listen, err)
		return exitListen
	}
	scheme := "ws"
	if tlsConfig != nil {
		listener, scheme = tls.NewListener(listener, tlsConfig), "wss"
	}
	go server.WatchToken(catCtx, c.TokenFile, tokenCheckInterval, tokens, log, func(reason string) {
		h.CloseAll(websocket.StatusPolicyViolation, reason)
	})
	httpServer := srv.HTTPServer()
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(listener) }()
	fmt.Fprintf(stderr, "sbx-ahp listening on %s://%s/ahp; token in %s (print it with `sbx-ahp token`)\n", scheme, listener.Addr(), c.TokenFile)

	select {
	case <-ctx.Done():
	case err := <-served:
		log.Error("HTTP server stopped", "error", err)
		return exitInternal
	}
	log.Info("Shutting down")
	finished := make(chan struct{})
	go func() {
		_ = httpServer.Close()
		h.CloseAll(websocket.StatusGoingAway, "sbx-ahp is shutting down")
		stopCatalog()
		h.Shutdown()
		var stopped sync.WaitGroup
		stopped.Go(launcher.Shutdown)
		stopped.Go(terminals.Shutdown)
		stopped.Wait()
		srv.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return exitOK
	case <-time.After(shutdownLimit):
		log.Error("Shutdown took too long; exiting")
		return exitInternal
	}
}

const maxPEM = 1 << 20

// loadTLS reads a certificate chain and its key. The key must belong to the
// current user and grant nothing to others.
func loadTLS(certFile, keyFile string, now time.Time) (*tls.Config, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, err
	}
	if len(certPEM) > maxPEM {
		return nil, fmt.Errorf("%s is larger than 1 MiB", certFile)
	}
	keyPEM, err := token.ReadOwn(keyFile, maxPEM)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%s and %s: %w", certFile, keyFile, err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", certFile, err)
	}
	if now.After(leaf.NotAfter) {
		return nil, fmt.Errorf("%s expired on %s", certFile, leaf.NotAfter.Format(time.DateOnly))
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}, nil
}
