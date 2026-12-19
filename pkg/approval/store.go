package approval

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const TTL = 5 * time.Minute
const maxRecords = 4096

var (
	ErrFull    = errors.New("approval store full; wait for pending approvals to expire")
	ErrInvalid = errors.New("approval token is invalid")
	ErrExpired = errors.New("approval token expired")
	ErrReplay  = errors.New("approval token was already used")
	ErrBinding = errors.New("approval token does not match this action")
)

type Binding struct {
	teamID, userID, tool string
	arguments, observed  string
}

// NewBinding encodes the arguments and observed state the token binds. A nil
// observed state binds none: the tool does not re-check Slack before executing.
func NewBinding(teamID, userID, tool string, arguments, observed any) (Binding, error) {
	if teamID == "" || userID == "" || tool == "" {
		return Binding{}, ErrBinding
	}
	args, err := json.Marshal(arguments)
	if err != nil {
		return Binding{}, errors.New("encode approval arguments")
	}
	binding := Binding{teamID: teamID, userID: userID, tool: tool, arguments: string(args)}
	if observed != nil {
		state, err := json.Marshal(observed)
		if err != nil {
			return Binding{}, errors.New("encode approval observed state")
		}
		binding.observed = string(state)
	}
	return binding, nil
}

type record struct {
	binding   Binding
	expiresAt time.Time
	used      bool
}

// Store issues opaque, restart-invalidated, one-use approval tokens. The MCP
// client never receives signing material or mutable server state.
type Store struct {
	mu      sync.Mutex
	records map[string]record
}

func NewStore() *Store {
	return &Store{records: make(map[string]record)}
}

func (s *Store) Prepare(binding Binding) (string, time.Time, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, errors.New("generate approval token")
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	now := time.Now().UTC()
	defer s.mu.Unlock()
	if len(s.records) >= maxRecords {
		s.pruneLocked(now)
		if len(s.records) >= maxRecords {
			return "", time.Time{}, ErrFull
		}
	}
	expiresAt := now.Add(TTL)
	s.records[token] = record{binding: binding, expiresAt: expiresAt}
	return token, expiresAt, nil
}

// Consume spends a token if it was issued for exactly this binding. A token
// checked against a different binding stays unspent.
func (s *Store) Consume(token string, expected Binding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[token]
	if !ok {
		return ErrInvalid
	}
	if rec.used {
		return ErrReplay
	}
	if !time.Now().Before(rec.expiresAt) {
		delete(s.records, token)
		return ErrExpired
	}
	if rec.binding != expected {
		return ErrBinding
	}
	rec.binding = Binding{}
	rec.used = true
	s.records[token] = rec
	return nil
}

func (s *Store) pruneLocked(now time.Time) {
	for token, rec := range s.records {
		if !now.Before(rec.expiresAt) {
			delete(s.records, token)
		}
	}
}
