package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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

func TestLegacyAuthNeedsBoth(t *testing.T) {
	for _, c := range [][2]string{{"admin", ""}, {"", "pw"}} {
		if _, err := legacyAuth(c[0], c[1]); err == nil {
			t.Errorf("user %q with password %q accepted", c[0], c[1])
		}
	}
	if a, err := legacyAuth("", ""); err != nil || a.enabled {
		t.Errorf("neither set: %+v %v", a, err)
	}
	if a, err := legacyAuth("admin", "pw"); err != nil || !a.enabled {
		t.Errorf("both set: %+v %v", a, err)
	}
}

func TestRBACLogin(t *testing.T) {
	reset(t)
	loginAs(t, "local:/team-a")
	h, _ := makePasswordHash("right")
	rbac.users["alice"].passwordHash, _ = parsePasswordHash(h)
	rbac.dummyHash = rbac.users["alice"].passwordHash
	for pass, want := range map[string]int{"right": 302, "wrong": 401} {
		r := httptest.NewRequest("POST", "/login", strings.NewReader("username=alice&password="+pass))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		loginPostHandler(w, r)
		wantCode(t, pass, w, want)
	}
	// Giving up while waiting for a slot is not a failed attempt.
	for range cap(passwordSlots.slots) {
		passwordSlots.slots <- struct{}{}
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	loginAttempts = map[loginKey]*loginAttempt{}
	loginPostHandler(httptest.NewRecorder(), httptest.NewRequestWithContext(gone, "POST", "/login", nil))
	if len(loginAttempts) != 0 {
		t.Error("an abandoned login was counted")
	}
	for range cap(passwordSlots.slots) {
		<-passwordSlots.slots
	}
	if len(passwordSlots.slots) != 0 {
		t.Error("password slot not given back")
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
	const locked = 500
	for i := range locked {
		for range maxLoginAttempts {
			beginLogin(loginKeyFor(r, fmt.Sprint("locked", i)), now)
		}
	}
	for i := range maxTrackedLogins + 100 {
		beginLogin(loginKeyFor(r, fmt.Sprint("junk", i)), now)
	}
	for i := range locked {
		if beginLogin(loginKeyFor(r, fmt.Sprint("locked", i)), now) {
			t.Fatal("flooding with junk usernames removed an active lock")
		}
	}
	if len(loginAttempts) > maxTrackedLogins {
		t.Errorf("tracked logins grew to %d", len(loginAttempts))
	}
}

func TestFullLockTableStillAllowsLogin(t *testing.T) {
	reset(t)
	now := time.Now()
	flood := loginReq("203.0.113.9:1000", "")
	for i := range maxTrackedLogins {
		key := loginKeyFor(flood, fmt.Sprint("u", i))
		for range maxLoginAttempts {
			beginLogin(key, now)
		}
	}
	if !beginLogin(loginKeyFor(loginReq("198.51.100.7:1", ""), "admin"), now) {
		t.Error("a flood from one address blocked a login from another")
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
	if got := clientAddr(loginReq("10.0.0.1:5", "1.2.3.4:40001")); got != "1.2.3.4" {
		t.Errorf("port kept: %s", got)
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
	// A missing file elsewhere must look the same as an existing one.
	wantCode(t, "missing, not granted", do("/download/team-b/nope.log", s, ""), 403)
	wantCode(t, "missing, granted", do("/download/team-a/nope.log", s, ""), 404)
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
	writeLog(t, "team-a/app.log", "NEW-FILE\n")
	if !sawLine(lines, "NEW-FILE", 5*time.Second) {
		t.Error("tail did not follow a normal rotation")
	}
	os.Remove(app)
	os.Symlink("../team-b/secret.log", app)
	timeout := time.After(5 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return // stream ended: reconnecting checks access again
			}
			if strings.Contains(l, "B-SECRET") {
				t.Fatal("tail followed a symlink out of the granted folder")
			}
		case <-timeout:
			t.Fatal("tail still open on a path that became a symlink")
		}
	}
}

// Every event id must be the offset right after the lines sent so far, or lines
// repeat after a reconnect. Large output is flushed in several events.
func TestTailEventIDs(t *testing.T) {
	reset(t)
	s := loginAs(t, "local:/team-a")
	line := strings.Repeat("x", 299)
	writeLog(t, "team-a/app.log", strings.Repeat(line+"\n", 2000))
	pos, events, seen := -1, 0, 0
	for l := range openTail(t, "/tail-stream/team-a/app.log?n=2000", s) {
		if id, ok := strings.CutPrefix(l, "id: "); ok {
			off, _, _ := strings.Cut(id, "-")
			n, _ := strconv.Atoi(off)
			// The id line comes before its data lines, so compare one event later.
			if pos >= 0 && events > 0 && pos != seen*300 {
				t.Fatalf("event %d has id %d after %d bytes of lines", events, pos, seen*300)
			}
			pos = n
			events++
		} else if l == "data: "+line {
			seen++
		}
		if seen == 2000 {
			break
		}
	}
	if events < 3 || pos != 2000*300 {
		t.Errorf("events %d, last id %d", events, pos)
	}
}

// A user who can write to their own log folder swaps a file and a symlink while
// downloading it. The check and the open must agree on the file.
func TestSymlinkSwapRace(t *testing.T) {
	reset(t)
	s := loginAs(t, "local:/team-a")
	target, tmp := filepath.Join(logsDir, "team-a/x.log"), filepath.Join(logsDir, "team-a/tmp")
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			os.Symlink("../team-b/secret.log", tmp)
			os.Rename(tmp, target)
			os.WriteFile(tmp, []byte("ok\n"), 0644)
			os.Rename(tmp, target)
		}
	}()
	defer func() { close(stop); <-stopped }()
	served := 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		b := do("/download/team-a/x.log", s, "").Body.String()
		if strings.Contains(b, "B-SECRET") {
			t.Fatal("download followed a symlink swapped in after the access check")
		}
		if b == "ok\n" {
			served++
		}
	}
	if served == 0 {
		t.Error("the race never served the real file; the test proves nothing")
	}
}

