package catalog

import (
	"testing"

	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

func TestGuessACP(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kits        []sbx.KitInfo
		agent, kit  string
		wantOffered bool
	}{
		{"mixin only", []sbx.KitInfo{{Name: "claude-acp", Kind: "mixin"}}, "claude", "claude-acp", true},
		{"workload names the agent", []sbx.KitInfo{{Ref: "docker.io/docker/gemini:1.2", Kind: "workload"}, {Ref: "oci://docker.io/sbx/gemini-cli-acp@sha256:ab", Kind: "mixin"}}, "gemini", "gemini-cli-acp", true},
		{"no ACP kit", []sbx.KitInfo{{Name: "claude", Kind: "workload"}}, "", "", false},
		{"bare suffix", []sbx.KitInfo{{Name: "-acp"}}, "", "", false},
	} {
		agent, kit, ok := guessACP(tc.kits)
		if agent != tc.agent || kit != tc.kit || ok != tc.wantOffered {
			t.Errorf("%s: got %q %q %v", tc.name, agent, kit, ok)
		}
	}
}
