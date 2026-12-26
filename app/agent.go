package main

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ── Agent (read-only remote log source for a worker) ─────────────────────────
//
// Run with: logvault agent
// Env: LOGS_DIR, AGENT_LISTEN (default :9090), AGENT_TOKEN (required)

func agentRequestAccess(r *http.Request) (*Access, error) {
	s := strings.TrimSpace(r.URL.Query().Get("scope"))
	if s == "" {
		return allowAllAccess, nil
	}
	clean, err := cleanRelPath(s)
	if err != nil || clean == "" {
		return nil, errOutside
	}
	return newScopeAccess(localSource, clean), nil
}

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
		next(w, r)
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

	mux := http.NewServeMux()
	add := func(path string, h http.HandlerFunc) {
		mux.HandleFunc(path, agentWithAuth(token, h))
	}

	add("/v1/files", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		q := r.URL.Query()
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		res, err := listLocalLogs(q.Get("path"), qBool(q, "recursive"), qBool(q, "time_range"), acc)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	add("/v1/read", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		q := r.URL.Query()
		if q.Get("path") == "" {
			writeJSONError(w, http.StatusBadRequest, "path is required")
			return
		}
		cursor, _ := strconv.ParseInt(q.Get("cursor"), 10, 64)
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		res, err := readLocalLog(q.Get("path"), ReadOptions{
			Offset: qInt(q, "offset"),
			Limit:  qInt(q, "limit"),
			Tail:   qInt(q, "tail"),
			From:   q.Get("from"),
			To:     q.Get("to"),
			Cursor: cursor,
		}, acc)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	add("/v1/search", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		q := r.URL.Query()
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		res, err := searchLocalLogs(q.Get("path"), SearchOptions{
			Query:         q.Get("q"),
			Regex:         qBool(q, "regex"),
			CaseSensitive: qBool(q, "case_sensitive"),
			Context:       qInt(q, "context"),
			Limit:         qInt(q, "limit"),
			FileGlob:      q.Get("glob"),
			From:          q.Get("from"),
			To:            q.Get("to"),
		}, acc)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	add("/v1/stat", func(w http.ResponseWriter, r *http.Request) {
		if !apiMethodGET(w, r) {
			return
		}
		q := r.URL.Query()
		p := q.Get("path")
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		canon, fp, err := resolveLocalAuthorized(p, acc, false)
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
			Modified: fi.ModTime().Format("2006-01-02 15:04"),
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
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		_, fp, err := resolveLocalAuthorized(rel, acc, false)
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
		acc, err := agentRequestAccess(r)
		if err != nil {
			writeJSONError(w, logErrStatus(err), err.Error())
			return
		}
		_, fp, err := resolveLocalAuthorized(rel, acc, false)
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
		serveLocalTailStream(w, r, fp)
	})

	fmt.Printf("LogVault agent listening on %s — serving %s\n", listen, logsDir)
	if err := http.ListenAndServe(listen, mux); err != nil {
		fmt.Fprintf(os.Stderr, "Agent error: %v\n", err)
		os.Exit(1)
	}
}
