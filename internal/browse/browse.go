// Package browse lists folders inside sandboxes, read-only, so a client can
// pick a working directory. It reads no file contents.
package browse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
	"github.com/cdupuis/sbx-ahp/internal/host"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
)

const (
	execTimeout = 20 * time.Second
	maxOutput   = 1 << 20
	maxEntries  = 2000
	maxName     = 255
	codeMissing = 3
	codeDenied  = 4
	codeTooBig  = 5
	codeFolder  = 6
	maxFile     = 2 << 20
	// perSandbox bounds concurrent listings in one sandbox: clients such as
	// VS Code probe many paths at once, and a burst of execs fails.
	perSandbox = 4
)

// listScript prints "d" or "f", NUL, the name, NUL for each entry of $1.
const listScript = `cd -- "$1" 2>/dev/null || { [ -e "$1" ] && exit 4; exit 3; }
for f in .* *; do
  case "$f" in .|..) continue ;; esac
  [ -e "$f" ] || [ -L "$f" ] || continue
  if [ -d "$f" ]; then printf 'd\000%s\000' "$f"; else printf 'f\000%s\000' "$f"; fi
done
`

// resolveScript prints d, f or l for $1, following links unless $2 is "nofollow".
const resolveScript = `if [ "$2" = nofollow ] && [ -L "$1" ]; then echo l
elif [ -d "$1" ]; then echo d
elif [ -e "$1" ]; then echo f
else exit 3; fi
`

// readScript prints file $1 if it is at most $2 bytes.
const readScript = `[ -e "$1" ] || exit 3
[ -d "$1" ] && exit 6
[ -r "$1" ] || exit 4
size=$(wc -c < "$1") || exit 4
[ "$size" -le "$2" ] || exit 5
cat -- "$1"
`

// Browser implements host.Browser over the SDK.
type Browser struct {
	Clients map[string]sbx.Client // by backend

	mu    sync.Mutex
	slots map[catalog.SandboxID]chan struct{}
}

func (b *Browser) slot(id catalog.SandboxID) chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.slots == nil {
		b.slots = map[catalog.SandboxID]chan struct{}{}
	}
	s := b.slots[id]
	if s == nil {
		s = make(chan struct{}, perSandbox)
		b.slots[id] = s
	}
	return s
}

// cleanPath normalizes an absolute path, such as one with a trailing slash.
func cleanPath(p string) (string, error) {
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%w: %q is not an absolute path", host.ErrResourceInvalid, p)
	}
	return path.Clean(p), nil
}

func (b *Browser) exec(ctx context.Context, id catalog.SandboxID, argv []string) ([]byte, error) {
	client := b.Clients[id.Backend()]
	if client == nil {
		return nil, host.ErrResourceNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	slot := b.slot(id)
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slot }()
	out, code, incomplete, err := client.Exec(ctx, id.Raw(), argv)
	switch {
	case err != nil:
		return nil, err
	case code == codeMissing:
		return nil, host.ErrResourceNotFound
	case code == codeDenied:
		return nil, host.ErrResourceDenied
	case code == codeTooBig:
		return nil, fmt.Errorf("%w: the file is larger than %d MiB", host.ErrResourceDenied, maxFile>>20)
	case code == codeFolder:
		return nil, fmt.Errorf("%w: it is a folder", host.ErrResourceInvalid)
	case code != 0:
		return nil, fmt.Errorf("the listing exited with %d", code)
	case incomplete || len(out) > maxOutput:
		return nil, errors.New("the folder is too large to list")
	}
	return out, nil
}

// List implements host.Browser.
func (b *Browser) List(ctx context.Context, id catalog.SandboxID, dir string) ([]host.DirEntry, error) {
	dir, err := cleanPath(dir)
	if err != nil {
		return nil, err
	}
	out, err := b.exec(ctx, id, []string{"sh", "-c", listScript, "sh", dir})
	if err != nil {
		return nil, err
	}
	return parseList(out), nil
}

// parseList reads kind, NUL, name, NUL records and keeps the valid ones.
func parseList(out []byte) []host.DirEntry {
	var entries []host.DirEntry
	for len(out) > 0 && len(entries) < maxEntries {
		kind, rest, ok := bytes.Cut(out, []byte{0})
		if !ok {
			break
		}
		name, rest, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			break
		}
		out = rest
		if len(name) == 0 || len(name) > maxName || !utf8.Valid(name) || bytes.ContainsAny(name, "/\n\r") {
			continue
		}
		switch string(kind) {
		case "d":
			entries = append(entries, host.DirEntry{Name: string(name), Directory: true})
		case "f":
			entries = append(entries, host.DirEntry{Name: string(name)})
		}
	}
	return entries
}

// Resolve implements host.Browser.
func (b *Browser) Resolve(ctx context.Context, id catalog.SandboxID, p string, follow bool) (string, error) {
	p, err := cleanPath(p)
	if err != nil {
		return "", err
	}
	mode := "follow"
	if !follow {
		mode = "nofollow"
	}
	out, err := b.exec(ctx, id, []string{"sh", "-c", resolveScript, "sh", p, mode})
	if err != nil {
		return "", err
	}
	switch strings.TrimSpace(string(out)) {
	case "d":
		return "directory", nil
	case "f":
		return "file", nil
	case "l":
		return "symlink", nil
	}
	return "", errors.New("unexpected answer from the sandbox")
}

// Read implements host.Browser.
func (b *Browser) Read(ctx context.Context, id catalog.SandboxID, p string) ([]byte, error) {
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	out, err := b.exec(ctx, id, []string{"sh", "-c", readScript, "sh", p, fmt.Sprint(maxFile)})
	if err != nil {
		return nil, err
	}
	if len(out) > maxFile {
		return nil, fmt.Errorf("%w: the file is larger than %d MiB", host.ErrResourceDenied, maxFile>>20)
	}
	return out, nil
}
