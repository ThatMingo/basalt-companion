package confirm

import (
	"crypto/rand"
	"errors"
	"sync"
	"time"
)

const DefaultTTL = 10 * time.Minute

var ErrExpiredOrChanged = errors.New("confirmation expired or invalid; preview again before confirming")

// Preview is returned to the client to display before executing a sensitive action.
type Preview struct {
	Token    string   `json:"token"`
	Title    string   `json:"title"`
	Details  string   `json:"details"`
	Paths    []string `json:"paths,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Meta     any      `json:"meta,omitempty"`
}

type pendingOp struct {
	preview Preview
	session string
	expires time.Time
	apply   func() (any, error)
}

// Store holds short-lived, session-bound confirmation tokens.
type Store struct {
	mu    sync.Mutex
	items map[string]pendingOp
	now   func() time.Time
}

// NewStore creates a Store.
func NewStore() *Store {
	return &Store{
		items: make(map[string]pendingOp),
		now:   time.Now,
	}
}

// Plan registers a previewed operation and returns its one-time token.
func (s *Store) Plan(session string, p Preview, apply func() (any, error)) Preview {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	token := rand.Text()
	p.Token = token
	s.items[token] = pendingOp{
		preview: p,
		session: session,
		expires: s.now().Add(DefaultTTL),
		apply:   apply,
	}
	return p
}

// Execute validates and consumes the confirmation token for the matching session.
func (s *Store) Execute(session, token string) (string, any, error) {
	s.mu.Lock()
	s.pruneLocked()
	op, ok := s.items[token]
	if !ok || op.session != session || s.now().After(op.expires) || op.apply == nil {
		s.mu.Unlock()
		return "", nil, ErrExpiredOrChanged
	}
	delete(s.items, token)
	s.mu.Unlock()

	res, err := op.apply()
	return op.preview.Title, res, err
}

func (s *Store) pruneLocked() {
	now := s.now()
	for k, v := range s.items {
		if now.After(v.expires) {
			delete(s.items, k)
		}
	}
}
