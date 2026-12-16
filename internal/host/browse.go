package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/cdupuis/sbx-ahp/internal/catalog"
)

// sandboxesRoot is the defaultDirectory: every exposed sandbox is a folder
// in it.
const sandboxesRoot = "file:///sandboxes/"

// DirEntry is one entry of a sandbox folder.
type DirEntry struct {
	Name      string
	Directory bool
}

// Browser lists folders inside sandboxes. Its methods may block; the host
// calls them off its goroutine.
type Browser interface {
	List(ctx context.Context, sandbox catalog.SandboxID, dir string) ([]DirEntry, error)
	// Resolve returns "file", "directory" or "symlink".
	Resolve(ctx context.Context, sandbox catalog.SandboxID, path string, follow bool) (string, error)
	// Read returns a file's contents.
	Read(ctx context.Context, sandbox catalog.SandboxID, path string) ([]byte, error)
}

// Errors a Browser returns for answers the client should see.
var (
	ErrResourceNotFound = errors.New("no such file or folder")
	ErrResourceDenied   = errors.New("permission denied")
	ErrResourceInvalid  = errors.New("invalid path")
)

func isSandboxesRoot(uri string) bool {
	return uri == sandboxesRoot || uri == strings.TrimSuffix(sandboxesRoot, "/")
}

// segmentFor names a sandbox in a URI: its name when that is unique among
// exposed sandboxes, else its id.
func (h *Host) segmentFor(sb *catalog.Sandbox) string {
	if found, ok := h.readySandbox(sb.Name); ok && found.ID == sb.ID && !strings.Contains(sb.Name, "/") {
		return sb.Name
	}
	return string(sb.ID)
}

func resourceError(err error) *rpcErr {
	switch {
	case errors.Is(err, ErrResourceNotFound):
		return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: err.Error()}
	case errors.Is(err, ErrResourceDenied):
		return &rpcErr{code: ahptypes.ErrorCodePermissionDenied, message: err.Error()}
	case errors.Is(err, ErrResourceInvalid):
		return invalidParams("%v", err)
	}
	return &rpcErr{code: ahptypes.ErrorCodeInternalError, message: "could not list the folder: " + err.Error()}
}

// browse resolves a sandbox URI and runs f off the host goroutine, then
// answers r with its result.
func (h *Host) browse(r *request, uri string, f func(sb *catalog.Sandbox, path string) (any, error)) *rpcErr {
	if h.opts.Browser == nil {
		return &rpcErr{code: ahptypes.ErrorCodePermissionDenied, message: "file access is not available through sbx-ahp"}
	}
	if !strings.HasPrefix(uri, sandboxPrefix) {
		return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: "sbx-ahp serves only file:///sandboxes/"}
	}
	sb, path, err := h.parseSandboxURI(uri)
	if err != nil {
		var re *rpcErr
		if errors.As(err, &re) {
			return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: re.message}
		}
		return resourceError(err)
	}
	snapshot := *sb
	if path == "" {
		path = "/"
	}
	wake := h.awaken(sb)
	go func() {
		var result any
		err := wake(context.Background())
		if err == nil {
			result, err = f(&snapshot, path)
		}
		h.do(func() {
			if err != nil {
				r.fail(resourceError(err))
				return
			}
			r.ok(result)
		})
	}()
	return nil
}

func (h *Host) resourceList(r *request, p ahptypes.ResourceListParams) *rpcErr {
	if isSandboxesRoot(p.Uri) {
		entries := []ahptypes.DirectoryEntry{}
		for _, sb := range h.exposed {
			entries = append(entries, ahptypes.DirectoryEntry{Name: h.segmentFor(sb), Type: string(ahptypes.ResourceTypeDirectory)})
		}
		r.ok(ahptypes.ResourceListResult{Entries: entries})
		return nil
	}
	return h.browse(r, p.Uri, func(sb *catalog.Sandbox, path string) (any, error) {
		list, err := h.opts.Browser.List(context.Background(), sb.ID, path)
		if err != nil {
			return nil, err
		}
		res := ahptypes.ResourceListResult{Entries: []ahptypes.DirectoryEntry{}}
		for _, e := range list {
			kind := ahptypes.ResourceTypeFile
			if e.Directory {
				kind = ahptypes.ResourceTypeDirectory
			}
			res.Entries = append(res.Entries, ahptypes.DirectoryEntry{Name: e.Name, Type: string(kind)})
		}
		return res, nil
	})
}

