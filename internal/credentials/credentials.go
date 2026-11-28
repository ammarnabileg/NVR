// Package credentials stores device passwords outside SQLite. On Windows it
// uses Windows Credential Manager (generic credentials, protected by the
// user's logon via DPAPI). SQLite stores only the reference (target name).
package credentials

import (
	"errors"
	"sync"
)

var ErrNotFound = errors.New("credential not found")

type Store interface {
	Put(ref, user, secret string) error
	Get(ref string) (user, secret string, err error)
	Delete(ref string) error
}

// Memory is for tests and non-Windows development only.
type Memory struct {
	mu sync.Mutex
	m  map[string][2]string
}

func NewMemory() *Memory { return &Memory{m: map[string][2]string{}} }

func (s *Memory) Put(ref, user, secret string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[ref] = [2]string{user, secret}
	return nil
}

func (s *Memory) Get(ref string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[ref]
	if !ok {
		return "", "", ErrNotFound
	}
	return v[0], v[1], nil
}

func (s *Memory) Delete(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, ref)
	return nil
}
