// Package authtest holds what tests of several packages need to sign someone in.
package authtest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"bento/internal/core"
)

// Store is an auth.Store in memory.
type Store struct {
	mu     sync.Mutex
	byID   map[string]core.Token
	people map[string]core.User
	kv     map[string][]byte
}

func NewStore() *Store {
	return &Store{byID: map[string]core.Token{}, people: map[string]core.User{}, kv: map[string][]byte{}}
}

func (s *Store) User(_ context.Context, id string) (core.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.people[id]
	if !ok {
		return u, core.Errorf(core.ReasonNotFound, "there is no user %s", id)
	}
	return u, nil
}

func (s *Store) UpdateUser(_ context.Context, id string, fn func(*core.User, bool) error) (core.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.people[id]
	if err := fn(&u, ok); err == core.ErrNoChange {
		return s.people[id], nil
	} else if err != nil {
		return core.User{}, err
	}
	u.ID = id
	s.people[id] = u
	return u, nil
}

func (s *Store) TouchUser(_ context.Context, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.people[id]
	u.LastSeen = at
	s.people[id] = u
	return nil
}

// Forget removes a person's record.
func (s *Store) Forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.people, id)
}

func (s *Store) KV(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kv[key]
	return v, ok, nil
}

func (s *Store) SetKV(_ context.Context, key string, v []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kv[key] = v
	return nil
}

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
