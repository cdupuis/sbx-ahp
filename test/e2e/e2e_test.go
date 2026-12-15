//go:build e2e

// Package e2e runs sbx-ahp against the real Docker Sandboxes daemon, and
// against the cloud API when SBX_AHP_E2E_CLOUD_USERNAME and
// SBX_AHP_E2E_CLOUD_PAT_FILE are set. It reaches sandboxes only through the
// SDK. Run it with: go test -tags e2e -timeout 15m ./test/e2e/...
package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	sandbox "github.com/docker/sandbox-sdk/go"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

const (
	kitDir   = "/usr/share/sandbox/kit/sbx-ahp-e2e"
	agentDir = "/tmp/sbx-ahp-e2e"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(strings.TrimSpace(string(out)))
}

func randomName() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "sbx-ahp-e2e-" + hex.EncodeToString(b)
}

type backend struct {
	name      string
	client    *sandbox.Client
	serveArgs []string
	createOps []sandbox.CreateOption
}

func localBackend(t *testing.T) backend {
	t.Helper()
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/dev/kvm"); err != nil {
			t.Skip("Linux without /dev/kvm cannot run sandboxes")
		}
	}
	c, err := sandbox.NewLocalClient()
	if err != nil {
		t.Skipf("no local sandbox daemon: %v", err)
	}
	return backend{name: "local", client: c}
}

func cloudBackend(t *testing.T) backend {
	t.Helper()
	user, patFile := os.Getenv("SBX_AHP_E2E_CLOUD_USERNAME"), os.Getenv("SBX_AHP_E2E_CLOUD_PAT_FILE")
	if user == "" || patFile == "" {
		t.Skip("set SBX_AHP_E2E_CLOUD_USERNAME and SBX_AHP_E2E_CLOUD_PAT_FILE to run the cloud end-to-end test")
	}
	pat, err := os.ReadFile(patFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := sandbox.NewCloudClient(sandbox.PATAuth(user, strings.TrimSpace(string(pat))))
	if err != nil {
		t.Fatal(err)
	}
	return backend{
		name: "cloud", client: c,
		serveArgs: []string{"--local=false", "--cloud", "--cloud-username", user, "--cloud-pat-file", patFile, "--cloud-poll-interval", "2s"},
		createOps: []sandbox.CreateOption{sandbox.WithTimeout(30 * time.Minute), sandbox.WithOnTimeout(sandbox.OnTimeoutDelete)},
	}
}

func TestLocal(t *testing.T) { run(t, localBackend(t)) }

func TestCloud(t *testing.T) { run(t, cloudBackend(t)) }

// gateway is a running sbx-ahp serve.
type gateway struct {
	cmd   *exec.Cmd
	url   string
	token string
	done  chan error
	log   *strings.Builder
}

func startGateway(t *testing.T, bin, tokenFile, name string, extra []string) *gateway {
	t.Helper()
	args := append([]string{"serve", "--listen", "127.0.0.1:0", "--sandbox", name, "--token-file", tokenFile, "--log-level", "debug"}, extra...)
	cmd := exec.Command(bin, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	g := &gateway{cmd: cmd, done: make(chan error, 1), log: &strings.Builder{}}
	lines := make(chan string, 1024)
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	go func() { g.done <- cmd.Wait() }()
	listen := regexp.MustCompile(`listening on (ws://\S+/ahp)`)
	timeout := time.After(2 * time.Minute)
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				err := <-g.done
				var exit *exec.ExitError
				if errors.As(err, &exit) && exit.ExitCode() == 4 {
					t.Skipf("another sbx-ahp serve holds the instance lock; stop it to run the end-to-end test")
				}
				t.Fatalf("sbx-ahp serve exited: %v\n%s", err, g.log)
			}
			g.log.WriteString(line + "\n")
			if m := listen.FindStringSubmatch(line); m != nil {
				g.url = m[1]
				go func() {
					for line := range lines {
						g.log.WriteString(line + "\n")
					}
				}()
				tok, err := exec.Command(bin, "token", "--token-file", tokenFile).Output()
				if err != nil {
					t.Fatal(err)
				}
				g.token = strings.TrimSpace(string(tok))
				return g
			}
		case <-timeout:
			_ = cmd.Process.Kill()
			t.Fatalf("sbx-ahp serve did not start:\n%s", g.log)
		}
	}
}

