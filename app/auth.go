package main

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// ── Auth config ───────────────────────────────────────────────────────────────

type authConfig struct {
	enabled  bool
	username string
	password string
}

var auth authConfig

type authMode int

const (
	authModeOpen authMode = iota
	authModeLegacy
	authModeRBAC
)

var authModeCurrent = authModeOpen

// ── Login lockout ─────────────────────────────────────────────────────────────
// Per-username failed-login counter (bounded in memory). Resets on process
// restart, same as sessions — no persistence by design.

var (
	maxLoginAttempts = 5
	loginLockout     = 24 * time.Hour

	loginMu        sync.Mutex
	loginAttempts  = map[string]*loginAttempt{}

	// Keep memory bounded if someone tries many random usernames.
	maxTrackedLoginNames = 1024
)

type loginAttempt struct {
	count       int
	lockedUntil time.Time
}

func loginLockedFor(user string) bool {
	loginMu.Lock()
	defer loginMu.Unlock()
	st := loginAttempts[user]
	if st == nil || st.lockedUntil.IsZero() {
		return false
	}
	if time.Now().After(st.lockedUntil) {
		delete(loginAttempts, user)
		return false
	}
	return true
}

func recordFailedLogin(user string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	now := time.Now()
	st := loginAttempts[user]
	if st == nil {
		if len(loginAttempts) >= maxTrackedLoginNames {
			for k, v := range loginAttempts {
				if now.After(v.lockedUntil) && !v.lockedUntil.IsZero() || v.count == 0 {
					delete(loginAttempts, k)
				}
			}
			if len(loginAttempts) >= maxTrackedLoginNames {
				// drop one arbitrary entry to stay bounded
				for k := range loginAttempts {
					delete(loginAttempts, k)
					break
				}
			}
		}
		st = &loginAttempt{}
		loginAttempts[user] = st
	}
	if !st.lockedUntil.IsZero() && now.After(st.lockedUntil) {
		st.count = 0
		st.lockedUntil = time.Time{}
	}
	st.count++
	if st.count >= maxLoginAttempts {
		st.lockedUntil = now.Add(loginLockout)
	}
}

func resetFailedLogins(user string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	delete(loginAttempts, user)
}

// lockoutMessage reports the configured lockout window, not the live
// remaining time — simpler to read, and doesn't hand an attacker an exact
// countdown to when the lock lifts.
func lockoutMessage() string {
	return fmt.Sprintf("Too many failed login attempts. Contact administrator or Try again after %dh.", int(loginLockout.Hours()))
}

// ── Auth middleware ───────────────────────────────────────────────────────────

func sessionToken(r *http.Request) string {
	c, err := r.Cookie("lv_session")
	if err != nil {
		return ""
	}
	return c.Value
}

func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch authModeCurrent {
		case authModeRBAC:
			s, ok := sessionForToken(sessionToken(r))
			if !ok {
				http.Redirect(w, r, p("/login"), http.StatusFound)
				return
			}
			u := rbac.hasUser(s.username)
			if u == nil {
				http.Redirect(w, r, p("/login"), http.StatusFound)
				return
			}
			r = r.WithContext(withPrincipal(r.Context(), &principal{name: u.name, access: u.access}))
		case authModeLegacy:
			if auth.enabled && !validSession(sessionToken(r)) {
				http.Redirect(w, r, p("/login"), http.StatusFound)
				return
			}
			r = r.WithContext(withPrincipal(r.Context(), &principal{name: "admin", access: allowAllAccess}))
		default:
			r = r.WithContext(withPrincipal(r.Context(), &principal{name: "", access: allowAllAccess}))
		}
		next(w, r)
	}
}

// ── Login / logout handlers ───────────────────────────────────────────────────

func loginPageHandler(w http.ResponseWriter, r *http.Request) {
	if authModeCurrent == authModeOpen {
		http.Redirect(w, r, p("/browse/"), http.StatusFound)
		return
	}
	if s, ok := sessionForToken(sessionToken(r)); ok && (authModeCurrent != authModeRBAC || rbac.hasUser(s.username) != nil) {
		http.Redirect(w, r, p("/browse/"), http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := map[string]string{
		"Error":       "",
		"LoginAction": p("/login"),
		"LogoURL":     logoURL,
		"SessionTTL":  sessionTTLLabel(),
	}
	loginTmpl.Execute(w, data)
}

func loginPostHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	user := r.FormValue("username")
	pass := r.FormValue("password")

	if loginLockedFor(user) {
		w.WriteHeader(http.StatusTooManyRequests)
		loginTmpl.Execute(w, map[string]string{
			"Error":       lockoutMessage(),
			"LoginAction": p("/login"),
			"LogoURL":     logoURL,
			"SessionTTL":  sessionTTLLabel(),
			"Locked":      "1",
		})
		return
	}

	ok := false
	if authModeCurrent == authModeRBAC {
		ok = rbac.verifyLogin(user, pass) != nil
	} else {
		userOK := subtle.ConstantTimeCompare([]byte(user), []byte(auth.username)) == 1
		passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(auth.password)) == 1
		ok = userOK && passOK
	}
	if ok {
		resetFailedLogins(user)
		token, err := newSession(user)
		if err != nil {
			fmt.Printf("Failed to create session: %v\n", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		cookiePath := "/"
		if basePath != "" {
			cookiePath = basePath + "/"
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "lv_session",
			Value:    token,
			Path:     cookiePath,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(sessionTTL.Seconds()),
		})
		http.Redirect(w, r, p("/browse/"), http.StatusFound)
		return
	}

	recordFailedLogin(user)
	w.WriteHeader(http.StatusUnauthorized)
	loginTmpl.Execute(w, map[string]string{
		"Error":       "Invalid username or password",
		"LoginAction": p("/login"),
		"LogoURL":     logoURL,
		"SessionTTL":  sessionTTLLabel(),
	})
}

func logoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	deleteSession(sessionToken(r))
	cookiePath := "/"
	if basePath != "" {
		cookiePath = basePath + "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name: "lv_session", Value: "", Path: cookiePath,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	http.Redirect(w, r, p("/login"), http.StatusFound)
}