func TestTailEndsAfterLogout(t *testing.T) {
	defer func(d time.Duration) { tailHeartbeat = d }(tailHeartbeat)
	tailHeartbeat = 100 * time.Millisecond
	for _, path := range []string{"team-a/app.log", "web:/nginx/app.log"} {
		reset(t)
		startAgent(t)
		s := loginAs(t, "local:/team-a", "web:/nginx")
		lines := openTail(t, "/tail-stream/"+path, s)
		if !sawLine(lines, "ping", 5*time.Second) {
			t.Fatal("no heartbeat")
		}
		deleteSession(s)
		timeout := time.After(5 * time.Second)
		for open := true; open; {
			select {
			case _, open = <-lines:
			case <-timeout:
				t.Fatalf("%s: tail still open after logout", path)
			}
		}
	}
}

func TestGrants(t *testing.T) {
	reset(t)
	writeLog(t, "my app/app.log", "x\n")
	os.Symlink("team-a", filepath.Join(logsDir, "current"))
	s := loginAs(t, "local:/my app", "local:/typo", "local:/current")
	wantCode(t, "folder with a space", do("/api/read?path=my%20app/app.log", s, ""), 200)
	w := strings.Join(localGrantWarnings(), "\n")
	if !strings.Contains(w, `"typo": path not found`) || !strings.Contains(w, `grant its target "team-a"`) || strings.Contains(w, "my app") {
		t.Errorf("warnings: %s", w)
	}
	for _, g := range []string{"nope:/x", "local:/a/../b", "local:x", "local:/", "local:/a/"} {
		if _, err := parseGrants([]string{g}); err == nil {
			t.Errorf("grant %q accepted", g)
		}
	}
}

// podLogs creates pod-style folders whose names share prefixes.
func podLogs(t *testing.T) {
	t.Helper()
	writeLog(t, "pods/shop_web-1/web/0.log", "P-WEB1\n")
	writeLog(t, "pods/shop_web-2/web/0.log", "P-WEB2\n")
	writeLog(t, "pods/shop_db-1/db/0.log", "P-DB\n")
	writeLog(t, "pods/other/0.log", "P-OTHER\n")
	writeLog(t, "shop_web-9/0.log", "P-OUTSIDE\n")
	os.Symlink("shop_db-1", filepath.Join(logsDir, "pods/shop_web-link"))
}