func (g *gateway) stop(sig syscall.Signal) {
	_ = g.cmd.Process.Signal(sig)
	select {
	case <-g.done:
	case <-time.After(20 * time.Second):
		_ = g.cmd.Process.Kill()
		<-g.done
	}
}

// runAsRoot runs a shell script in the sandbox as root with stdin, through
// a started process because exec takes no stdin.
func runAsRoot(ctx context.Context, sb *sandbox.Sandbox, script string, stdin io.Reader) error {
	cmd := sb.Command("sh", "-c", script)
	cmd.User = "root"
	p, err := cmd.Start(ctx)
	if err != nil {
		return err
	}
	a, err := p.Attach(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	stdout, stderr := a.Streams()
	errOut := make(chan string, 1)
	go func() { b, _ := io.ReadAll(stderr); errOut <- string(b) }()
	go func() { _, _ = io.Copy(io.Discard, stdout) }()
	if stdin != nil {
		if _, err := io.Copy(a.Stdin(), stdin); err != nil {
			return err
		}
	}
	a.Stdin().Close()
	exit, err := a.Wait()
	if err != nil {
		return err
	}
	if exit.ExitCode != 0 {
		return fmt.Errorf("exit %d: %s", exit.ExitCode, <-errOut)
	}
	return nil
}

func run(t *testing.T, b backend) {
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	root := moduleRoot(t)
	tmp := t.TempDir()

	features, err := b.client.Features.Get(ctx)
	if err != nil {
		if strings.Contains(err.Error(), "not signed in") || errors.Is(err, sandbox.ErrUnauthenticated) {
			t.Skipf("sign in first (sbx login): %v", err)
		}
		t.Fatalf("features: %v", err)
	}
	for _, action := range []string{"sandbox.create", "sandbox.delete", "process.exec", "process.start", "process.interact"} {
		if !features.Actions[action].Served {
			t.Skipf("the %s deployment does not serve %s; turn on its public API", b.name, action)
		}
	}

	bin := filepath.Join(tmp, "sbx-ahp")
	build := exec.Command("go", "build", "-o", bin, "./cmd/sbx-ahp")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build sbx-ahp: %v\n%s", err, out)
	}

	name := randomName()
	tokenFile := filepath.Join(tmp, "private", "token")
	gw := startGateway(t, bin, tokenFile, name, b.serveArgs)
	defer func() { gw.stop(syscall.SIGTERM) }()

	opts := append([]sandbox.CreateOption{sandbox.WithDisplayName(name)}, b.createOps...)
	if kit := os.Getenv("SBX_AHP_E2E_KIT"); kit != "" {
		opts = append(opts, sandbox.WithKit(kit))
	}
	sb, err := b.client.Sandboxes.Create(ctx, opts...)
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Logf("created %s sandbox %s (%s)", b.name, name, sb.ID())
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer dcancel()
		if err := sb.Delete(dctx); err != nil {
			t.Errorf("delete sandbox %s: %v", name, err)
		}
	}()

	res, err := sb.Command("uname", "-m").Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[strings.TrimSpace(string(res.Stdout))]
	if arch == "" {
		t.Fatalf("unknown sandbox architecture %q", res.Stdout)
	}
	agentBin := filepath.Join(tmp, "fake-acp-agent")
	build = exec.Command("go", "build", "-o", agentBin, "./cmd/fake-acp-agent")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake-acp-agent: %v\n%s", err, out)
	}
	descriptor, err := os.Open(filepath.Join(root, "test/e2e/kit/spec.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer descriptor.Close()
	if err := runAsRoot(ctx, sb, "mkdir -p "+kitDir+" && cat > "+kitDir+"/kit.yaml", descriptor); err != nil {
		t.Fatalf("stage the kit descriptor as root (unverified: the API may not allow user root): %v", err)
	}
	agent, err := os.Open(agentBin)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	if err := runAsRoot(ctx, sb, "mkdir -p "+agentDir+" && cat > "+agentDir+"/fake-acp-agent && chmod 755 "+agentDir+"/fake-acp-agent", agent); err != nil {
		t.Fatalf("copy the agent: %v", err)
	}
	pwd, err := sb.Command("pwd").Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defaultCwd := strings.TrimSpace(string(pwd.Stdout))

	sandboxID := b.name + ":" + sb.ID()
	provider := providerOf(sandboxID)
	c := connect(t, gw)
	waitForAgent(t, c, provider)

	t.Run("10.14 discovery", func(t *testing.T) {
		args := append([]string{"list", "--json", "--sandbox", name}, listArgs(b.serveArgs)...)
		out, err := exec.Command(bin, args...).Output()
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var entries []struct {
			ID, Agent string
			Exposed   bool
		}
		if err := json.Unmarshal(out, &entries); err != nil || len(entries) != 1 {
			t.Fatalf("list output %s", out)
		}
		if !entries[0].Exposed || entries[0].Agent != "com.docker.kit/fake-acp" {
			t.Fatalf("entry %+v", entries[0])
		}
	})

	t.Run("10.15 chat and terminal", func(t *testing.T) {
		s := c.ready(t, provider)
		st := c.sessionState(t, s)
		wantDir := "file:///sandboxes/" + sandboxID + defaultCwd
		if len(st.WorkingDirectories) != 1 || st.WorkingDirectories[0] != wantDir {
			t.Errorf("workingDirectories %v, want %s", st.WorkingDirectories, wantDir)
		}
		if got := c.turn(t, s, "echo hello"); got != "hello" {
			t.Errorf("echo answered %q", got)
		}
		if got := c.turn(t, s, "env"); got != "PATH set, SBX_AHP_E2E=1" {
			t.Errorf("env answered %q", got)
		}
		turnID := c.prompt(t, s, "permission")
		ready := c.action(t, s.chat, ahptypes.ActionTypeChatToolCallReady).Action.Value.(*ahptypes.ChatToolCallReadyAction)
		opt := "allow-once"
		c.dispatch(t, s.chat, &ahptypes.ChatToolCallConfirmedAction{Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: turnID,
			ToolCallId: ready.ToolCallId, Approved: true, SelectedOptionId: &opt})
		c.waitEnd(t, s, turnID)
		if got := lastText(c.chatState(t, s)); got != "allow-once" {
			t.Errorf("permission answered %q", got)
		}
		turnID = c.prompt(t, s, "slow")
		c.action(t, s.chat, ahptypes.ActionTypeChatDelta)
		c.dispatch(t, s.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: turnID})

		cwd := "file:///sandboxes/" + sandboxID + "/"
		uri := "ahp-terminal:/e2e"
		claim := ahptypes.TerminalClaim{Value: &ahptypes.TerminalClientClaim{Kind: ahptypes.TerminalClaimKindClient, ClientId: "e2e"}}
		if err := c.Request(context.Background(), "createTerminal", ahptypes.CreateTerminalParams{Channel: uri, Claim: claim, Cwd: &cwd}, nil); err != nil {
			t.Fatal(err)
		}
		c.AttachSubscription(uri)
		var raw json.RawMessage
		if err := c.Request(context.Background(), "subscribe", ahptypes.SubscribeParams{Channel: uri}, &raw); err != nil {
			t.Fatal(err)
		}
		c.dispatch(t, uri, &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "echo mar''ker; exit 7\r"})
		var output strings.Builder
		for {
			env := c.action(t, uri, ahptypes.ActionTypeTerminalData, ahptypes.ActionTypeTerminalExited)
			if d, ok := env.Action.Value.(*ahptypes.TerminalDataAction); ok {
				output.WriteString(d.Data)
				continue
			}
			code := env.Action.Value.(*ahptypes.TerminalExitedAction).ExitCode
			if code == nil || *code != 7 {
				t.Errorf("terminal exit %v", code)
			}
			break
		}
		if !strings.Contains(output.String(), "marker") {
			t.Errorf("terminal output %q", output.String())
		}
	})

	t.Run("10.16 cleanup after a crash", func(t *testing.T) {
		s := c.ready(t, provider)
		c.prompt(t, s, "slow")
		c.action(t, s.chat, ahptypes.ActionTypeChatDelta)
		uri := "ahp-terminal:/crash"
		cwd := "file:///sandboxes/" + sandboxID + "/"
		claim := ahptypes.TerminalClaim{Value: &ahptypes.TerminalClientClaim{Kind: ahptypes.TerminalClaimKindClient, ClientId: "e2e"}}
		if err := c.Request(context.Background(), "createTerminal", ahptypes.CreateTerminalParams{Channel: uri, Claim: claim, Cwd: &cwd}, nil); err != nil {
			t.Fatal(err)
		}
		gw.stop(syscall.SIGKILL)
		gw = startGateway(t, bin, tokenFile, name, b.serveArgs)
		c2 := connect(t, gw)
		waitForAgent(t, c2, provider)
		var running []string
		for p, err := range sb.ListProcesses(ctx, sandbox.ProcessListOptions{Status: sandbox.ProcessStatusRunning}) {
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(p.Info().Tag, "sbx-ahp") {
				running = append(running, p.ID()+" "+p.Info().Label)
			}
		}
		if len(running) > 0 {
			t.Fatalf("processes left running after restart: %v", running)
		}
	})
}

