package token

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	a, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Generate()
	if !Valid(a) || !Valid(b) || a == b {
		t.Fatalf("Generate gave %d and %d characters, equal=%v", len(a), len(b), a == b)
	}
	if !strings.HasPrefix(a, "sbxahp_") || len(a) != len("sbxahp_")+43 {
		t.Fatalf("token has the wrong shape: length %d", len(a))
	}
	for _, bad := range []string{"", "sbxahp_", a[:len(a)-1], a + "A", "xxxxxx_" + a[7:], a[:10] + "!" + a[11:]} {
		if Valid(bad) {
			t.Errorf("Valid accepted a %d-character value", len(bad))
		}
	}
}

func TestEqual(t *testing.T) {
	a, _ := Generate()
	b, _ := Generate()
	if !Equal(a, a) || Equal(a, b) || Equal("", a) || Equal(a[:20], a) {
		t.Fatal("Equal is wrong")
	}
}

func TestLoadOrCreateCreatesPrivateFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cfg", "sbx-ahp")
	path := filepath.Join(dir, "token")
	tok, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if !Valid(tok) {
		t.Fatal("created token is not valid")
	}
	assertMode(t, dir, 0o700)
	assertMode(t, path, 0o600)
	b, _ := os.ReadFile(path)
	if string(b) != tok+"\n" {
		t.Fatal("file does not hold the token and a newline")
	}
	again, err := LoadOrCreate(path)
	if err != nil || again != tok {
		t.Fatalf("second LoadOrCreate = equal %v, %v", again == tok, err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %#o, want %#o", path, got, want)
	}
}

func writeToken(t *testing.T, content string, fileMode, dirMode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, fileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, dirMode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	return path
}

func TestLoadRefusesUnsafeFiles(t *testing.T) {
	tok, _ := Generate()
	var unsafe *UnsafeError

	_, err := Load(writeToken(t, tok+"\n", 0o644, 0o700))
	if !errors.As(err, &unsafe) || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("0644 file: %v", err)
	}
	_, err = Load(writeToken(t, tok+"\n", 0o600, 0o755))
	if !errors.As(err, &unsafe) || !strings.Contains(err.Error(), "chmod 700") {
		t.Fatalf("0755 directory: %v", err)
	}
	if _, err := LoadOrCreate(writeToken(t, tok+"\n", 0o640, 0o700)); !errors.As(err, &unsafe) {
		t.Fatalf("LoadOrCreate on a 0640 file: %v", err)
	}

	path := writeToken(t, tok+"\n", 0o600, 0o700)
	link := filepath.Join(filepath.Dir(path), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link); !errors.As(err, &unsafe) {
		t.Fatalf("symlink: %v", err)
	}
}

func TestLoadFormat(t *testing.T) {
	tok, _ := Generate()
	for _, ok := range []string{tok, tok + "\n"} {
		got, err := Load(writeToken(t, ok, 0o600, 0o700))
		if err != nil || got != tok {
			t.Errorf("Load of a valid file: equal %v, %v", got == tok, err)
		}
	}
	for name, bad := range map[string]string{
		"empty":       "",
		"two lines":   tok + "\n" + tok + "\n",
		"spaces":      " " + tok + "\n",
		"crlf":        tok + "\r\n",
		"not a token": "hello\n",
	} {
		if _, err := Load(writeToken(t, bad, 0o600, 0o700)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "token")
	old, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := Rotate(path)
	if err != nil {
		t.Fatal(err)
	}
	if tok == old || !Valid(tok) {
		t.Fatal("Rotate did not produce a new valid token")
	}
	assertMode(t, path, 0o600)
	if got, _ := Load(path); got != tok {
		t.Fatal("file does not hold the rotated token")
	}
	after, _ := Stat(path)
	if after == before {
		t.Fatal("fingerprint did not change")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("Rotate left %d entries", len(entries))
	}
}

func TestLoadPAT(t *testing.T) {
	pat := "dckr" + "_pat_" + strings.Repeat("x", 20)
	got, err := LoadPAT(writeToken(t, pat+"\n", 0o600, 0o700))
	if err != nil || got != pat {
		t.Fatalf("LoadPAT: equal %v, %v", got == pat, err)
	}
	var unsafe *UnsafeError
	if _, err := LoadPAT(writeToken(t, pat, 0o604, 0o700)); !errors.As(err, &unsafe) {
		t.Fatalf("world-readable PAT file: %v", err)
	}
	if _, err := LoadPAT(writeToken(t, "", 0o600, 0o700)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty PAT file: %v", err)
	}
}

func TestInstallationID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbx-ahp", "installation-id")
	id, err := LoadOrCreateInstallationID(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 32 {
		t.Fatalf("id has %d characters", len(id))
	}
	assertMode(t, path, 0o600)
	again, err := LoadOrCreateInstallationID(path)
	if err != nil || again != id {
		t.Fatalf("reload: equal %v, %v", again == id, err)
	}
	if err := os.WriteFile(path, []byte("NOT-HEX\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateInstallationID(path); !errors.Is(err, ErrMalformed) {
		t.Fatalf("malformed id: %v", err)
	}
}
