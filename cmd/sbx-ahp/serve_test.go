package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/config"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
	"github.com/cdupuis/sbx-ahp/internal/testing/fakesbx"
	"github.com/cdupuis/sbx-ahp/internal/token"
)

// syncBuffer collects output and reports when a line containing want appears.
type syncBuffer struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	seen chan struct{}
	want string
	once sync.Once
}

func newSyncBuffer(want string) *syncBuffer {
	return &syncBuffer{seen: make(chan struct{}), want: want}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.want != "" && strings.Contains(b.buf.String(), b.want) {
		b.once.Do(func() { close(b.seen) })
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testEnv(t *testing.T) config.Env {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "config")
	return config.Env{Getenv: func(k string) string {
		if k == "HOME" {
			return filepath.Dir(dir)
		}
		return ""
	}, ConfigDir: dir}
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func claudeKits(t *testing.T) map[string][]byte {
	t.Helper()
	kits := map[string][]byte{}
	for stem, file := range map[string]string{"claude": "claude.yaml", "claude-acp": "claude-acp.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "internal", "kitacp", "testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		kits[stem] = b
	}
	return kits
}

type running struct {
	stderr *syncBuffer
	cancel context.CancelFunc
	code   chan int
}

func startServe(t *testing.T, env config.Env, factory clientFactory, args ...string) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{stderr: newSyncBuffer("sbx-ahp listening on"), cancel: cancel, code: make(chan int, 1)}
	go func() { r.code <- serve(ctx, args, env, factory, r.stderr) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.code:
		case <-time.After(20 * time.Second):
			t.Error("serve did not stop")
		}
		if t.Failed() {
			t.Logf("serve log:\n%s", r.stderr)
		}
	})
	select {
	case <-r.stderr.seen:
	case code := <-r.code:
		t.Fatalf("serve exited %d before listening:\n%s", code, r.stderr)
	case <-time.After(20 * time.Second):
		t.Fatalf("serve did not start:\n%s", r.stderr)
	}
	return r
}

func (r *running) stop(t *testing.T) int {
	t.Helper()
	r.cancel()
	select {
	case code := <-r.code:
		r.code <- code
		return code
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop")
		return -1
	}
}

func serveArgs(socket, dir string, extra ...string) []string {
	return append([]string{"--socket", socket, "--listen", "127.0.0.1:0", "--token-file", filepath.Join(dir, "token"), "--poll-interval", "500ms"}, extra...)
}

func TestServeRequiresAllowRemoteForWideBinds(t *testing.T) {
	d := fakesbx.New(t)
	socket := d.ServeUnix()
	dir := privateDir(t)
	var stderr bytes.Buffer
	args := []string{"--socket", socket, "--listen", "0.0.0.0:0", "--token-file", filepath.Join(dir, "token")}
	if code := serve(context.Background(), args, testEnv(t), defaultFactory, &stderr); code != exitUsage {
		t.Fatalf("exit %d, want 2: %s", code, stderr.String())
	}
	r := startServe(t, testEnv(t), defaultFactory, append(args, "--allow-remote")...)
	if !strings.Contains(r.stderr.String(), "without TLS") {
		t.Fatalf("no warning in:\n%s", r.stderr)
	}
	if code := r.stop(t); code != exitOK {
		t.Fatalf("shutdown exit %d", code)
	}
}

func TestServeFeatureCheck(t *testing.T) {
	d := fakesbx.New(t)
	socket := d.ServeUnix()
	dir := privateDir(t)
	d.RemoveFeature("process.interact")
	var stderr bytes.Buffer
	if code := serve(context.Background(), serveArgs(socket, dir), testEnv(t), defaultFactory, &stderr); code != exitFeatures {
		t.Fatalf("exit %d, want 3", code)
	}
	if !strings.Contains(stderr.String(), "does not serve process.interact") || !strings.Contains(stderr.String(), "It carries the agent's stdin") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}

	d = fakesbx.New(t)
	socket = d.ServeUnix()
	d.SetFeaturesStatus(http.StatusUnauthorized)
	stderr.Reset()
	if code := serve(context.Background(), serveArgs(socket, dir), testEnv(t), defaultFactory, &stderr); code != exitFeatures {
		t.Fatalf("exit %d, want 3", code)
	}
	if !strings.Contains(stderr.String(), "sbx login") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}

	d = fakesbx.New(t)
	socket = d.ServeUnix()
	d.SetFeaturesStatus(http.StatusNotFound)
	stderr.Reset()
	if code := serve(context.Background(), serveArgs(socket, dir), testEnv(t), defaultFactory, &stderr); code != exitFeatures {
		t.Fatalf("exit %d, want 3", code)
	}
	if !strings.Contains(stderr.String(), "does not serve its public API") || !strings.Contains(stderr.String(), "feature.public-api true") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}
}

func TestServeInstanceLock(t *testing.T) {
	d := fakesbx.New(t)
	socket := d.ServeUnix()
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Kits: claudeKits(t)})
	env := testEnv(t)
	startServe(t, env, defaultFactory, serveArgs(socket, privateDir(t))...)
	lists, signals := d.ProcessListRequests(), len(d.Signals())

	var stderr bytes.Buffer
	if code := serve(context.Background(), serveArgs(socket, privateDir(t)), env, defaultFactory, &stderr); code != exitLocked {
		t.Fatalf("second serve exit %d, want 4: %s", code, stderr.String())
	}
	if d.ProcessListRequests() != lists || len(d.Signals()) != signals {
		t.Fatal("the second serve touched processes before taking the lock")
	}
}