// providerOf mirrors the gateway's provider ids: lowercase letters and digits.
func providerOf(sandboxID string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return -1
	}, sandboxID)
}

// listArgs keeps the backend flags list takes.
func listArgs(serveArgs []string) []string {
	var out []string
	for i := 0; i < len(serveArgs); i++ {
		switch serveArgs[i] {
		case "--cloud-username", "--cloud-pat-file":
			out = append(out, serveArgs[i], serveArgs[i+1])
			i++
		case "--local=false", "--cloud":
			out = append(out, serveArgs[i])
		case "--cloud-poll-interval":
			i++
		}
	}
	return out
}

type client struct {
	*ahp.Client
	events *ahp.EventStream
}

func connect(t *testing.T, gw *gateway) *client {
	t.Helper()
	tr, err := ahpws.Connect(context.Background(), gw.url, ahpws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + gw.token}}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := ahp.DefaultConfig()
	cfg.SubscriptionBuffer = 1 << 16
	cfg.DefaultRequestTimeout = time.Minute
	c, err := ahp.Connect(context.Background(), tr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Shutdown(context.Background()) })
	if _, err := c.Initialize(context.Background(), "e2e", []string{ahptypes.ProtocolVersion}, []string{ahptypes.RootResourceURI}); err != nil {
		t.Fatal(err)
	}
	c.AttachSubscription(ahptypes.RootResourceURI)
	return &client{Client: c, events: c.Events()}
}

