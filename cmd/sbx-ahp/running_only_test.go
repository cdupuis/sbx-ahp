package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/testing/fakesbx"
)

func TestRunningOnlyRequiresDaemonAdmission(t *testing.T) {
	d := fakesbx.New(t)
	var stderr bytes.Buffer
	if code := serve(context.Background(), serveArgs(d.ServeUnix(), privateDir(t), "--running-only"), testEnv(t), defaultFactory, &stderr); code != exitFeatures {
		t.Fatalf("exit %d, want %d: %s", code, exitFeatures, &stderr)
	}
	if !strings.Contains(stderr.String(), "does not serve the running-only process API") {
		t.Fatalf("missing admission error: %s", &stderr)
	}
}

func TestRunningOnlyGatewayRefusesSandboxThatStopsAfterDiscovery(t *testing.T) {
	g := startGatewayWithPolicy(t, true, fakesbx.Sandbox{
		ID: "one", Name: "one", Kits: claudeKits(t), StopBeforeCommand: "claude-agent-acp",
	})
	c := g.client("stopped-after-discovery")
	session, lifecycle := c.session("runningonlylocalone")
	if lifecycle != ahptypes.SessionLifecycleFailed {
		t.Fatalf("session is %s, want failed", lifecycle)
	}
	state := c.sessionState(session)
	if state.CreationError == nil || !strings.Contains(state.CreationError.Message, "not running") {
		t.Fatalf("creation error = %+v, want sandbox not running", state.CreationError)
	}
	if starts := g.d.SandboxStarts("one"); starts != 0 {
		t.Fatalf("gateway attempted to wake the sandbox %d times", starts)
	}
	for _, proc := range g.d.Started() {
		if proc.Argv[0] == "claude-agent-acp" {
			t.Fatal("agent started after the sandbox stopped")
		}
	}
}

func TestRunningOnlyGatewayStreamsChat(t *testing.T) {
	g := startGatewayWithPolicy(t, true,
		fakesbx.Sandbox{ID: "one", Name: "one", Kits: claudeKits(t), WorkingDir: "/work/one"},
		fakesbx.Sandbox{ID: "two", Name: "two", Status: "stopped", Kits: claudeKits(t)},
	)
	c := g.client("running-only-test")
	session := c.ready("runningonlylocalone")
	if action := c.finish(session, c.prompt(session, "hello")); envType(action) != ahptypes.ActionTypeChatTurnComplete {
		t.Fatalf("turn ended with %s", envType(action))
	}
	if g.d.SandboxStarts("one") != 0 || g.d.SandboxStarts("two") != 0 {
		t.Fatal("gateway attempted to wake a sandbox")
	}
}
