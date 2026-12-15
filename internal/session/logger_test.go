package session

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

func TestACPLoggerKeepsNoAgentText(t *testing.T) {
	var buf bytes.Buffer
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	log := acpLogger(base)
	log.Error("failed to parse inbound message", "raw", "MARKER-raw", "id", "MARKER-id", "method", "MARKER-method",
		"err", errors.New("decode MARKER-error"), "capacity", 1024)
	log.Error("ignored unhandled notification", "err", acp.NewMethodNotFound("MARKER-method"))
	log.With("requestId", "MARKER-with").WithGroup("g").Info("grouped", "err", errors.New("MARKER-group"))
	out := buf.String()
	if strings.Contains(out, "MARKER") {
		t.Fatalf("agent text reached the log:\n%s", out)
	}
	for _, want := range []string{"level=DEBUG", "capacity=1024", "acp error -32601", "*errors.errorString", "failed to parse inbound message"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "level=ERROR") || strings.Contains(out, "level=INFO") {
		t.Fatalf("a record kept its level:\n%s", out)
	}

	buf.Reset()
	quiet := acpLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	quiet.Error("anything")
	if buf.Len() != 0 {
		t.Fatalf("logged above the gateway's level: %s", buf.String())
	}
}
