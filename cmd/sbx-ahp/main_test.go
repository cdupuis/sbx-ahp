package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cdupuis/sbx-ahp/internal/token"
)

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestTokenCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sbx-ahp")
	path := filepath.Join(dir, "token")

	code, out, errOut := runCmd(t, "token", "--token-file", path)
	if code != exitOK {
		t.Fatalf("token exited %d: %s", code, errOut)
	}
	tok := strings.TrimSpace(out)
	if !token.Valid(tok) {
		t.Fatal("token printed an invalid token")
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s mode %#o, want %#o", p, info.Mode().Perm(), want)
		}
	}

	code, out, _ = runCmd(t, "token", "--token-file", path, "--rotate")
	if code != exitOK || strings.TrimSpace(out) == tok || !token.Valid(strings.TrimSpace(out)) {
		t.Fatalf("token --rotate exited %d and did not print a new token", code)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCmd(t, "token", "--token-file", path)
	if code != exitUsage || out != "" || !strings.Contains(errOut, "chmod 600") {
		t.Fatalf("unsafe token file: exit %d, stderr %q", code, errOut)
	}
}

func TestUnknownCommand(t *testing.T) {
	if code, _, _ := runCmd(t, "frobnicate"); code != exitUsage {
		t.Fatalf("exit %d", code)
	}
}
