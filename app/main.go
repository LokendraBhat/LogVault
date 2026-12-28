package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // lets TZ work in the scratch image (no /usr/share/zoneinfo)
)

// ── Constants & globals ───────────────────────────────────────────────────────

// logsDir is the root served by LogVault; LOGS_DIR overrides it (e.g. for local dev).
var logsDir = "/app/logs"

// basePath is the URL prefix (e.g. "/logvault"). Always no trailing slash.
var basePath string

// logoURL, if set, replaces the default logo icon everywhere it appears.
// It is either the LOGO_URL env var verbatim, or — when LOGO_PATH is set — the
// /logo route that serves that mounted file.
var logoURL string

// logoPath is the mounted logo file served at /logo, if LOGO_PATH is set and valid.
var logoPath string

// getEnv returns the environment variable value or fallback if unset/empty.
func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// pageURL returns the URL of an app page (such as "/view/") for a log path,
// escaping characters like # and ? in file names.
func pageURL(page, logPath string) string {
	return (&url.URL{Path: p(page + logPath)}).EscapedPath()
}

// envBool reads an on/off environment variable; unset means off.
func envBool(key string) bool {
	v := os.Getenv(key)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid %s %q: use true or false\n", key, v)
		os.Exit(1)
	}
	return b
}

// p returns an absolute URL path with the basePath prefix applied.
func p(path string) string {
	if basePath == "" {
		return path
	}
	return basePath + path
}

// listenAndServe runs the server with timeouts that drop stalled clients. There
// is no write timeout because live tails stay open.
func listenAndServe(addr string, h http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return srv.ListenAndServe()
}

// ── Entry point ───────────────────────────────────────────────────────────────

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "agent":
			runAgent()
			return
		case "hash-password":
			runHashPassword()
			return
		case "new-token":
			runNewToken()
			return
		}
	}

	port := getEnv("PORT", "8080")
	logsDir = getEnv("LOGS_DIR", logsDir)

	if sf := os.Getenv("SOURCES_FILE"); sf != "" {
		if err := loadSourcesConfig(sf); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid SOURCES_FILE: %v\n", err)
			os.Exit(1)
		}
		if len(remoteSourceOrder) > 0 {
			fmt.Printf("Remote sources: %s\n", strings.Join(remoteSourceOrder, ", "))
		}
	}

	// Normalise BASE_PATH: always no trailing slash, must start with / if set.
	bp := os.Getenv("BASE_PATH")
	bp = strings.TrimRight(bp, "/")
	if bp != "" && !strings.HasPrefix(bp, "/") {
		bp = "/" + bp
	}
	basePath = bp
	if basePath != "" {
		fmt.Printf("Base path: %s\n", basePath)
	}

	logoURL = os.Getenv("LOGO_URL")
	if lp := os.Getenv("LOGO_PATH"); lp != "" {
		if fi, err := os.Stat(lp); err != nil || fi.IsDir() {
			fmt.Printf("LOGO_PATH %q not found — ignoring\n", lp)
		} else {
			logoPath = lp
			logoURL = p("/logo")
		}
	}

	if ttlHours := os.Getenv("SESSION_TTL_HOURS"); ttlHours != "" {
		if h, err := strconv.Atoi(ttlHours); err == nil && h > 0 {
			sessionTTL = time.Duration(h) * time.Hour
		} else {
			fmt.Printf("Invalid SESSION_TTL_HOURS %q — using default (%s)\n", ttlHours, sessionTTL)
		}
	}

	if rbacFile := os.Getenv("RBAC_FILE"); rbacFile != "" {
		if err := loadRBAC(rbacFile); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid RBAC_FILE: %v\n", err)
			os.Exit(1)
		}
		authModeCurrent = authModeRBAC
		auth = authConfig{enabled: true}
		apiToken = ""
		if os.Getenv("AUTH_USER") != "" || os.Getenv("AUTH_PASSWORD") != "" || os.Getenv("API_TOKEN") != "" {
			fmt.Println("RBAC_FILE set — ignoring AUTH_USER, AUTH_PASSWORD, and API_TOKEN")
		}
		fmt.Printf("RBAC enabled — %d users loaded\n", len(rbac.users))
		for _, w := range localGrantWarnings() {
			fmt.Println("Warning: " + w)
		}
	} else {
		var err error
		if auth, err = legacyAuth(os.Getenv("AUTH_USER"), os.Getenv("AUTH_PASSWORD")); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid login settings: %v\n", err)
			os.Exit(1)
		}
		if auth.enabled {
			authModeCurrent = authModeLegacy
			fmt.Println("Auth enabled — login page active")
		} else {
			authModeCurrent = authModeOpen
			fmt.Println("Auth disabled — set AUTH_USER and AUTH_PASSWORD to enable")
		}

		apiToken = os.Getenv("API_TOKEN")
		switch {
		case apiToken != "":
			fmt.Println("API/MCP enabled — bearer token required (API_TOKEN)")
		case auth.enabled:
			fmt.Println("API/MCP enabled — browser session only; set API_TOKEN for AI/script access")
		default:
			fmt.Println("API/MCP enabled — no auth (set API_TOKEN to require a bearer token)")
		}
	}

	trustProxy = envBool("TRUST_PROXY")
	cookieSecure = envBool("COOKIE_SECURE")
	if v := os.Getenv("MAX_LOGIN_ATTEMPTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxLoginAttempts = n
		} else {
			fmt.Printf("Invalid MAX_LOGIN_ATTEMPTS %q — using default (%d)\n", v, maxLoginAttempts)
		}
	}
	if v := os.Getenv("LOGIN_LOCKOUT_HOURS"); v != "" {
		if h, err := strconv.Atoi(v); err == nil && h > 0 {
			loginLockout = time.Duration(h) * time.Hour
		} else {
			fmt.Printf("Invalid LOGIN_LOCKOUT_HOURS %q — using default (%s)\n", v, loginLockout)
		}
	}

	os.MkdirAll(logsDir, 0755)

	mux := http.NewServeMux()

	// Root redirect.
	rootPath := basePath + "/"
	if basePath == "" {
		rootPath = "/"
	}
	mux.HandleFunc(rootPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != rootPath {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, p("/browse/"), http.StatusFound)
	})

	mux.HandleFunc(p("/login"), func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			loginPostHandler(w, r)
		} else {
			loginPageHandler(w, r)
		}
	})
	mux.HandleFunc(p("/logout"), logoutHandler)
	mux.HandleFunc(p("/browse/"), requireAuth(browseHandler))
	mux.HandleFunc(p("/download/"), requireAuth(downloadHandler))
	mux.HandleFunc(p("/tail/"), requireAuth(tailPageHandler))
	mux.HandleFunc(p("/tail-stream/"), requireAuth(tailStreamHandler))
	mux.HandleFunc(p("/view/"), requireAuth(viewHandler))
	mux.HandleFunc(p("/api/files"), requireAPIAuth(apiFilesHandler))
	mux.HandleFunc(p("/api/read"), requireAPIAuth(apiReadHandler))
	mux.HandleFunc(p("/api/search"), requireAPIAuth(apiSearchHandler))
	mux.HandleFunc(p("/mcp"), requireAPIAuth(mcpHandler))
	mux.HandleFunc(p("/logo"), logoHandler)

	fmt.Printf("LogVault running on :%s — serving %s\n", port, logsDir)
	if err := listenAndServe(":"+port, mux); err != nil {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
		os.Exit(1)
	}
}
