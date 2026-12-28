package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// ── Test helpers ─────────────────────────────────────────────────────────────

// reset puts every global back to its default and creates a small log tree.
func reset(t *testing.T) {
	t.Helper()
	logsDir = t.TempDir()
	authModeCurrent, auth, apiToken, rbac = authModeOpen, authConfig{}, "", nil
	remoteSources, remoteSourceOrder = map[string]*remoteSource{}, nil
	loginAttempts = map[loginKey]*loginAttempt{}
	maxLoginAttempts, loginLockout, trustProxy = 5, time.Hour, false
	writeLog(t, "team-a/app.log", "A-LINE\n")
	writeLog(t, "team-a2/app.log", "A2-LINE\n")
	writeLog(t, "team-b/secret.log", "B-SECRET\n")
}

func writeLog(t *testing.T, rel, content string) {
	t.Helper()
	fp := filepath.Join(logsDir, rel)
	if err := os.MkdirAll(filepath.Dir(fp), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fp, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// loginAs switches to RBAC with one user holding grants; returns a session token.
func loginAs(t *testing.T, grants ...string) string {
	t.Helper()
	acc, err := parseGrants(grants)
	if err != nil {
		t.Fatal(err)
	}
	authModeCurrent, auth.enabled = authModeRBAC, true
	rbac = &rbacStore{users: map[string]*rbacUser{"alice": {name: "alice", access: acc}}, tokenUsers: map[string]string{}}
	tok, err := newSession("alice")
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func testMux() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("/browse/", requireAuth(browseHandler))
	m.HandleFunc("/download/", requireAuth(downloadHandler))
	m.HandleFunc("/view/", requireAuth(viewHandler))
	m.HandleFunc("/tail/", requireAuth(tailPageHandler))
	m.HandleFunc("/tail-stream/", requireAuth(tailStreamHandler))
	m.HandleFunc("/api/files", requireAPIAuth(apiFilesHandler))
	m.HandleFunc("/api/read", requireAPIAuth(apiReadHandler))
	m.HandleFunc("/api/search", requireAPIAuth(apiSearchHandler))
	return m
}

func do(url, session, bearer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", url, nil)
	if session != "" {
		r.AddCookie(&http.Cookie{Name: "lv_session", Value: session})
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	testMux().ServeHTTP(w, r)
	return w
}

func wantCode(t *testing.T, what string, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Errorf("%s: got %d, want %d (%.200s)", what, w.Code, code, strings.TrimSpace(w.Body.String()))
	}
}

// ── Login modes ──────────────────────────────────────────────────────────────

func TestAPIAuthModes(t *testing.T) {
	const u = "/api/read?path=team-a/app.log"
	for _, c := range []struct {
		name          string
		mode          authMode
		token, bearer string
		loggedIn      bool
		want          int
	}{
		{"open, no token set", authModeOpen, "", "", false, 200},
		{"token only, none sent", authModeOpen, "s3cret", "", false, 401},
		{"token only, wrong", authModeOpen, "s3cret", "nope", false, 401},
		{"token only, right", authModeOpen, "s3cret", "s3cret", false, 200},
		{"login, nothing sent", authModeLegacy, "", "", false, 401},
		{"login, session", authModeLegacy, "", "", true, 200},
		{"login and token, token sent", authModeLegacy, "s3cret", "s3cret", false, 200},
		{"login and token, session", authModeLegacy, "s3cret", "", true, 200},
		{"login and token, nothing sent", authModeLegacy, "s3cret", "", false, 401},
		{"rbac, global token ignored", authModeRBAC, "s3cret", "s3cret", false, 401},
	} {
		t.Run(c.name, func(t *testing.T) {
			reset(t)
			authModeCurrent, auth.enabled, apiToken = c.mode, c.mode != authModeOpen, c.token
			session := ""
			if c.loggedIn {
				session, _ = newSession("admin")
			}
			wantCode(t, c.name, do(u, session, c.bearer), c.want)
		})
	}
}

// ── Lockout ──────────────────────────────────────────────────────────────────

func loginReq(addr, xff string) *http.Request {
	r := httptest.NewRequest("POST", "/login", nil)
	r.RemoteAddr = addr
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

func TestLockout(t *testing.T) {
	reset(t)
	now := time.Now()
	bad := loginKeyFor(loginReq("203.0.113.9:1000", ""), "admin")
	for i := range maxLoginAttempts {
		if !beginLogin(bad, now) {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if beginLogin(bad, now) {
		t.Error("not locked after the limit")
	}
	if !beginLogin(loginKeyFor(loginReq("198.51.100.7:1000", ""), "admin"), now) {
		t.Error("a stranger's failures locked out another address")
	}
	// First lock is a minute, the next one twice as long.
	now = now.Add(61 * time.Second)
	if !beginLogin(bad, now) {
		t.Error("still locked after a minute")
	}
	if beginLogin(bad, now.Add(90*time.Second)) {
		t.Error("second lock did not grow")
	}
	resetFailedLogins(bad)
	if !beginLogin(bad, now) {
		t.Error("success did not clear the lock")
	}
}

func TestLockSurvivesFlood(t *testing.T) {
	reset(t)
	now := time.Now()
	r := loginReq("203.0.113.9:1000", "")
	key := loginKeyFor(r, "admin")
	for range maxLoginAttempts {
		beginLogin(key, now)
	}
	for i := range maxTrackedLogins + 100 {
		beginLogin(loginKeyFor(r, fmt.Sprint("junk", i)), now)
	}
	if beginLogin(key, now) {
		t.Error("flooding with junk usernames removed an active lock")
	}
	if len(loginAttempts) > maxTrackedLogins {
		t.Errorf("tracked logins grew to %d", len(loginAttempts))
	}
}

func TestClientAddr(t *testing.T) {
	reset(t)
	if got := clientAddr(loginReq("10.0.0.1:5", "1.2.3.4")); got != "10.0.0.1" {
		t.Errorf("header trusted without TRUST_PROXY: %s", got)
	}
	if clientAddr(loginReq("[2001:db8::1]:5", "")) != clientAddr(loginReq("[2001:db8::2]:5", "")) {
		t.Error("addresses in one IPv6 /64 counted separately")
	}
	trustProxy = true
	if got := clientAddr(loginReq("10.0.0.1:5", "6.6.6.6, 1.2.3.4")); got != "1.2.3.4" {
		t.Errorf("client-supplied entry used: %s", got)
	}
}

// ── Folder permissions ───────────────────────────────────────────────────────

func TestRBACLocal(t *testing.T) {
	reset(t)
	s := loginAs(t, "local:/team-a")
	os.Symlink("../team-b/secret.log", filepath.Join(logsDir, "team-a/link.log"))
	wantCode(t, "granted", do("/api/read?path=team-a/app.log", s, ""), 200)
	for _, path := range []string{"team-a2/app.log", "team-b/secret.log", "team-a/../team-b/secret.log", "local:/team-b/secret.log", "team-a/link.log"} {
		wantCode(t, path, do("/api/read?path="+path, s, ""), 403)
	}
	for _, page := range []string{"browse/team-b", "download/team-b/secret.log", "view/team-b/secret.log", "tail/team-b/secret.log", "tail-stream/team-b/secret.log"} {
		wantCode(t, page, do("/"+page, s, ""), 403)
	}
	if b := do("/api/search?q=-", s, "").Body.String(); !strings.Contains(b, "A-LINE") || strings.Contains(b, "A2-LINE") || strings.Contains(b, "B-SECRET") {
		t.Errorf("search result: %s", b)
	}
}

// openTail starts a tail stream and returns its lines; the channel closes with the stream.
func openTail(t *testing.T, url, session string) <-chan string {
	t.Helper()
	srv := httptest.NewServer(testMux())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(func() { cancel(); srv.Close() })
	r, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+url, nil)
	r.AddCookie(&http.Cookie{Name: "lv_session", Value: session})
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("tail status %d", resp.StatusCode)
	}
	lines := make(chan string, 1000)
	go func() {
		defer close(lines)
		defer resp.Body.Close()
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	return lines
}

// sawLine reports whether text arrives within d.
func sawLine(lines <-chan string, text string, d time.Duration) bool {
	timeout := time.After(d)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return false
			}
			if strings.Contains(l, text) {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

func TestTailRotation(t *testing.T) {
	reset(t)
	s := loginAs(t, "local:/team-a")
	app := filepath.Join(logsDir, "team-a/app.log")
	lines := openTail(t, "/tail-stream/team-a/app.log", s)
	if !sawLine(lines, "A-LINE", 5*time.Second) {
		t.Fatal("no backlog")
	}
	os.Remove(app)
	os.Symlink("../team-b/secret.log", app)
	if sawLine(lines, "B-SECRET", 1500*time.Millisecond) {
		t.Fatal("tail followed a symlink out of the granted folder")
	}
	os.Remove(app)
	writeLog(t, "team-a/app.log", "NEW-FILE\n")
	if !sawLine(lines, "NEW-FILE", 5*time.Second) {
		t.Error("tail did not follow a normal rotation")
	}
}

// ── Page links ───────────────────────────────────────────────────────────────

var hrefRe = regexp.MustCompile(`href="(/(?:browse|view|tail|download)/[^"]*)"`)

// checkLinks opens every app link on a page and returns how many it found.
func checkLinks(t *testing.T, page string) int {
	t.Helper()
	w := do(page, "", "")
	wantCode(t, page, w, 200)
	links := hrefRe.FindAllStringSubmatch(w.Body.String(), -1)
	for _, m := range links {
		wantCode(t, page+" links to "+m[1], do(m[1], "", ""), 200)
	}
	return len(links)
}

func TestPageLinks(t *testing.T) {
	reset(t)
	writeLog(t, "team-a/big.log", strings.Repeat("0123456789\n", 600000)) // over 5 MB: shows the download link
	for page, atLeast := range map[string]int{"/browse/": 3, "/browse/team-a": 6, "/view/team-a/app.log": 1, "/view/team-a/big.log": 2, "/tail/team-a/app.log": 1} {
		if n := checkLinks(t, page); n < atLeast {
			t.Errorf("%s: only %d links found", page, n)
		}
	}
}