// checkPodAccess checks that only the shop_web-* pods under root can be seen.
func checkPodAccess(t *testing.T, s, root string) {
	t.Helper()
	for path, code := range map[string]int{
		"pods/shop_web-1/web/0.log": 200, "pods/shop_web-2/web/0.log": 200,
		"pods/shop_db-1/db/0.log": 403, "pods/other/0.log": 403, "shop_web-9/0.log": 403,
		"pods/shop_web-link/db/0.log": 403, "pods/shop_web-1/../shop_db-1/db/0.log": 403,
		"pods/shop_web-*/web/0.log": 404,
	} {
		wantCode(t, root+path, do("/api/read?path="+root+path, s, ""), code)
	}
	wantCode(t, "download", do("/download/"+root+"pods/shop_web-1/web/0.log", s, ""), 200)
	wantCode(t, "download, not granted", do("/download/"+root+"pods/shop_db-1/db/0.log", s, ""), 403)
	for _, url := range []string{
		"/api/files?path=" + root, "/api/files?path=" + root + "pods", "/api/files?recursive=true&path=" + root,
		"/api/search?q=P-&path=" + root, "/api/search?q=P-&path=" + root + "pods", "/browse/" + root + "pods",
	} {
		w := do(url, s, "")
		wantCode(t, url, w, 200)
		b := w.Body.String()
		if strings.Contains(b, "shop_db") || strings.Contains(b, "other") || strings.Contains(b, "shop_web-9") || strings.Contains(b, "P-DB") {
			t.Errorf("%s shows too much: %s", url, b)
		}
		if !strings.Contains(b, "pods") || (url != "/api/files?path="+root && (!strings.Contains(b, "shop_web-1") || !strings.Contains(b, "shop_web-2"))) {
			t.Errorf("%s shows too little: %s", url, b)
		}
	}
	// A pod created after the login is covered too.
	writeLog(t, "pods/shop_web-new/web/0.log", "P-NEW\n")
	wantCode(t, "new pod", do("/api/read?path="+root+"pods/shop_web-new/web/0.log", s, ""), 200)
	if b := do("/api/search?q=P-NEW&path="+root, s, "").Body.String(); !strings.Contains(b, "shop_web-new") {
		t.Errorf("new pod not found: %s", b)
	}
}

func TestWildcardGrantLocal(t *testing.T) {
	reset(t)
	podLogs(t)
	checkPodAccess(t, loginAs(t, "local:/pods/shop_web-*"), "")
	if _, err := parseGrants([]string{"local:/*"}); err == nil {
		t.Error(`grant "local:/*" accepted`)
	}
	// A "*" elsewhere is an ordinary character, as before.
	s := loginAs(t, "local:/pods/*_web-1")
	wantCode(t, "star in the middle", do("/api/read?path=pods/shop_web-1/web/0.log", s, ""), 403)
}

func TestWildcardGrantRemote(t *testing.T) {
	reset(t)
	startAgent(t)
	podLogs(t)
	checkPodAccess(t, loginAs(t, "web:/pods/shop_web-*"), "web:/")

	s := loginAs(t, "web:/pods/none-*", "web:/gone/x-*", "web:/nginx", "down:/pods/x-*")
	wantCode(t, "no match yet", do("/api/files?path=web:/pods", s, ""), 200)
	wantCode(t, "missing parent", do("/api/files?path=web:/gone", s, ""), 200)
	wantCode(t, "agent down", do("/api/files?path=down:/", s, ""), 502)
	if b := do("/api/search?q=R-&path=web:/", s, "").Body.String(); !strings.Contains(b, "R-NGINX") || strings.Contains(b, "R-DB") {
		t.Errorf("plain grant next to wildcards: %s", b)
	}
}

func TestWildcardGrantFromGroup(t *testing.T) {
	acc, err := parseGrants(nil)
	if err != nil {
		t.Fatal(err)
	}
	reset(t)
	group, err := parseGrants([]string{"local:/team-*"})
	if err != nil {
		t.Fatal(err)
	}
	mergeAccess(acc, group)
	if !acc.HasSource(localSource) || !acc.Allows(localSource, "team-a/app.log") || acc.Allows(localSource, "tea") {
		t.Error("wildcard grant of a group not applied")
	}
}

// ── Remote agent ─────────────────────────────────────────────────────────────

// startAgent serves the test's log tree as agent "web" (with a nginx and a db
// folder), plus "bad" with a wrong token and "down" that nobody answers.
func startAgent(t *testing.T) {
	t.Helper()
	writeLog(t, "nginx/app.log", "R-NGINX\n")
	writeLog(t, "nginx/sub/app.log", "R-SUB\n")
	writeLog(t, "nginx2/app.log", "R-NGINX2\n")
	writeLog(t, "db/secret.log", "R-DB\n")
	os.Symlink("../db/secret.log", filepath.Join(logsDir, "nginx/link.log"))
	srv := httptest.NewServer(agentMux("agent-token"))
	t.Cleanup(srv.Close)
	remoteSourceOrder = []string{"bad", "down", "web"}
	for id, c := range map[string][2]string{"web": {srv.URL, "agent-token"}, "bad": {srv.URL, "wrong"}, "down": {"http://127.0.0.1:1", "x"}} {
		remoteSources[id] = &remoteSource{id: id, apiBase: c[0], token: c[1], client: http.DefaultClient, streamClient: http.DefaultClient}
	}
}

