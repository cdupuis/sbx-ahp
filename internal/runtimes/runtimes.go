// Package runtimes remembers which sandboxes can keep a process running past
// the request that starts it. A sandbox's runtime is fixed when it is created
// and the API does not report it, so sbx-ahp probes a running sandbox once
// and remembers the answer to decide about the sandbox while it is stopped.
package runtimes

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"strings"
	"sync"

	"github.com/cdupuis/sbx-ahp/internal/token"
)

const maxFile = 1 << 20

// Store is a file of probe results keyed by backend-qualified sandbox id.
// Each write merges with the file, so two sbx-ahp commands lose no answers
// but may probe a sandbox twice.
type Store struct {
	path string
	mu   sync.Mutex
	m    map[string]bool
}

// Open reads the store at path; a missing file is empty. When the file
// cannot be read, Open returns the error with an empty store that replaces
// the file on its first write.
func Open(path string) (*Store, error) {
	m, err := read(path)
	if err != nil {
		return &Store{path: path, m: map[string]bool{}}, err
	}
	return &Store{path: path, m: m}, nil
}

func read(path string) (map[string]bool, error) {
	b, err := token.ReadPrivate(path, maxFile)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		LongRunning map[string]bool `json:"long_running"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, errors.New(path + ": malformed: " + err.Error())
	}
	if f.LongRunning == nil {
		f.LongRunning = map[string]bool{}
	}
	return f.LongRunning, nil
}

// Lookup reports whether the sandbox keeps processes running, and whether
// that is known.
func (s *Store) Lookup(id string) (longRunning, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	longRunning, known = s.m[id]
	return longRunning, known
}

// Remember records a probe result.
func (s *Store) Remember(id string, longRunning bool) error {
	return s.update(func(m map[string]bool) { m[id] = longRunning })
}

// Retain forgets the sandboxes of one backend that are not in ids.
func (s *Store) Retain(backend string, ids map[string]bool) error {
	prefix := backend + ":"
	s.mu.Lock()
	stale := false
	for id := range s.m {
		if strings.HasPrefix(id, prefix) && !ids[id] {
			stale = true
		}
	}
	s.mu.Unlock()
	if !stale {
		return nil
	}
	return s.update(func(m map[string]bool) {
		maps.DeleteFunc(m, func(id string, _ bool) bool { return strings.HasPrefix(id, prefix) && !ids[id] })
	})
}

func (s *Store) update(f func(map[string]bool)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if onDisk, err := read(s.path); err == nil {
		for id, v := range onDisk {
			if _, ok := s.m[id]; !ok {
				s.m[id] = v
			}
		}
	}
	f(s.m)
	b, err := json.Marshal(struct {
		LongRunning map[string]bool `json:"long_running"`
	}{s.m})
	if err != nil {
		return err
	}
	return token.ReplacePrivate(s.path, append(b, '\n'))
}
