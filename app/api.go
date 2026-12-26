package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ── JSON API ──────────────────────────────────────────────────────────────────
//
// Read-only endpoints for scripts and AI agents:
//
//	GET /api/files?path=&recursive=&time_range=
//	GET /api/read?path=&offset=&limit=&tail=&from=&to=&cursor=
//	GET /api/search?path=&q=&regex=&case_sensitive=&context=&limit=&glob=&from=&to=
//
// Auth: when API_TOKEN is set, send "Authorization: Bearer <API_TOKEN>".
// A logged-in browser session cookie is accepted as well.

// apiToken, if set, is the bearer token accepted by /api/* and /mcp.
var apiToken string

// apiAuthorized returns the request principal if r may use the API / MCP endpoints.
func apiAuthorized(r *http.Request) (*principal, bool) {
	bearer := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		bearer = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	switch authModeCurrent {
	case authModeRBAC:
		if bearer != "" {
			if u := rbac.tokenUser(bearer); u != nil {
				return &principal{name: u.name, access: u.access}, true
			}
		}
		if s, ok := sessionForToken(sessionToken(r)); ok {
			if u := rbac.hasUser(s.username); u != nil {
				return &principal{name: u.name, access: u.access}, true
			}
		}
		return nil, false
	case authModeLegacy:
		if apiToken != "" && bearer != "" {
			if subtle.ConstantTimeCompare([]byte(bearer), []byte(apiToken)) == 1 {
				return &principal{name: "api", access: allowAllAccess}, true
			}
		}
		if auth.enabled {
			if validSession(sessionToken(r)) {
				return &principal{name: "admin", access: allowAllAccess}, true
			}
			return nil, false
		}
		if apiToken == "" {
			return &principal{name: "", access: allowAllAccess}, true
		}
		return nil, false
	default:
		return &principal{name: "", access: allowAllAccess}, true
	}
}

func requireAPIAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := apiAuthorized(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="logvault"`)
			writeJSONError(w, http.StatusUnauthorized, "unauthorized: send Authorization: Bearer <token>")
			return
		}
		r = r.WithContext(withPrincipal(r.Context(), p))
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// logErrStatus maps log-access errors to HTTP status codes.
func logErrStatus(err error) int {
	switch {
	case errors.Is(err, errOutside):
		return http.StatusForbidden
	case errors.Is(err, errNotFound):
		return http.StatusNotFound
	case errors.Is(err, errRemoteUnavailable):
		return http.StatusBadGateway
	default:
		return http.StatusBadRequest
	}
}

func qInt(q url.Values, key string) int {
	n, _ := strconv.Atoi(q.Get(key))
	return n
}

func qBool(q url.Values, key string) bool {
	b, _ := strconv.ParseBool(q.Get(key))
	return b
}

func apiMethodGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

func apiFilesHandler(w http.ResponseWriter, r *http.Request) {
	if !apiMethodGET(w, r) {
		return
	}
	q := r.URL.Query()
	res, err := listLogs(r.Context(), q.Get("path"), qBool(q, "recursive"), qBool(q, "time_range"))
	if err != nil {
		writeJSONError(w, logErrStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func apiReadHandler(w http.ResponseWriter, r *http.Request) {
	if !apiMethodGET(w, r) {
		return
	}
	q := r.URL.Query()
	if q.Get("path") == "" {
		writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	cursor, _ := strconv.ParseInt(q.Get("cursor"), 10, 64)
	res, err := readLog(r.Context(), q.Get("path"), ReadOptions{
		Offset: qInt(q, "offset"),
		Limit:  qInt(q, "limit"),
		Tail:   qInt(q, "tail"),
		From:   q.Get("from"),
		To:     q.Get("to"),
		Cursor: cursor,
	})
	if err != nil {
		writeJSONError(w, logErrStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func apiSearchHandler(w http.ResponseWriter, r *http.Request) {
	if !apiMethodGET(w, r) {
		return
	}
	q := r.URL.Query()
	res, err := searchLogs(r.Context(), q.Get("path"), SearchOptions{
		Query:         q.Get("q"),
		Regex:         qBool(q, "regex"),
		CaseSensitive: qBool(q, "case_sensitive"),
		Context:       qInt(q, "context"),
		Limit:         qInt(q, "limit"),
		FileGlob:      q.Get("glob"),
		From:          q.Get("from"),
		To:            q.Get("to"),
	})
	if err != nil {
		writeJSONError(w, logErrStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}
