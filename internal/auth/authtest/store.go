// Package authtest holds what tests of several packages need to sign someone in.
package authtest

import (
	"context"
	"maps"
	"slices"
	"sync"

	"bento/internal/core"
)

// Store is an auth.TokenStore in memory.
type Store struct {
	mu   sync.Mutex
	byID map[string]core.Token
}

func NewStore() *Store { return &Store{byID: map[string]core.Token{}} }

func (s *Store) SaveToken(_ context.Context, t core.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[t.ID] = t
	return nil
}

func (s *Store) TokenByHash(_ context.Context, hash string) (core.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.byID {
		if t.Hash == hash {
			return t, nil
		}
	}
	return core.Token{}, core.Errorf(core.ReasonNotFound, "no such token")
}

func (s *Store) Tokens(context.Context) ([]core.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Values(s.byID)), nil
}

func (s *Store) DeleteToken(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
	return nil
}