func waitForAgent(t *testing.T, c *client, provider string) {
	t.Helper()
	res, _, err := c.Subscribe(context.Background(), ahptypes.RootResourceURI)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range res.Snapshot.State.Root.Agents {
		if a.Provider == provider {
			return
		}
	}
	c.next(t, 5*time.Minute, func(ev ahp.ClientEvent) bool {
		a, ok := ev.Event.(ahp.SubscriptionEventAction)
		if !ok {
			return false
		}
		changed, ok := a.Envelope.Action.Value.(*ahptypes.RootAgentsChangedAction)
		if !ok {
			return false
		}
		for _, agent := range changed.Agents {
			if agent.Provider == provider {
				return true
			}
		}
		return false
	})
}

func (c *client) next(t *testing.T, timeout time.Duration, match func(ahp.ClientEvent) bool) ahp.ClientEvent {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-c.events.Events():
			if !ok {
				t.Fatal("event stream closed")
			}
			if match(ev) {
				return ev
			}
		case <-timer.C:
			t.Fatal("timed out waiting for an event")
		}
	}
}

func typeOf(e ahptypes.ActionEnvelope) ahptypes.ActionType {
	b, _ := json.Marshal(e.Action)
	var probe struct {
		Type ahptypes.ActionType `json:"type"`
	}
	_ = json.Unmarshal(b, &probe)
	return probe.Type
}

