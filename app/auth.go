package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strings"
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

// legacyAuth builds the single-user login from AUTH_USER and AUTH_PASSWORD. Only
// one of them is a mistake (a lost secret), which must not turn login off.
func legacyAuth(user, pass string) (authConfig, error) {
	if (user == "") != (pass == "") {
		return authConfig{}, errors.New("set both AUTH_USER and AUTH_PASSWORD, or neither to run without login")
	}
	return authConfig{enabled: user != "", username: user, password: pass}, nil
}

type authMode int

const (
	authModeOpen authMode = iota
	authModeLegacy
	authModeRBAC
)

var authModeCurrent = authModeOpen

// ── Login lockout ─────────────────────────────────────────────────────────────
// Failed logins are counted per client address and username, so a stranger
// cannot lock somebody else out. Resets on process restart, same as sessions —
// no persistence by design.

const (
	loginFirstLockout = time.Minute // doubles with every further failure
	maxTrackedLogins  = 100000      // keeps memory bounded
)

var (
	maxLoginAttempts = 5
	loginLockout     = time.Hour // longest single lockout

	// trustProxy takes the client address from X-Forwarded-For (TRUST_PROXY).
	trustProxy bool

	loginMu       sync.Mutex
	loginAttempts = map[loginKey]*loginAttempt{}
)

// loginKey is a hash, so long usernames cannot use up memory.
type loginKey [sha256.Size]byte

type loginAttempt struct {
	count       int
	last        time.Time
	lockedUntil time.Time
}

// clientAddr returns the client IP (the /64 network for IPv6, because one
// client usually owns all of it).
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if trustProxy {
		// Only the last entry was written by our proxy; the client can fake the rest.
		if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
			last := v[len(v)-1]
			host = strings.TrimSpace(last[strings.LastIndex(last, ",")+1:])
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		ap, err := netip.ParseAddrPort(host) // some proxies send ip:port
		if err != nil {
			return host
		}
		ip = ap.Addr()
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		if net64, err := ip.Prefix(64); err == nil {
			return net64.String()
		}
	}
	return ip.String()
}

func loginKeyFor(r *http.Request, user string) loginKey {
	return sha256.Sum256([]byte(clientAddr(r) + "\x00" + user))
}

// beginLogin counts a login attempt and reports whether it may go ahead. It
// counts before the password is checked, so parallel guesses can't slip past
// the limit; a successful login clears the count.
func beginLogin(key loginKey, now time.Time) bool {
	loginMu.Lock()
	defer loginMu.Unlock()
	stale := func(st *loginAttempt) bool {
		return now.After(st.lockedUntil) && now.Sub(st.last) > loginLockout
	}
	st := loginAttempts[key]
	if st != nil && now.Before(st.lockedUntil) {
		return false
	}
	if st == nil || stale(st) {
		if st == nil && len(loginAttempts) >= maxTrackedLogins {
			for k, v := range loginAttempts {
				if stale(v) {
					delete(loginAttempts, k)
				}
			}
			for k, v := range loginAttempts {
				if len(loginAttempts) < maxTrackedLogins {
					break
				}
				if !now.Before(v.lockedUntil) {
					delete(loginAttempts, k)
				}
			}
			if len(loginAttempts) >= maxTrackedLogins {
				// Only active locks left. Drop a random one: refusing instead
				// would let a flood block everybody's login.
				for k := range loginAttempts {
					delete(loginAttempts, k)
					break
				}
			}
		}
		st = &loginAttempt{}
		loginAttempts[key] = st
	}
	st.count++
	st.last = now
	if over := st.count - maxLoginAttempts; over >= 0 {
		st.lockedUntil = now.Add(min(loginFirstLockout<<min(over, 20), loginLockout))
	}
	return true
}

func resetFailedLogins(key loginKey) {
	loginMu.Lock()
	defer loginMu.Unlock()
	delete(loginAttempts, key)
}

const lockoutMessage = "Too many failed login attempts. Wait a while and try again, or contact your administrator."

// ── Auth middleware ───────────────────────────────────────────────────────────

func sessionToken(r *http.Request) string {
	c, err := r.Cookie("lv_session")
	if err != nil {
		return ""
	}
	return c.Value
}

// sessionPrincipal returns who the browser session belongs to, or nil if the
// request must log in first.
func sessionPrincipal(r *http.Request) *principal {
	if authModeCurrent == authModeOpen {
		return &principal{access: allowAllAccess}
	}
	s, ok := sessionForToken(sessionToken(r))
	if !ok {
		return nil
	}
	if authModeCurrent == authModeRBAC {
		u := rbac.hasUser(s.username)
		if u == nil {
			return nil
		}
		return &principal{name: u.name, access: u.access}
	}
	return &principal{name: "admin", access: allowAllAccess}
}

func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pr := sessionPrincipal(r)
		if pr == nil {
			http.Redirect(w, r, p("/login"), http.StatusFound)
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), pr)))
	}
}

// ── Login / logout handlers ───────────────────────────────────────────────────

// cookieSecure limits the session cookie to HTTPS (COOKIE_SECURE).
var cookieSecure bool

func setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: "lv_session", Value: value, Path: basePath + "/", MaxAge: maxAge,
		HttpOnly: true, Secure: cookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func loginPageHandler(w http.ResponseWriter, r *http.Request) {
	if sessionPrincipal(r) != nil {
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

// passwordSlots limits how many password hashes are computed at once. They are
// slow on purpose, so a login flood would otherwise take all CPU time.
var passwordSlots = make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2))

func loginPostHandler(w http.ResponseWriter, r *http.Request) {
	if authModeCurrent == authModeOpen { // no login, so no session to create
		http.Redirect(w, r, p("/browse/"), http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	user := r.FormValue("username")
	pass := r.FormValue("password")

	// Wait for a slot before counting the attempt: someone who gives up waiting
	// has not guessed a password.
	if authModeCurrent == authModeRBAC {
		select {
		case passwordSlots <- struct{}{}:
			defer func() { <-passwordSlots }()
		case <-r.Context().Done():
			return
		}
	}

	key := loginKeyFor(r, user)
	if !beginLogin(key, time.Now()) {
		w.WriteHeader(http.StatusTooManyRequests)
		loginTmpl.Execute(w, map[string]string{
			"Error":       lockoutMessage,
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
		resetFailedLogins(key)
		token, err := newSession(user)
		if err != nil {
			fmt.Printf("Failed to create session: %v\n", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		setSessionCookie(w, token, int(sessionTTL.Seconds()))
		http.Redirect(w, r, p("/browse/"), http.StatusFound)
		return
	}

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
	setSessionCookie(w, "", -1)
	http.Redirect(w, r, p("/login"), http.StatusFound)
}
