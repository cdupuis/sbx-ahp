package runtimes

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sbx-ahp")
	path := filepath.Join(dir, "runtimes.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, known := s.Lookup("local:a"); known {
		t.Fatal("empty store knows local:a")
	}
	for id, v := range map[string]bool{"local:a": true, "local:b": false, "cloud:c": true} {
		if err := s.Remember(id, v); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v %v", info.Mode(), err)
	}

	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, known := other.Lookup("local:b"); !known || v {
		t.Fatalf("reopened local:b = %v %v", v, known)
	}
	if err := other.Remember("local:d", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Retain("local", map[string]bool{"local:a": true, "local:d": true}); err != nil {
		t.Fatal(err)
	}
	final, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for id, wantKnown := range map[string]bool{"local:a": true, "local:b": false, "cloud:c": true, "local:d": true} {
		if _, known := final.Lookup(id); known != wantKnown {
			t.Errorf("%s known %v, want %v", id, known, wantKnown)
		}
	}
}

func TestOpenRefusesMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runtimes.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("opened a malformed store")
	}
}
