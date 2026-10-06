// Package admin owns the operator side of the router: the login gate
// for the management API and dashboard. Operator access mints
// expiring session tokens; the long-lived admin token never travels
// after login. Failed logins lock the gate, exactly like Hive's
// terminal pairing.
package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

const (
	maxFails    = 5
	lockoutFor  = 15 * time.Minute
	sessionTTL  = 12 * time.Hour
	tokenLength = 32 // bytes → 64 hex chars
)

// Sessions tracks live operator sessions and the login throttle.
type Sessions struct {
	mu       sync.Mutex
	sessions map[string]time.Time // session token → expiry
	fails    int
	lockDone time.Time
	window   time.Time
}

// New returns an empty session store.
func New() *Sessions {
	return &Sessions{sessions: map[string]time.Time{}}
}

// Login checks the operator token and returns a fresh session token.
// Five failures lock the gate for fifteen minutes.
func (s *Sessions) Login(adminToken, given string) (string, error) {
	given = strings.TrimSpace(given)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if now.Before(s.lockDone) {
		return "", ErrLocked
	}
	if subtle.ConstantTimeCompare([]byte(given), []byte(adminToken)) != 1 || given == "" || adminToken == "" {
		s.fails++
		if now.Sub(s.window) > lockoutFor {
			s.window = now
		}
		if s.fails >= maxFails {
			s.lockDone = now.Add(lockoutFor)
		}
		return "", ErrBadToken
	}
	s.fails = 0
	tok, err := mint()
	if err != nil {
		return "", err
	}
	s.sessions[tok] = now.Add(sessionTTL)
	return tok, nil
}

// Errors returned by Login.
var (
	ErrBadToken = errString("invalid admin token")
	ErrLocked   = errString("too many failed attempts; wait 15 minutes")
)

type errString string

func (e errString) Error() string { return string(e) }

// Valid reports whether token (raw or "Bearer "-prefixed) authorizes
// an operator request: a live session or the admin token itself.
func (s *Sessions) Valid(adminToken, header string) bool {
	tok := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(header), "Bearer "))
	if tok == "" {
		return false
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if exp, ok := s.sessions[tok]; ok {
		if now.Before(exp) {
			return true
		}
		delete(s.sessions, tok)
		return false
	}
	if adminToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(adminToken)) != 0
}

// Revoke retires one session.
func (s *Sessions) Revoke(session string) {
	s.mu.Lock()
	delete(s.sessions, session)
	s.mu.Unlock()
}

// Sweep drops expired sessions.
func (s *Sessions) Sweep() {
	now := time.Now()
	s.mu.Lock()
	for k, exp := range s.sessions {
		if !now.Before(exp) {
			delete(s.sessions, k)
		}
	}
	s.mu.Unlock()
}

func mint() (string, error) {
	buf := make([]byte, tokenLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