func TestRemoteAgent(t *testing.T) {
	reset(t)
	startAgent(t)
	remoteSourceOrder = append(remoteSourceOrder, "hidden")
	remoteSources["hidden"] = remoteSources["web"]
	writeLog(t, "single/one.log", "R-ONE\n")
	os.Symlink("db", filepath.Join(logsDir, "cur"))
	s := loginAs(t, "web:/nginx", "web:/nginx/sub", "web:/gone", "web:/cur", "web:/single/one.log", "bad:*", "down:*")

	wantCode(t, "granted", do("/api/read?path=web:/nginx/app.log", s, ""), 200)
	for _, path := range []string{"web:/nginx2/app.log", "web:/db/secret.log", "web:/nginx/../db/secret.log", "web:/nginx/link.log"} {
		wantCode(t, path, do("/api/read?path="+path, s, ""), 403)
		wantCode(t, path, do("/download/"+strings.Replace(path, "nginx/../", "", 1), s, ""), 403)
	}
	for _, path := range []string{"bad:/nginx/app.log", "down:/nginx/app.log"} {
		wantCode(t, path, do("/api/read?path="+path, s, ""), 502)
	}
	w := do("/browse/bad:/", s, "")
	wantCode(t, "wrong agent token in the UI", w, 502)
	if !strings.Contains(w.Body.String(), "rejected the agent token") {
		t.Errorf("unclear message: %s", w.Body.String())
	}

	// "gone" doesn't exist and "nginx/sub" is inside "nginx": neither may break
	// or repeat results.
	list := do("/api/files?recursive=true&path=web:/", s, "")
	wantCode(t, "recursive list", list, 200)
	if n := strings.Count(list.Body.String(), "nginx/sub/app.log"); n != 1 {
		t.Errorf("nginx/sub/app.log listed %d times", n)
	}
	if b := list.Body.String(); !strings.Contains(b, `"web:/single/one.log"`) || strings.Contains(b, "db/secret.log") {
		t.Errorf("recursive list: %s", b)
	}
	// None of these files has timestamps: a time search fails only as a whole.
	wantCode(t, "invalid regex", do("/api/search?q=(&regex=true&path=web:/", s, ""), 400)
	wantCode(t, "file without timestamps", do("/api/search?q=R-&from=06:00&path=web:/", s, ""), 200)
	search := do("/api/search?q=R-&path=web:/", s, "")
	wantCode(t, "search", search, 200)
	if b := search.Body.String(); !strings.Contains(b, "R-NGINX") || !strings.Contains(b, "R-SUB") || strings.Contains(b, "R-NGINX2") || strings.Contains(b, "R-DB") {
		t.Errorf("search result: %s", b)
	}

	// A user without local grants still finds the remote sources, and only those.
	if b := do("/api/files", s, "").Body.String(); !strings.Contains(b, `"web:/"`) || strings.Contains(b, "team-") || strings.Contains(b, "hidden") {
		t.Errorf("top-level list: %s", b)
	}
}

