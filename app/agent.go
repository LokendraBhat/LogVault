package main

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ── Agent (read-only remote log source for a worker) ─────────────────────────
//
// Run with: logvault agent
// Env: LOGS_DIR, AGENT_LISTEN (default :9090), AGENT_TOKEN (required)

// userKeyHeader carries a hash of the central server's userKey to the agent.
const userKeyHeader = "X-LogVault-User"

func agentRequestAccess(r *http.Request) (*Access, error) {
	s := r.URL.Query().Get("scope")
	if s == "" {
		return allowAllAccess, nil
	}
	clean, err := cleanRelPath(s)
	if err != nil || clean == "" {
		return nil, errOutside
	}
	return newScopeAccess(localSource, clean), nil
}

// agentWithAuth checks the bearer token and limits the request to its scope.
func agentWithAuth(token string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok := false
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			got := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
			ok = subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
		}
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="logvault-agent"`)
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), &principal{name: "agent", client: r.Header.Get(userKeyHeader), access: acc})))
	}
}

func runAgent() {
	token := os.Getenv("AGENT_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "AGENT_TOKEN is required")
		os.Exit(1)
	}
	logsDir = getEnv("LOGS_DIR", logsDir)
	listen := getEnv("AGENT_LISTEN", ":9090")
	if err := os.MkdirAll(logsDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Cannot create %s: %v\n", logsDir, err)
		os.Exit(1)
	}
	fmt.Printf("LogVault agent listening on %s — serving %s\n", listen, logsDir)
	if err := listenAndServe(listen, agentMux(token)); err != nil {
		fmt.Fprintf(os.Stderr, "Agent error: %v\n", err)
		os.Exit(1)
	}
}

func agentMux(token string) http.Handler {
	mux := http.NewServeMux()
	add := func(path string, h http.HandlerFunc) {
		mux.HandleFunc(path, agentWithAuth(token, h))
	}

	// An agent has no remote sources of its own, so these serve its local logs.
	add("/v1/files", apiFilesHandler)
	add("/v1/read", apiReadHandler)
	add("/v1/search", apiSearchHandler)

	add("/v1/stat", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		q := r.URL.Query()
		p := q.Get("path")
		canon, fp, err := resolveLocalAuthorized(p, accessFromRequest(r), false)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		fi, err := statLogHandle(fp)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, remoteStatResult{
			Path:     canon,
			Size:     fi.Size(),
			Modified: fi.ModTime().Format(tsLayout),
			IsDir:    fi.IsDir(),
		})
	})

	add("/v1/download", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		q := r.URL.Query()
		rel := q.Get("path")
		if rel == "" {
			writeJSONError(w, http.StatusBadRequest, "path is required")
			return
		}
		_, fp, err := resolveLocalAuthorized(rel, accessFromRequest(r), false)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		f, fi, err := openLogHandle(fp)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		defer f.Close()
		if fi.IsDir() {
			writeJSONError(w, http.StatusBadRequest, "cannot download a directory")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, filepath.Base(rel), fi.ModTime(), f)
	})

	add("/v1/tail", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		rel := r.URL.Query().Get("path")
		if rel == "" {
			writeJSONError(w, http.StatusBadRequest, "path is required")
			return
		}
		_, fp, err := resolveLocalAuthorized(rel, accessFromRequest(r), false)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		fi, err := statLogHandle(fp)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		if fi.IsDir() {
			writeJSONError(w, http.StatusBadRequest, "cannot tail a directory")
			return
		}
		serveLocalTailStream(w, r, rel, fp, func() bool { return true })
	})

	return mux
}