func TestServeKillsOrphans(t *testing.T) {
	d := fakesbx.New(t)
	socket := d.ServeUnix()
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Kits: claudeKits(t)})
	d.Programs = func(_ string, argv []string) fakesbx.Program {
		if argv[0] == "stubborn" {
			return func(p *fakesbx.Proc) int { select {} }
		}
		return nil
	}
	local, err := sbx.NewLocal(socket)
	if err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{{"sh"}, {"stubborn"}} {
		if _, err := local.Start(context.Background(), "s1", sbx.ProcessSpec{Argv: argv}); err != nil {
			t.Fatal(err)
		}
	}
	if got := d.Running("s1", sbx.LocalTag); len(got) != 2 {
		t.Fatalf("running before serve: %v", got)
	}
	startServe(t, testEnv(t), defaultFactory, serveArgs(socket, privateDir(t))...)
	if got := d.Running("s1", sbx.LocalTag); len(got) != 0 {
		t.Fatalf("orphans still running: %v", got)
	}
	var term, kill int
	for _, s := range d.Signals() {
		switch s.Signal {
		case "term":
			term++
		case "kill":
			kill++
		}
	}
	if term != 2 || kill != 1 {
		t.Fatalf("signals: %d term, %d kill; want 2 and 1", term, kill)
	}
}

func cloudFactory(d *fakesbx.Daemon) clientFactory {
	srv := d.ServeTLS()
	return clientFactory{
		newLocal: sbx.NewLocal,
		newCloud: func(cfg sbx.CloudConfig) (sbx.Client, error) {
			cfg.APIBaseURL, cfg.HTTPClient, cfg.StaticToken = srv.URL, srv.Client(), "t"
			return sbx.NewCloud(cfg)
		},
	}
}

func writePAT(t *testing.T) string {
	t.Helper()
	path := filepath.Join(privateDir(t), "pat")
	if err := os.WriteFile(path, []byte("dckr"+"_pat_"+strings.Repeat("y", 24)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestServeCloudCleansOnlyItsOwnProcesses(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "c1", Name: "remote", Kits: claudeKits(t)})
	factory := cloudFactory(d)
	env := testEnv(t)
	id, err := token.LoadOrCreateInstallationID(config.InstallationIDFile(env.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	mine, err := factory.newCloud(sbx.CloudConfig{Tag: sbx.CloudTag(id)})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := factory.newCloud(sbx.CloudConfig{Tag: sbx.CloudTag("another-machine")})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []sbx.Client{mine, theirs} {
		if _, err := c.Start(context.Background(), "c1", sbx.ProcessSpec{Argv: []string{"sh"}}); err != nil {
			t.Fatal(err)
		}
	}
	dir := privateDir(t)
	startServe(t, env, factory, "--local=false", "--cloud", "--cloud-username", "cd", "--cloud-pat-file", writePAT(t),
		"--listen", "127.0.0.1:0", "--token-file", filepath.Join(dir, "token"))
	if got := d.Running("c1", sbx.CloudTag(id)); len(got) != 0 {
		t.Fatalf("own cloud orphans still running: %v", got)
	}
	if got := d.Running("c1", sbx.CloudTag("another-machine")); len(got) != 1 {
		t.Fatalf("another installation's process was stopped: %v", got)
	}
}

func TestListJSON(t *testing.T) {
	d := fakesbx.New(t)
	socket := d.ServeUnix()
	two := claudeKits(t)
	other, err := os.ReadFile("../../internal/kitacp/testdata/other-acp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	two["other"] = other
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Kits: claudeKits(t)})
	d.AddSandbox(fakesbx.Sandbox{ID: "s2", Name: "two", Kits: two})
	d.AddSandbox(fakesbx.Sandbox{ID: "s3", Name: "three", Status: "stopped"})
	d.AddSandbox(fakesbx.Sandbox{ID: "c1", Name: "remote", Kits: claudeKits(t)})
	d.AddSandbox(fakesbx.Sandbox{ID: "dn", Name: "next", Kits: claudeKits(t), NoProcesses: true})
	env, factory, pat := testEnv(t), cloudFactory(d), writePAT(t)
	run := func(extra ...string) map[string]listEntry {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args := append([]string{"--json", "--socket", socket, "--cloud", "--cloud-username", "cd", "--cloud-pat-file", pat}, extra...)
		if code := list(context.Background(), args, env, factory, &stdout, &stderr); code != exitOK {
			t.Fatalf("list exit %d: %s", code, stderr.String())
		}
		var entries []listEntry
		if err := json.Unmarshal(stdout.Bytes(), &entries); err != nil {
			t.Fatalf("%v\n%s", err, stdout.String())
		}
		byID := map[string]listEntry{}
		for _, e := range entries {
			byID[e.ID] = e
		}
		return byID
	}
	byID := run()
	if e, listed := byID["local:dn"]; listed {
		t.Errorf("Docker Next sandbox listed without --all: %+v", e)
	}
	if e := run("--all")["local:dn"]; e.Exposed || !strings.Contains(e.Reason, "Docker Next") {
		t.Errorf("local:dn with --all %+v", e)
	}
	if e := byID["local:s1"]; !e.Exposed || e.Agent != "com.docker.kit/claude" || e.Kit != "claude-acp" || e.Reason != "" {
		t.Errorf("local:s1 %+v", e)
	}
	if e := byID["cloud:c1"]; !e.Exposed || e.Backend != "cloud" {
		t.Errorf("cloud:c1 %+v", e)
	}
	if e := byID["local:s2"]; e.Exposed || !strings.Contains(e.Reason, "declares ACP agents") {
		t.Errorf("local:s2 %+v", e)
	}
	if e := byID["local:s3"]; e.Exposed || !strings.Contains(e.Reason, "stopped") {
		t.Errorf("local:s3 %+v", e)
	}
}