func TestAgentAuth(t *testing.T) {
	reset(t)
	mux := agentMux("agent-token")
	for _, c := range []struct {
		token, url string
		want       int
	}{
		{"", "/v1/read?path=team-a/app.log", 401},
		{"wrong", "/v1/read?path=team-a/app.log", 401},
		{"agent-token", "/v1/read?path=team-a/app.log", 200},
		{"agent-token", "/v1/read?path=team-b/secret.log&scope=team-a", 403},
		{"agent-token", "/v1/stat?path=team-b/secret.log&scope=team-a", 403},
		{"agent-token", "/v1/download?path=team-b/secret.log&scope=team-a", 403},
		{"agent-token", "/v1/tail?path=team-b/secret.log&scope=team-a", 403},
		{"agent-token", "/v1/files?path=team-b&scope=team-a", 403},
		{"agent-token", "/v1/read?path=team-a/app.log&scope=..", 403},
	} {
		r := httptest.NewRequest("GET", c.url, nil)
		r.Header.Set("Authorization", "Bearer "+c.token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		wantCode(t, c.token+" "+c.url, w, c.want)
	}
}

// ── Reading ──────────────────────────────────────────────────────────────────

func TestSearchStopsWhenCancelled(t *testing.T) {
	reset(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, path := range []string{"", "team-a/app.log"} {
		if res, err := searchLogs(ctx, path, SearchOptions{Query: "LINE"}); err == nil {
			t.Errorf("search of %q ran after cancel: %+v", path, res)
		}
	}
	// A scan that is already running must stop too.
	ctx, cancel = context.WithCancel(context.Background())
	lf, err := openLog(ctx, filepath.Join(logsDir, "team-a/app.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	r, _ := lf.reader(0)
	cancel()
	if _, err := r.ReadByte(); err != context.Canceled {
		t.Errorf("read after cancel: %v", err)
	}
}

func TestSearchWaitsForSlot(t *testing.T) {
	reset(t)
	for range cap(searchSlots.slots) {
		searchSlots.slots <- struct{}{}
	}
	done := make(chan error, 1)
	go func() {
		_, err := searchLogs(context.Background(), "", SearchOptions{Query: "LINE"})
		done <- err
	}()
	select {
	case <-done:
		t.Error("search ran although all slots were taken")
	case <-time.After(200 * time.Millisecond):
	}
	for range cap(searchSlots.slots) {
		<-searchSlots.slots
	}
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("search did not start when a slot became free")
	}
	if len(searchSlots.slots) != 0 {
		t.Error("search kept its slot")
	}
}

func TestSmallSearchPassesBigOnes(t *testing.T) {
	defer func(d time.Duration) { searchTurn = d }(searchTurn)
	searchTurn = 10 * time.Millisecond
	reset(t)
	writeLog(t, "team-b/big.log", strings.Repeat(strings.Repeat("abcdefghi ", 20)+"\n", 500000))
	ctx, cancel := context.WithCancel(context.Background())
	bigDone := make(chan struct{}, cap(searchSlots.slots))
	for range cap(searchSlots.slots) {
		go func() {
			searchLogs(ctx, "team-b", SearchOptions{Query: "zzz"})
			bigDone <- struct{}{}
		}()
	}
	for len(searchSlots.slots) < cap(searchSlots.slots) {
		time.Sleep(time.Millisecond)
	}
	if res, err := searchLogs(context.Background(), "team-a", SearchOptions{Query: "LINE"}); err != nil || len(res.Matches) != 1 {
		t.Errorf("small search: %+v %v", res, err)
	}
	if len(bigDone) > 0 {
		t.Error("the small search had to wait for a big one to finish")
	}
	cancel()
	for range cap(searchSlots.slots) {
		<-bigDone
	}
	if len(searchSlots.slots) != 0 {
		t.Errorf("%d slots still taken", len(searchSlots.slots))
	}
}

func TestMissingAccessMeansDenied(t *testing.T) {
	reset(t)
	if _, _, err := resolveLocalAuthorized("team-b/secret.log", nil, true); err != errOutside {
		t.Errorf("got %v", err)
	}
}

func TestUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	reset(t)
	startAgent(t)
	dir := filepath.Join(logsDir, "locked")
	os.Mkdir(dir, 0)
	defer os.Chmod(dir, 0755)
	for _, u := range []string{"/browse/locked", "/api/files?path=locked", "/browse/web:/locked", "/api/files?path=web:/locked"} {
		w := do(u, "", "")
		wantCode(t, u, w, 403)
		if !strings.Contains(w.Body.String(), "no file permission") {
			t.Errorf("%s: unclear message: %s", u, w.Body.String())
		}
	}
	s := loginAs(t, "local:/team-a", "local:/locked/app")
	if w := strings.Join(localGrantWarnings(), "\n"); !strings.Contains(w, "no file permission") {
		t.Errorf("warning gives the wrong reason: %s", w)
	}
	s = loginAs(t, "local:/team-a")
	if b := do("/browse/locked", s, "").Body.String(); strings.Contains(b, "file permission") {
		t.Error("a user without a grant learns about the folder")
	}
}

func TestSymlinkedFileCountsOnce(t *testing.T) {
	reset(t)
	os.Symlink("app.log", filepath.Join(logsDir, "team-a/current.log"))
	for _, u := range []string{"/api/files?recursive=true", "/api/search?q=A-LINE"} {
		if n := strings.Count(do(u, "", "").Body.String(), `"path":"team-a/app.log"`); n != 1 {
			t.Errorf("%s: file reported %d times", u, n)
		}
	}
}

func TestSecureCookie(t *testing.T) {
	defer func() { cookieSecure = false }()
	for _, on := range []bool{false, true} {
		cookieSecure = on
		w := httptest.NewRecorder()
		setSessionCookie(w, "x", 60)
		if c := w.Result().Cookies()[0]; c.Secure != on || !c.HttpOnly {
			t.Errorf("COOKIE_SECURE=%v gave %+v", on, c)
		}
	}
}

func TestDownloadResumes(t *testing.T) {
	reset(t)
	r := httptest.NewRequest("GET", "/download/team-a/app.log", nil)
	r.Header.Set("Range", "bytes=2-")
	w := httptest.NewRecorder()
	testMux().ServeHTTP(w, r)
	if w.Code != http.StatusPartialContent || w.Body.String() != "LINE\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("got %d %q", w.Code, w.Body.String())
	}
}

func TestTimeWindow(t *testing.T) {
	reset(t)
	writeLog(t, "iso.log", "2026-01-02 05:59:59 early\n2026-01-02 06:00:00 first\n  stack trace\n2026-01-02 07:00:00 late\n")
	writeLog(t, "clf.log", "- [02/Jan/2026:06:00:00 +0000] first\n- [02/Jan/2026:07:00:00 +0000] late\n")
	res, err := readLog(context.Background(), "iso.log", ReadOptions{From: "2026-01-02 06:00", To: "2026-01-02 07:00"})
	if err != nil || len(res.Lines) != 2 || !strings.Contains(res.Lines[0].Text, "first") || !strings.Contains(res.Lines[1].Text, "stack trace") {
		t.Errorf("iso window: %+v %v", res, err)
	}
	res, err = readLog(context.Background(), "clf.log", ReadOptions{From: "2026-01-02T06:30:00Z"})
	if err != nil || len(res.Lines) != 1 || !strings.Contains(res.Lines[0].Text, "late") {
		t.Errorf("clf window: %+v %v", res, err)
	}
}

// Dates inside messages must not end or misdirect a time window.
func TestTimeWindowWithDatesInMessages(t *testing.T) {
	reset(t)
	var b strings.Builder
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)
	for i := range 20000 {
		fmt.Fprintf(&b, "%s entry %d\n  created 2020-01-01 00:00:00\n  expires 2030-01-01 00:00:00\n", at.Format("2006-01-02 15:04:05"), i)
		at = at.Add(time.Second)
	}
	writeLog(t, "mixed.log", b.String())
	for _, start := range []int{0, 7000, 19000} {
		from := time.Date(2026, 1, 2, 0, 0, start, 0, time.Local)
		res, err := searchLogs(context.Background(), "mixed.log", SearchOptions{
			Query: " entry ", Limit: 500, From: from.Format("2006-01-02 15:04:05"), To: from.Add(100 * time.Second).Format("2006-01-02 15:04:05"),
		})
		if err != nil || len(res.Matches) != 100 || !strings.HasSuffix(res.Matches[0].Text, fmt.Sprint(" entry ", start)) {
			t.Errorf("window at entry %d: %d matches, %v", start, len(res.Matches), err)
		}
	}
}

