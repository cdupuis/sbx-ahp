package browse

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func runSh(t *testing.T, script string, args ...string) ([]byte, int) {
	t.Helper()
	out, err := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...).Output()
	if ee, ok := err.(*exec.ExitError); ok {
		return out, ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return out, 0
}

func TestScripts(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"src", ".config"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("src", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	out, code := runSh(t, listScript, dir)
	if code != 0 {
		t.Fatalf("list exited %d", code)
	}
	var got []string
	for _, e := range parseList(out) {
		kind := "f"
		if e.Directory {
			kind = "d"
		}
		got = append(got, kind+":"+e.Name)
	}
	slices.Sort(got)
	if want := []string{"d:.config", "d:link", "d:src", "f:README.md"}; !slices.Equal(got, want) {
		t.Fatalf("entries %v, want %v", got, want)
	}
	if _, code := runSh(t, listScript, filepath.Join(dir, "missing")); code != codeMissing {
		t.Fatalf("missing folder exited %d", code)
	}
	if _, code := runSh(t, listScript, filepath.Join(dir, "README.md")); code != codeDenied {
		t.Fatalf("listing a file exited %d", code)
	}
	empty := t.TempDir()
	if out, code := runSh(t, listScript, empty); code != 0 || len(parseList(out)) != 0 {
		t.Fatalf("empty folder: %d %q", code, out)
	}
	for path, want := range map[string]string{"src": "d\n", "README.md": "f\n"} {
		if out, _ := runSh(t, resolveScript, filepath.Join(dir, path), "follow"); string(out) != want {
			t.Errorf("resolve %s: %q", path, out)
		}
	}
	if out, _ := runSh(t, resolveScript, filepath.Join(dir, "link"), "nofollow"); string(out) != "l\n" {
		t.Errorf("resolve link without following: %q", out)
	}
	if _, code := runSh(t, resolveScript, filepath.Join(dir, "missing"), "follow"); code != codeMissing {
		t.Errorf("resolve missing exited %d", code)
	}
}

func TestParseListDropsBadNames(t *testing.T) {
	out := []byte("d\x00ok\x00f\x00a/b\x00x\x00weird-kind\x00f\x00\xff\x00f\x00")
	got := parseList(out)
	if len(got) != 1 || got[0].Name != "ok" {
		t.Fatalf("entries %+v", got)
	}
}

func TestCleanPath(t *testing.T) {
	for _, bad := range []string{"relative", "/a\x00b"} {
		if _, err := cleanPath(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for in, want := range map[string]string{"": "/", "/a/": "/a", "/a//b": "/a/b", "/a/../b": "/b", "/": "/"} {
		if p, err := cleanPath(in); err != nil || p != want {
			t.Errorf("cleanPath(%q) = %q, %v; want %q", in, p, err, want)
		}
	}
}

func TestReadScript(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(file, []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := runSh(t, readScript, file, "100"); code != 0 || string(out) != "module x\n" {
		t.Fatalf("read: %d %q", code, out)
	}
	if _, code := runSh(t, readScript, file, "3"); code != codeTooBig {
		t.Fatalf("too big exited %d", code)
	}
	if _, code := runSh(t, readScript, dir, "100"); code != codeFolder {
		t.Fatalf("folder exited %d", code)
	}
	if _, code := runSh(t, readScript, filepath.Join(dir, "missing"), "100"); code != codeMissing {
		t.Fatalf("missing exited %d", code)
	}
}
