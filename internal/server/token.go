package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/token"
)

// TokenStore holds the current token. When the token file cannot be read,
// the store is unavailable and every upgrade is refused.
type TokenStore struct {
	mu        sync.RWMutex
	tok       string
	available bool
}

// NewTokenStore returns a store holding tok.
func NewTokenStore(tok string) *TokenStore { return &TokenStore{tok: tok, available: true} }

func (s *TokenStore) set(tok string, available bool) {
	s.mu.Lock()
	s.tok, s.available = tok, available
	s.mu.Unlock()
}

// check compares a presented token in constant time. The second result is
// false while the store is unavailable.
func (s *TokenStore) check(presented string) (ok, available bool) {
	s.mu.RLock()
	tok, available := s.tok, s.available
	s.mu.RUnlock()
	if !available {
		return false, false
	}
	return token.Equal(presented, tok), true
}

// WatchToken checks the token file every interval. When the file changes it
// reloads the token and calls onChange, which closes every connection. A
// file that cannot be loaded makes the store unavailable until a reload
// succeeds.
func WatchToken(ctx context.Context, path string, interval time.Duration, store *TokenStore, log *slog.Logger, onChange func(reason string)) {
	last, _ := token.Stat(path)
	failing := false
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		fp, err := token.Stat(path)
		if err == nil && fp == last && !failing {
			continue
		}
		tok, loadErr := token.Load(path)
		if loadErr != nil {
			if !failing {
				log.Error("Token file cannot be loaded; refusing every connection until it can", "path", path, "error", loadErr)
				store.set("", false)
				onChange("token file unavailable")
			}
			failing = true
			last = fp
			continue
		}
		if failing {
			log.Info("Token file loaded again", "path", path)
		} else {
			log.Info("Token rotated; closing every connection", "path", path)
		}
		failing = false
		last = fp
		store.set(tok, true)
		onChange("token rotated")
	}
}