// An indented date belongs to the entry above it, and so do the lines after it.
func TestIndentedDatesBelongToEntry(t *testing.T) {
	reset(t)
	writeLog(t, "w.log", "2026-01-02 06:00:00 ERROR token\n  expires 2030-01-01 00:00:00\n  at main.go:1\n2026-01-02 08:00:00 later\n")
	writeLog(t, "json.log", "{\n  \"time\": \"2026-01-02 06:00:00\"\n}\n{\n  \"time\": \"2026-01-02 08:00:00\"\n}\n")
	writeLog(t, "banner.log", "started 2026-01-02 04:00:00\n{\n  \"time\": \"2026-01-02 06:00:00\"\n}\n{\n  \"time\": \"2026-01-02 08:00:00\"\n}\n")
	for name, want := range map[string]int{"w.log": 3, "json.log": 3, "banner.log": 3} {
		res, err := readLog(context.Background(), name, ReadOptions{From: "2026-01-02 05:00", To: "2026-01-02 07:00"})
		if err != nil || len(res.Lines) != want || !strings.Contains(res.FileLast, "08:00:00") {
			t.Errorf("%s: %+v %v, want %d lines", name, res, err, want)
		}
	}
}

func TestReplySizeLimit(t *testing.T) {
	reset(t)
	writeLog(t, "big.log", strings.Repeat(strings.Repeat("ERROR x ", 500)+"\n", 3000))
	size := func(v any) int { b, _ := json.Marshal(v); return len(b) }
	const most = maxResultBytes * 5 / 4 // plus field names and one last line
	bg := context.Background()
	s, err := searchLogs(bg, "", SearchOptions{Query: "ERROR", Limit: 500, Context: 10})
	if err != nil || !s.Truncated || len(s.Matches) == 0 || size(s) > most {
		t.Errorf("search: %d matches, truncated %v, %d bytes, %v", len(s.Matches), s.Truncated, size(s), err)
	}
	tail, err := readLog(bg, "big.log", ReadOptions{Tail: 2000})
	if err != nil || tail.Note == "" || size(tail) > most || tail.Lines[len(tail.Lines)-1].N != 3000 {
		t.Errorf("tail: %d lines, note %q, %d bytes, %v", len(tail.Lines), tail.Note, size(tail), err)
	}
	// Paging with the cursor still reaches every line exactly once.
	next, cursor := 1, int64(0)
	for {
		page, err := readLog(bg, "big.log", ReadOptions{Limit: 2000, Cursor: cursor})
		if err != nil || size(page) > most {
			t.Fatalf("page: %d bytes, %v", size(page), err)
		}
		for _, l := range page.Lines {
			if l.N != next {
				t.Fatalf("got line %d, want %d", l.N, next)
			}
			next++
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if next != 3001 {
		t.Errorf("paging ended at line %d", next-1)
	}
}

func TestSearchReportsUnreadableFiles(t *testing.T) {
	reset(t)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	for i := range 20000 {
		fmt.Fprintln(zw, "line", i*7919)
	}
	zw.Close()
	writeLog(t, "team-a/cut.log.gz", gz.String()[:gz.Len()/2])
	want := 1
	if os.Geteuid() != 0 { // root can read everything
		os.Chmod(filepath.Join(logsDir, "team-b/secret.log"), 0)
		os.Chmod(filepath.Join(logsDir, "team-a2"), 0)
		defer os.Chmod(filepath.Join(logsDir, "team-a2"), 0755)
		want = 3
	}
	res, err := searchLogs(context.Background(), "", SearchOptions{Query: "A-LINE"})
	if err != nil || len(res.Matches) != 1 || res.FilesUnreadable != want {
		t.Errorf("%+v %v, want %d unreadable", res, err, want)
	}
}

func TestRemoteTimeout(t *testing.T) {
	reset(t)
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer srv.Close()
	remoteSourceOrder = []string{"web"}
	remoteSources["web"] = &remoteSource{id: "web", apiBase: srv.URL, token: "x", client: &http.Client{Timeout: 50 * time.Millisecond}}
	wantCode(t, "slow agent", do("/api/search?q=x&path=web:/", "", ""), 504)
	wantCode(t, "slow agent, merged", do("/api/search?q=x&path=web:/", loginAs(t, "web:/a", "web:/b"), ""), 504)

	half := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "{")
		w.(http.Flusher).Flush()
		<-stop
	}))
	defer half.Close()
	defer close(stop) // first, so both servers can close
	remoteSources["web"].apiBase = half.URL
	wantCode(t, "slow in the middle of the reply", do("/api/search?q=x&path=web:/", loginAs(t, "web:*"), ""), 504)
}

