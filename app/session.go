package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

// ── Session store ─────────────────────────────────────────────────────────────

type session struct {
	createdAt time.Time
	username  string
}

var (
	sessions   = map[string]session{}
	sessionsMu sync.Mutex
	// sessionTTL default is 8 hours; overridable via SESSION_TTL_HOURS in main().
	sessionTTL    = 8 * time.Hour
	lastSessionGC time.Time
)

const sessionGcInterval = time.Minute

// sweepExpiredSessionsLocked prunes expired sessions at most once per interval.
func sweepExpiredSessionsLocked(now time.Time) {
	if now.Sub(lastSessionGC) < sessionGcInterval {
		return
	}
	lastSessionGC = now
	for token, s := range sessions {
		if now.Sub(s.createdAt) > sessionTTL {
			delete(sessions, token)
		}
	}
}

func newSession(username string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	now := time.Now()
	sessionsMu.Lock()
	sweepExpiredSessionsLocked(now)
	sessions[token] = session{createdAt: now, username: username}
	sessionsMu.Unlock()
	return token, nil
}

func sessionForToken(token string) (session, bool) {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	now := time.Now()
	sweepExpiredSessionsLocked(now)
	s, ok := sessions[token]
	if !ok {
		return session{}, false
	}
	if now.Sub(s.createdAt) > sessionTTL {
		delete(sessions, token)
		return session{}, false
	}
	return s, true
}

func validSession(token string) bool {
	_, ok := sessionForToken(token)
	return ok
}

func deleteSession(token string) {
	sessionsMu.Lock()
	delete(sessions, token)
	sessionsMu.Unlock()
}

// sessionTTLLabel renders sessionTTL for display on the login page, e.g. "8 hours" or "1 hour".
func sessionTTLLabel() string {
	if h := sessionTTL.Hours(); h == float64(int64(h)) {
		n := int64(h)
		if n == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", n)
	}
	return sessionTTL.String()
}