func (c *client) action(t *testing.T, channel string, types ...ahptypes.ActionType) ahptypes.ActionEnvelope {
	t.Helper()
	ev := c.next(t, 2*time.Minute, func(ev ahp.ClientEvent) bool {
		a, ok := ev.Event.(ahp.SubscriptionEventAction)
		if !ok || a.Envelope.Channel != channel {
			return false
		}
		for _, want := range types {
			if typeOf(a.Envelope) == want {
				return true
			}
		}
		return false
	})
	return ev.Event.(ahp.SubscriptionEventAction).Envelope
}

type session struct{ uri, chat string }

var seq int

func (c *client) ready(t *testing.T, provider string) session {
	t.Helper()
	seq++
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", seq)
	s := session{uri: "ahp-session:/" + id, chat: "ahp-chat:/" + id}
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{Channel: s.uri, Provider: &provider}, nil); err != nil {
		t.Fatal(err)
	}
	res, _, err := c.Subscribe(context.Background(), s.uri)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Subscribe(context.Background(), s.chat); err != nil {
		t.Fatal(err)
	}
	if res.Snapshot.State.Session.Lifecycle == ahptypes.SessionLifecycleCreating {
		env := c.action(t, s.uri, ahptypes.ActionTypeSessionReady, ahptypes.ActionTypeSessionCreationFailed)
		if f, ok := env.Action.Value.(*ahptypes.SessionCreationFailedAction); ok {
			t.Fatalf("session failed: %s: %s", f.Error.ErrorType, f.Error.Message)
		}
	}
	return s
}

func (c *client) dispatch(t *testing.T, channel string, a any) {
	t.Helper()
	b, _ := json.Marshal(a)
	var action ahptypes.StateAction
	if err := json.Unmarshal(b, &action); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Dispatch(context.Background(), channel, action); err != nil {
		t.Fatal(err)
	}
}

func (c *client) prompt(t *testing.T, s session, text string) string {
	t.Helper()
	seq++
	turnID := fmt.Sprintf("turn-%d", seq)
	c.dispatch(t, s.chat, &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: turnID,
		StartedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Message:   ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}})
	return turnID
}

func (c *client) waitEnd(t *testing.T, s session, turnID string) ahptypes.ActionEnvelope {
	t.Helper()
	for {
		env := c.action(t, s.chat, ahptypes.ActionTypeChatTurnComplete, ahptypes.ActionTypeChatError, ahptypes.ActionTypeChatTurnCancelled, ahptypes.ActionTypeChatTurnStarted)
		b, _ := json.Marshal(env.Action)
		var probe struct {
			TurnID string `json:"turnId"`
		}
		_ = json.Unmarshal(b, &probe)
		if probe.TurnID != turnID {
			continue
		}
		if typeOf(env) == ahptypes.ActionTypeChatTurnStarted {
			if env.RejectionReason != nil {
				t.Fatalf("turn refused: %s", *env.RejectionReason)
			}
			continue
		}
		return env
	}
}

func (c *client) turn(t *testing.T, s session, text string) string {
	t.Helper()
	c.waitEnd(t, s, c.prompt(t, s, text))
	return lastText(c.chatState(t, s))
}

func (c *client) chatState(t *testing.T, s session) *ahptypes.ChatState {
	t.Helper()
	res, _, err := c.Subscribe(context.Background(), s.chat)
	if err != nil {
		t.Fatal(err)
	}
	return res.Snapshot.State.Chat
}

func (c *client) sessionState(t *testing.T, s session) *ahptypes.SessionState {
	t.Helper()
	res, _, err := c.Subscribe(context.Background(), s.uri)
	if err != nil {
		t.Fatal(err)
	}
	return res.Snapshot.State.Session
}

func lastText(chat *ahptypes.ChatState) string {
	if len(chat.Turns) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range chat.Turns[len(chat.Turns)-1].ResponseParts {
		if m, ok := p.Value.(*ahptypes.MarkdownResponsePart); ok {
			b.WriteString(m.Content)
		}
	}
	return b.String()
}