func TestNamedPipeDoesNotBlock(t *testing.T) {
	reset(t)
	if out, err := exec.Command("mkfifo", filepath.Join(logsDir, "team-a/pipe")).CombinedOutput(); err != nil {
		t.Skipf("mkfifo: %v %s", err, out)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := searchLogs(context.Background(), "team-a", SearchOptions{Query: "LINE"}); err != nil || len(res.Matches) != 1 || res.FilesUnreadable != 0 {
			t.Errorf("search: %+v %v", res, err)
		}
		if _, err := listLogs(context.Background(), "team-a", true, true); err != nil {
			t.Error(err)
		}
		for _, page := range []string{"/view/", "/download/", "/tail-stream/"} {
			if w := do(page+"team-a/pipe", "", ""); w.Code == 200 {
				t.Errorf("%s opened a pipe", page)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stuck on a named pipe")
	}
}

func TestMCPTextIsNotEscaped(t *testing.T) {
	reset(t)
	writeLog(t, "x.log", "<a href=\"x\">&</a>\n")
	out, rerr := mcpCallTool(context.Background(), "read_log", json.RawMessage(`{"path":"x.log"}`))
	if s := fmt.Sprint(out); rerr != nil || strings.Contains(s, `\u003c`) {
		t.Errorf("%s %v", s, rerr)
	}
}

func TestRotatedTailClosesFile(t *testing.T) {
	reset(t)
	fp := filepath.Join(logsDir, "team-a/app.log")
	fi, err := os.Stat(fp)
	if err != nil {
		t.Fatal(err)
	}
	w, sub, _, err := tailStreams.subscribe("team-a/app.log", fi)
	if err != nil {
		t.Fatal(err)
	}
	first := w.f
	os.Remove(fp)
	writeLog(t, "team-a/app.log", "NEW\n")
	w.mu.Lock()
	w.pollLocked()
	current := w.f
	w.mu.Unlock()
	if current == first {
		t.Fatal("rotation not noticed")
	}
	tailStreams.unsubscribe(w, sub)
	for range 100 {
		if _, err := current.Stat(); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("file still open after the last viewer left")
}

func TestParseTimeArg(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 30, 0, 0, time.Local)
	for in, want := range map[string]time.Time{
		"":                     {},
		"06:00":                time.Date(2026, 3, 1, 6, 0, 0, 0, time.Local),
		"yesterday":            time.Date(2026, 2, 28, 0, 0, 0, 0, time.Local),
		"-2h":                  now.Add(-2 * time.Hour),
		"30m ago":              now.Add(-30 * time.Minute),
		"2026-01-02 06:00":     time.Date(2026, 1, 2, 6, 0, 0, 0, time.Local),
		"2026-01-02T06:00:00Z": time.Date(2026, 1, 2, 6, 0, 0, 0, time.UTC),
	} {
		if got, err := parseTimeArg(in, now); err != nil || !got.Equal(want) {
			t.Errorf("%q: got %v %v, want %v", in, got, err, want)
		}
	}
	if _, err := parseTimeArg("soon", now); err == nil {
		t.Error("nonsense accepted")
	}
	if _, err := parseTimeRange("07:00", "06:00", now); err == nil {
		t.Error("reversed range accepted")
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
		wantCode(t, page+" links to "+m[1], do(html.UnescapeString(m[1]), "", ""), 200)
	}
	return len(links)
}

func TestTailPageScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	if out, err := exec.Command(node, "testdata/tailpage.cjs", "templates.go").CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestFolderNamedLikeLocalSource(t *testing.T) {
	reset(t)
	writeLog(t, "local:x/app.log", "ODD\n")
	startAgent(t)
	for _, u := range []string{"/browse/local:x", "/view/local:x/app.log", "/browse/web:/local:x", "/view/web:/local:x/app.log", "/api/read?path=web:/local:x/app.log", "/api/files?path=web:/local:x", "/api/read?path=local:/team-a/app.log"} {
		wantCode(t, u, do(u, "", ""), 200)
	}
}

func TestDownloadName(t *testing.T) {
	reset(t)
	for _, name := range []string{"app.log", `a"b; c.log`, "журнал.log"} {
		writeLog(t, name, "x\n")
		w := do((&url.URL{Path: "/download/" + name}).EscapedPath(), "", "")
		_, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if err != nil || params["filename"] != name {
			t.Errorf("%q became %q (%v)", name, params["filename"], err)
		}
	}
}

func TestOpenModeCreatesNoSession(t *testing.T) {
	reset(t)
	w := httptest.NewRecorder()
	loginPostHandler(w, httptest.NewRequest("POST", "/login", nil))
	if w.Code != 302 || len(w.Result().Cookies()) != 0 {
		t.Errorf("code %d, cookies %v", w.Code, w.Result().Cookies())
	}
}

func TestPageLinks(t *testing.T) {
	reset(t)
	writeLog(t, "team-a/big.log", strings.Repeat("0123456789\n", 600000)) // over 5 MB: shows the download link
	writeLog(t, "team-a/we#ird? 100%.log", "x\n")
	writeLog(t, "team-a/old.log.gz", "x\n")
	startAgent(t)
	delete(remoteSources, "bad")
	delete(remoteSources, "down")
	remoteSourceOrder = []string{"web"}
	if b := do("/browse/team-a", "", "").Body.String(); strings.Contains(b, "/view/team-a/old.log.gz") || !strings.Contains(b, "/download/team-a/old.log.gz") {
		t.Error(".gz files should offer only Download")
	}
	for page, atLeast := range map[string]int{"/browse/": 3, "/browse/team-a": 6, "/view/team-a/app.log": 1, "/view/team-a/big.log": 2, "/tail/team-a/app.log": 1, "/view/team-a/we%23ird%3F%20100%25.log": 1, "/browse/web:/nginx": 6, "/view/web:/nginx/app.log": 1} {
		if n := checkLinks(t, page); n < atLeast {
			t.Errorf("%s: only %d links found", page, n)
		}
	}
}
