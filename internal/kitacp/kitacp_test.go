package kitacp

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestScriptSyntax(t *testing.T) {
	found := 0
	for _, shell := range []string{"sh", "dash", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		found++
		if out, err := exec.Command(path, "-n", "-c", Script).CombinedOutput(); err != nil {
			t.Errorf("%s -n rejects the script: %v\n%s", shell, err, out)
		}
	}
	if found == 0 {
		t.Skip("no POSIX shell on PATH")
	}
}

func runScript(t *testing.T, shell, root string) Output {
	t.Helper()
	path, err := exec.LookPath(shell)
	if err != nil {
		t.Skipf("%s is not on PATH", shell)
	}
	wd := t.TempDir()
	cmd := exec.Command(path, append([]string{"-c"}, Argv(root)[2:]...)...)
	cmd.Dir = wd
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", shell, err)
	}
	parsed, err := Parse(out, root)
	if err != nil {
		t.Fatalf("%s: parse: %v", shell, err)
	}
	gotWD, _ := filepath.EvalSymlinks(parsed.WorkingDir)
	wantWD, _ := filepath.EvalSymlinks(wd)
	if gotWD != wantWD {
		t.Fatalf("%s: working dir %q, want %q", shell, parsed.WorkingDir, wd)
	}
	return parsed
}

func TestScriptAgainstKitRoot(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{"a": "first: 1\n", "b": "second: \"two\"\n"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "kit.yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"sh", "bash"} {
		out := runScript(t, shell, root)
		if len(out.Kits) != 2 || out.Kits[0].Stem != "a" || out.Kits[1].Stem != "b" ||
			string(out.Kits[0].Descriptor) != "first: 1\n" || string(out.Kits[1].Descriptor) != "second: \"two\"\n" {
			t.Fatalf("%s: kits %+v", shell, out.Kits)
		}
	}
	empty := t.TempDir()
	if out := runScript(t, "sh", empty); len(out.Kits) != 0 {
		t.Fatalf("empty root gave %d kits", len(out.Kits))
	}
}

func TestParseRejects(t *testing.T) {
	for name, in := range map[string]string{
		"no working dir":      "",
		"relative dir":        "work\x00\x00\x00",
		"control in dir":      "/wo\x01rk\x00\x00\x00",
		"truncated":           "/w\x00\x00/r/a/kit.yaml\x00abc",
		"trailing bytes":      "/w\x00\x00\x00x",
		"unexpected path":     "/w\x00\x00/etc/passwd\x00x\x00\x00",
		"stem with traversal": "/w\x00\x00/r/../kit.yaml\x00x\x00\x00",
		"nested stem":         "/w\x00\x00/r/a/b/kit.yaml\x00x\x00\x00",
		"no end marker":       "/w\x00",
	} {
		if _, err := Parse([]byte(in), "/r"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Parse([]byte("/"+strings.Repeat("a", 4096)+"\x00\x00\x00"), "/r"); err == nil {
		t.Error("a working dir above 4096 bytes was accepted")
	}
	out, err := Parse([]byte("/w\x00\x00/r/a/kit.yaml\x00x: 1\x00\x00"), "/r")
	if err != nil || out.WorkingDir != "/w" || len(out.Kits) != 1 {
		t.Fatalf("valid stream: %+v %v", out, err)
	}
}

func staged(t *testing.T, files map[string]string) []Staged {
	t.Helper()
	var kits []Staged
	for stem, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		kits = append(kits, Staged{Stem: stem, Descriptor: b})
	}
	return kits
}

func TestChoose(t *testing.T) {
	launch, reason := Choose(staged(t, map[string]string{
		"claude": "testdata/claude.yaml", "claude-acp": "testdata/claude-acp.yaml",
	}))
	if reason != "" {
		t.Fatal(reason)
	}
	if launch.Agent != "com.docker.kit/claude" || launch.Kit != "claude-acp" || !slices.Equal(launch.Argv, []string{"claude-agent-acp"}) {
		t.Fatalf("launch %+v", launch)
	}

	launch, reason = Choose(staged(t, map[string]string{"sbx-ahp-e2e": "../../test/e2e/kit/spec.yaml"}))
	if reason != "" {
		t.Fatal(reason)
	}
	if launch.Agent != "com.docker.kit/fake-acp" || !slices.Equal(launch.Argv, []string{"/tmp/sbx-ahp-e2e/fake-acp-agent"}) || launch.Env["SBX_AHP_E2E"] != "1" {
		t.Fatalf("e2e kit launch %+v", launch)
	}

	launch, reason = Choose(staged(t, map[string]string{"other": "testdata/other-acp.yaml"}))
	if reason != "" || !slices.Equal(launch.Argv, []string{"sh", "-c", "other-agent --acp"}) {
		t.Fatalf("string command: %+v %q", launch, reason)
	}

	_, reason = Choose(staged(t, map[string]string{
		"claude": "testdata/claude.yaml", "claude-acp": "testdata/claude-acp.yaml", "other": "testdata/other-acp.yaml",
	}))
	if !strings.Contains(reason, "declares ACP agents com.docker.kit/claude, com.docker.kit/other") {
		t.Fatalf("two agents: %q", reason)
	}

	_, reason = Choose(staged(t, map[string]string{"claude-acp": "testdata/claude-acp.yaml"}))
	if !strings.HasPrefix(reason, "no kit declares com.docker.sandbox/acp@1") {
		t.Fatalf("agent not provided: %q", reason)
	}
	_, reason = Choose(staged(t, map[string]string{"v2": "testdata/v2-acp.yaml"}))
	if !strings.HasPrefix(reason, "no kit declares") {
		t.Fatalf("protocol 2: %q", reason)
	}
	_, reason = Choose(staged(t, map[string]string{"held": "testdata/placeholder-acp.yaml"}))
	if !strings.Contains(reason, "placeholder") {
		t.Fatalf("placeholder: %q", reason)
	}
	_, reason = Choose([]Staged{{Stem: "broken", Descriptor: []byte("schemaVersion: [")}})
	if !strings.Contains(reason, "kit broken") {
		t.Fatalf("undecodable kit: %q", reason)
	}

	dup := staged(t, map[string]string{
		"claude": "testdata/claude.yaml", "claude-acp": "testdata/claude-acp.yaml", "claude-acp-copy": "testdata/claude-acp.yaml",
	})
	if _, reason := Choose(dup); reason != "" {
		t.Fatalf("identical entries must collapse: %q", reason)
	}
}
