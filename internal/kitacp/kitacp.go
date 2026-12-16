// Package kitacp reads the kit descriptors a sandbox stages and chooses the
// ACP agent to launch. Everything here is a pure function over bytes that
// came from inside a sandbox, so it treats them as untrusted input.
package kitacp

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/docker/sandbox-kit-spec/v3/spec"
)

// Script prints the exec's working directory, then every kit descriptor
// under the directory named by $1. Run it as: sh -c Script sh <kit root>.
// The newlines are part of the script: joining its lines with "; " turns
// "do" followed by a newline into "do;", which sh rejects.
const Script = `printf '%s\000' "$(pwd)"
for f in "$1"/*/kit.yaml; do
  [ -f "$f" ] || continue
  printf '\000%s\000' "$f"
  cat "$f" || exit 1
done
printf '\000\000'
`

// KitRoot is where sbx stages kit descriptors inside a sandbox.
const KitRoot = "/usr/share/sandbox/kit"

// MaxOutput bounds the discovery output sbx-ahp accepts.
const MaxOutput = 1 << 20

// Argv is the discovery command for a kit root.
func Argv(kitRoot string) []string { return []string{"sh", "-c", Script, "sh", kitRoot} }

// Staged is one descriptor as the sandbox staged it.
type Staged struct {
	Stem       string // the directory between the kit root and kit.yaml
	Descriptor []byte
}

// Output is the parsed discovery output.
type Output struct {
	WorkingDir string
	Kits       []Staged
}

var errTruncated = errors.New("the descriptor stream ended early")

// Parse reads the discovery output for kitRoot.
func Parse(b []byte, kitRoot string) (Output, error) {
	wd, rest, ok := bytes.Cut(b, []byte{0})
	if !ok {
		return Output{}, errTruncated
	}
	if err := checkWorkingDir(wd); err != nil {
		return Output{}, err
	}
	out := Output{WorkingDir: string(wd)}
	b = rest
	for {
		if len(b) < 2 || b[0] != 0 {
			return Output{}, errTruncated
		}
		if b[1] == 0 {
			if len(b) != 2 {
				return Output{}, errors.New("the descriptor stream has bytes after its end marker")
			}
			return out, nil
		}
		p, rest, ok := bytes.Cut(b[1:], []byte{0})
		if !ok {
			return Output{}, errTruncated
		}
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			return Output{}, errTruncated
		}
		stem, ok := stemOf(string(p), kitRoot)
		if !ok {
			return Output{}, fmt.Errorf("the descriptor stream names an unexpected path")
		}
		out.Kits = append(out.Kits, Staged{Stem: stem, Descriptor: bytes.Clone(rest[:end])})
		b = rest[end:]
	}
}

// ErrInvalidWorkingDir marks a working directory record that is not a clean
// absolute path.
var ErrInvalidWorkingDir = errors.New("the sandbox reported an invalid working directory")

func checkWorkingDir(wd []byte) error {
	if len(wd) == 0 || len(wd) > 4096 || wd[0] != '/' || !utf8.Valid(wd) {
		return ErrInvalidWorkingDir
	}
	for _, r := range string(wd) {
		if unicode.IsControl(r) {
			return ErrInvalidWorkingDir
		}
	}
	return nil
}

func stemOf(p, kitRoot string) (string, bool) {
	rest, ok := strings.CutPrefix(p, strings.TrimRight(kitRoot, "/")+"/")
	if !ok {
		return "", false
	}
	stem, ok := strings.CutSuffix(rest, "/kit.yaml")
	if !ok || stem == "" || strings.Contains(stem, "/") || path.Clean(stem) != stem || stem == ".." {
		return "", false
	}
	return stem, true
}

// Launch is the chosen ACP agent.
type Launch struct {
	Agent string // normalized agent name
	Kit   string
	Argv  []string
	Env   map[string]string
}

type candidate struct {
	agent    string
	kit      string
	argv     []string
	env      map[string]string
	protocol int
}

func (c candidate) same(o candidate) bool {
	return c.agent == o.agent && slices.Equal(c.argv, o.argv) && maps.Equal(c.env, o.env) && c.protocol == o.protocol
}

// Choose picks the sandbox's ACP agent. It returns the reason when there is
// not exactly one.
func Choose(kits []Staged) (Launch, string) {
	sorted := slices.Clone(kits)
	slices.SortStableFunc(sorted, func(a, b Staged) int { return strings.Compare(a.Stem, b.Stem) })
	provides := map[string]bool{}
	var skipped []string
	var entries []candidate
	for _, k := range sorted {
		d, err := spec.Decode(k.Descriptor)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("kit %s: %s", k.Stem, oneLine(err)))
			continue
		}
		for _, p := range d.Provides {
			if pr, err := spec.ParseProvide(p); err == nil {
				provides[pr.Name] = true
			}
		}
		for _, c := range spec.DeclaredCapabilities(d.Capabilities) {
			if c.Type != spec.CapabilityACP {
				continue
			}
			if containsPlaceholder(c.Config) {
				skipped = append(skipped, fmt.Sprintf("kit %s: an ACP entry uses a create-time placeholder", k.Stem))
				continue
			}
			agent, _ := c.Config["agent"].(string)
			pr, err := spec.ParseProvide(agent)
			if err != nil || agent == "" {
				skipped = append(skipped, fmt.Sprintf("kit %s: an ACP entry names no valid agent", k.Stem))
				continue
			}
			acps, err := spec.ACPsOf([]spec.Capability{c})
			if err != nil || len(acps) != 1 || len(acps[0].Command) == 0 || strings.TrimSpace(acps[0].Command[0]) == "" {
				skipped = append(skipped, fmt.Sprintf("kit %s: an ACP entry is invalid", k.Stem))
				continue
			}
			a := acps[0]
			entries = append(entries, candidate{
				agent: pr.Name, kit: k.Stem, argv: slices.Clone([]string(a.Command)), env: maps.Clone(a.Env),
				protocol: spec.ACPProtocolVersion(a.ACP),
			})
		}
	}
	var cands []candidate
	for _, e := range entries {
		if !provides[e.agent] || e.protocol != 1 {
			continue
		}
		if !slices.ContainsFunc(cands, e.same) {
			cands = append(cands, e)
		}
	}
	switch len(cands) {
	case 1:
		c := cands[0]
		return Launch{Agent: c.agent, Kit: c.kit, Argv: c.argv, Env: c.env}, ""
	case 0:
		reason := "no kit declares com.docker.sandbox/acp@1"
		if len(skipped) > 0 {
			reason += " (skipped " + strings.Join(skipped, "; ") + ")"
		}
		return Launch{}, reason
	}
	var names []string
	for _, c := range cands {
		names = append(names, c.agent)
	}
	return Launch{}, fmt.Sprintf("declares ACP agents %s; sbx-ahp v1 exposes sandboxes with exactly one", strings.Join(names, ", "))
}

func containsPlaceholder(v any) bool {
	switch v := v.(type) {
	case string:
		return spec.ContainsKitPlaceholder(v)
	case []any:
		return slices.ContainsFunc(v, containsPlaceholder)
	case map[string]any:
		for k, x := range v {
			if spec.ContainsKitPlaceholder(k) || containsPlaceholder(x) {
				return true
			}
		}
	}
	return false
}

func oneLine(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