func (h *Host) resourceResolve(r *request, p ahptypes.ResourceResolveParams) *rpcErr {
	if isSandboxesRoot(p.Uri) {
		r.ok(ahptypes.ResourceResolveResult{Uri: p.Uri, Type: ahptypes.ResourceTypeDirectory})
		return nil
	}
	follow := p.FollowSymlinks == nil || *p.FollowSymlinks
	return h.browse(r, p.Uri, func(sb *catalog.Sandbox, path string) (any, error) {
		kind, err := h.opts.Browser.Resolve(context.Background(), sb.ID, path, follow)
		if err != nil {
			return nil, err
		}
		return ahptypes.ResourceResolveResult{Uri: p.Uri, Type: ahptypes.ResourceType(kind)}, nil
	})
}

const (
	watchScheme       = "ahp-resource-watch:/"
	maxWatchesPerConn = 64
)

// createResourceWatch answers with a watch channel that reports no changes:
// sbx-ahp does not track files in sandboxes. Clients such as VS Code watch
// the workspace they pick before they let the user send a prompt.
func (h *Host) createResourceWatch(c *Conn, r *request, p ahptypes.CreateResourceWatchParams) *rpcErr {
	if h.opts.Browser == nil {
		return &rpcErr{code: ahptypes.ErrorCodePermissionDenied, message: "file access is not available through sbx-ahp"}
	}
	if !isSandboxesRoot(p.Uri) {
		if !strings.HasPrefix(p.Uri, sandboxPrefix) {
			return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: "sbx-ahp serves only file:///sandboxes/"}
		}
		if _, _, err := h.parseSandboxURI(p.Uri); err != nil {
			return &rpcErr{code: ahptypes.ErrorCodeNotFound, message: err.Error()}
		}
	}
	if c.watches >= maxWatchesPerConn {
		return &rpcErr{code: ahptypes.ErrorCodePermissionDenied, message: "too many resource watches on this connection"}
	}
	h.watchSeq++
	uri := watchScheme + strconv.Itoa(h.watchSeq)
	state := &ahptypes.ResourceWatchState{Root: p.Uri, Recursive: p.Recursive != nil && *p.Recursive, Excludes: p.Excludes, Includes: p.Includes}
	h.channels[uri] = &channel{uri: uri, kind: kindWatch, watch: state, watcher: c, subs: map[*Conn]struct{}{}}
	c.watches++
	r.ok(ahptypes.CreateResourceWatchResult{Channel: uri})
	return nil
}

// releaseWatch drops a watch channel once its creator unsubscribes or leaves.
func (h *Host) releaseWatch(c *Conn, uri string) {
	ch := h.channels[uri]
	if ch == nil || ch.kind != kindWatch || ch.watcher != c {
		return
	}
	h.removeChannel(uri)
	c.watches--
}

func (h *Host) resourceRead(r *request, p ahptypes.ResourceReadParams) *rpcErr {
	return h.browse(r, p.Uri, func(sb *catalog.Sandbox, path string) (any, error) {
		data, err := h.opts.Browser.Read(context.Background(), sb.ID, path)
		if err != nil {
			return nil, err
		}
		if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
			return ahptypes.ResourceReadResult{Data: string(data), Encoding: ahptypes.ContentEncodingUtf8}, nil
		}
		return ahptypes.ResourceReadResult{Data: base64.StdEncoding.EncodeToString(data), Encoding: ahptypes.ContentEncodingBase64}, nil
	})
}
