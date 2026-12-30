package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ── Sources (local directory + remote LogVault agents) ───────────────────────

const localSource = "local"

var (
	errUnknownSource     = errors.New("unknown source")
	errRemoteUnavailable = errors.New("remote source unavailable")
	errRemoteTimeout     = errors.New("the remote server took too long; try a smaller folder or a shorter time range")
)

type remoteSourceConfig struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type remoteSource struct {
	id           string
	apiBase      string
	token        string
	client       *http.Client
	streamClient *http.Client
}

var (
	remoteSources     = map[string]*remoteSource{}
	remoteSourceOrder []string
)

func validSourceID(id string) bool {
	if id == "" || id == localSource {
		return false
	}
	for _, r := range id {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.' {
			return false
		}
	}
	return true
}

// loadSourcesConfig reads SOURCES_FILE: {"web-01":{"url":"http://web-01:9090","token":"..."}}
func loadSourcesConfig(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg map[string]remoteSourceConfig
	if err := dec.Decode(&cfg); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing data")
	}
	loaded := map[string]*remoteSource{}
	for id, c := range cfg {
		if !validSourceID(id) {
			return fmt.Errorf("invalid source id %q", id)
		}
		u, err := url.Parse(c.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("source %q: invalid url", id)
		}
		base := strings.TrimRight(u.String(), "/")
		if strings.TrimSpace(c.Token) == "" {
			return fmt.Errorf("source %q: token is required", id)
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = 20 * time.Second
		loaded[id] = &remoteSource{
			id:           id,
			apiBase:      base,
			token:        c.Token,
			client:       &http.Client{Timeout: 60 * time.Second},
			streamClient: &http.Client{Transport: tr},
		}
	}
	remoteSources = loaded
	remoteSourceOrder = make([]string, 0, len(loaded))
	for id := range loaded {
		remoteSourceOrder = append(remoteSourceOrder, id)
	}
	sort.Strings(remoteSourceOrder)
	return nil
}

// splitSourcePath resolves a user path ("web-01:/nginx/app.log", "local:/api"
// or an unqualified local path) into source id and path relative to that source.
func splitSourcePath(raw string) (source, rel string) {
	s := strings.TrimLeft(raw, "/")
	// Only "local:" and "local:/...": a folder can be called "local:x".
	if rest, ok := strings.CutPrefix(s, localSource+":"); ok && (rest == "" || rest[0] == '/') {
		return localSource, rest
	}
	for _, id := range remoteSourceOrder {
		if strings.HasPrefix(s, id+":") {
			return id, strings.TrimPrefix(s, id+":")
		}
	}
	return localSource, raw
}

func qualifyPath(source, rel string) string {
	if source == localSource {
		return rel
	}
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return source + ":/"
	}
	return source + ":/" + rel
}

func qualifyListResult(source string, res *ListResult) {
	res.Path = qualifyPath(source, res.Path)
	for i := range res.Entries {
		res.Entries[i].Path = qualifyPath(source, res.Entries[i].Path)
	}
}

func qualifyReadResult(source string, res *ReadResult) {
	res.Path = qualifyPath(source, res.Path)
}

func qualifySearchResult(source string, res *SearchResult) {
	res.Path = qualifyPath(source, res.Path)
	for i := range res.Matches {
		res.Matches[i].Path = qualifyPath(source, res.Matches[i].Path)
	}
}

// ── Dispatch ─────────────────────────────────────────────────────────────────

func listLogs(ctx context.Context, rawPath string, recursive, withTimes bool) (*ListResult, error) {
	source, rel := splitSourcePath(rawPath)
	return listSourceLogs(ctx, source, rel, recursive, withTimes)
}

func readLog(ctx context.Context, rawPath string, o ReadOptions) (*ReadResult, error) {
	source, rel := splitSourcePath(rawPath)
	return readSourceLog(ctx, source, rel, o)
}

func searchLogs(ctx context.Context, rawPath string, opt SearchOptions) (*SearchResult, error) {
	source, rel := splitSourcePath(rawPath)
	return searchSourceLogs(ctx, source, rel, opt)
}

func listSourceLogs(ctx context.Context, source, rel string, recursive, withTimes bool) (*ListResult, error) {
	access := accessFromContext(ctx)
	rel = strings.TrimLeft(rel, "/")
	if source == localSource {
		if clean, err := cleanRelPath(rel); err != nil || clean != "" || recursive {
			return listLocalLogs(ctx, rel, recursive, withTimes, access)
		}
		// The top level also shows the remote sources, so callers can find them.
		res := &ListResult{Entries: []APIEntry{}}
		if access.HasSource(localSource) {
			var err error
			if res, err = listLocalLogs(ctx, "", false, withTimes, access); err != nil {
				return nil, err
			}
		}
		for _, id := range remoteSourceOrder {
			if access.HasSource(id) {
				res.Entries = append(res.Entries, APIEntry{Path: qualifyPath(id, ""), Name: id + ":", Type: "dir"})
			}
		}
		return res, nil
	}
	if !access.HasSource(source) {
		return nil, errOutside
	}
	if scope, ok := access.ScopeFor(source, rel); ok {
		res, err := remoteList(ctx, source, rel, recursive, withTimes, scope)
		if err != nil {
			return nil, err
		}
		qualifyListResult(source, res)
		return res, nil
	}
	access, wild, err := expandWildcards(ctx, access, source, rel)
	if err != nil {
		return nil, err
	}
	prefixes := access.PrefixesUnder(source, rel)
	if len(prefixes) == 0 && !wild {
		return nil, errOutside
	}
	if recursive {
		merged := &ListResult{Path: rel, Entries: []APIEntry{}}
		for _, p := range prefixes {
			res, err := remoteList(ctx, source, p, true, withTimes, p)
			if unusableGrant(err) {
				continue
			}
			if err != nil {
				// A grant can also name a single file.
				st, serr := remoteStat(ctx, source, p, p)
				if serr != nil || st.IsDir {
					return nil, err
				}
				res = &ListResult{Entries: []APIEntry{{
					Path: p, Name: path.Base(p), Type: "file", Size: st.Size,
					Modified: st.Modified, Compressed: strings.HasSuffix(p, ".gz"),
				}}}
			}
			merged.Entries = append(merged.Entries, res.Entries...)
			merged.Note = cmp.Or(merged.Note, res.Note)
			if len(merged.Entries) >= maxListEntries {
				merged.Truncated = true
				merged.Entries = merged.Entries[:maxListEntries]
				break
			}
		}
		qualifyListResult(source, merged)
		return merged, nil
	}
	cleanRel, err := cleanRelPath(rel)
	if err != nil {
		return nil, errOutside
	}
	seen := map[string]bool{}
	var order []string
	exactGrant := map[string]string{}
	for _, p := range prefixes {
		if cleanRel != "" && !strings.HasPrefix(p, cleanRel+"/") {
			continue
		}
		rest := p
		if cleanRel != "" {
			rest = strings.TrimPrefix(p, cleanRel+"/")
		}
		if rest == "" {
			continue
		}
		child := strings.SplitN(rest, "/", 2)[0]
		if !seen[child] {
			seen[child] = true
			order = append(order, child)
		}
		childPath := child
		if cleanRel != "" {
			childPath = cleanRel + "/" + child
		}
		if p == childPath {
			exactGrant[childPath] = p
		}
	}
	res := &ListResult{Path: cleanRel, Entries: []APIEntry{}}
	for _, child := range order {
		childPath := child
		if cleanRel != "" {
			childPath = cleanRel + "/" + child
		}
		e := APIEntry{Path: childPath, Name: child, Type: "dir"}
		if scope, exact := exactGrant[childPath]; exact {
			st, err := remoteStat(ctx, source, childPath, scope)
			if errors.Is(err, errRemoteUnavailable) || errors.Is(err, errRemoteTimeout) {
				return nil, err
			}
			if err == nil {
				e.Modified = st.Modified
				if !st.IsDir {
					e.Type = "file"
					e.Size = st.Size
					e.Compressed = strings.HasSuffix(child, ".gz")
				}
			}
		}
		res.Entries = append(res.Entries, e)
	}
	qualifyListResult(source, res)
	return res, nil
}

// expandWildcards adds the remote folders that currently match the wildcard
// grants below rel to a copy of access. wild tells whether there are such
// grants: with no match right now, the folder is empty rather than forbidden.
func expandWildcards(ctx context.Context, access *Access, source, rel string) (_ *Access, wild bool, err error) {
	rel, err = cleanRelPath(rel)
	if err != nil {
		return nil, false, errOutside
	}
	found := slices.Clone(access.Prefixes[source])
	listed := map[string]*ListResult{}
	for _, w := range access.Wildcards[source] {
		if rel != "" && !strings.HasPrefix(w, rel+"/") {
			continue
		}
		wild = true
		parent := w[:max(strings.LastIndexByte(w, '/'), 0)]
		res, ok := listed[parent]
		if !ok {
			res, err = remoteList(ctx, source, parent, false, false, parent)
			if err != nil && !unusableGrant(err) {
				return nil, false, err
			}
			listed[parent] = res
		}
		if res == nil {
			continue
		}
		for _, e := range res.Entries {
			if root, ok := wildcardRoot(w, e.Path); ok && root == e.Path {
				found = append(found, root)
			}
		}
	}
	if !wild {
		return access, false, nil
	}
	return &Access{Prefixes: map[string][]string{source: found}}, true, nil
}

// unusableGrant reports a granted remote folder that is missing, unreadable or a symlink.
// It must not hide results from the user's other folders.
func unusableGrant(err error) bool {
	return errors.Is(err, errNotFound) || errors.Is(err, errOutside) || errors.Is(err, errNoPerm)
}

func remoteExactScope(ctx context.Context, source, rel string) (clean, scope string, err error) {
	clean, err = cleanRelPath(rel)
	if err != nil {
		return "", "", errOutside
	}
	scope, ok := accessFromContext(ctx).ScopeFor(source, clean)
	if !ok {
		return "", "", errOutside
	}
	return clean, scope, nil
}

func readSourceLog(ctx context.Context, source, rel string, o ReadOptions) (*ReadResult, error) {
	rel = strings.TrimLeft(rel, "/")
	if source == localSource {
		return readLocalLog(ctx, rel, o, accessFromContext(ctx))
	}
	clean, scope, err := remoteExactScope(ctx, source, rel)
	if err != nil {
		return nil, err
	}
	res, err := remoteRead(ctx, source, clean, o, scope)
	if err != nil {
		return nil, err
	}
	qualifyReadResult(source, res)
	return res, nil
}

func searchSourceLogs(ctx context.Context, source, rel string, opt SearchOptions) (*SearchResult, error) {
	access := accessFromContext(ctx)
	rel = strings.TrimLeft(rel, "/")
	if source == localSource {
		return searchLocalLogs(ctx, rel, opt, access)
	}
	if !access.HasSource(source) {
		return nil, errOutside
	}
	if scope, ok := access.ScopeFor(source, rel); ok {
		res, err := remoteSearch(ctx, source, rel, opt, scope)
		if err != nil {
			return nil, err
		}
		qualifySearchResult(source, res)
		return res, nil
	}
	cleanRel, err := cleanRelPath(rel)
	if err != nil {
		return nil, errOutside
	}
	access, wild, err := expandWildcards(ctx, access, source, cleanRel)
	if err != nil {
		return nil, err
	}
	prefixes := access.PrefixesUnder(source, cleanRel)
	if len(prefixes) == 0 && !wild {
		return nil, errOutside
	}
	desired := clampLimit(opt.Limit, defaultMatches, maxSearchMatches)
	merged := &SearchResult{Query: opt.Query, Path: cleanRel, Matches: []SearchMatch{}}
	var failed error
	searched, size := false, 0
	for _, p := range prefixes {
		remaining := desired - len(merged.Matches)
		if remaining <= 0 {
			merged.Truncated = true
			break
		}
		o := opt
		o.Limit = remaining
		res, err := remoteSearch(ctx, source, p, o, p)
		if unusableGrant(err) {
			if errors.Is(err, errNoPerm) {
				merged.FilesUnreadable++
			}
			continue
		}
		if errors.Is(err, errRemoteUnavailable) || errors.Is(err, errRemoteTimeout) {
			return nil, err
		}
		if err != nil {
			// For example a granted file without timestamps in a time search.
			// Only fail if no other folder could be searched either.
			failed = err
			merged.FilesSkipped++
			continue
		}
		searched = true
		merged.Note = cmp.Or(merged.Note, res.Note)
		merged.Range = cmp.Or(merged.Range, res.Range)
		merged.FilesScanned += res.FilesScanned
		merged.FilesSkipped += res.FilesSkipped
		merged.FilesUnreadable += res.FilesUnreadable
		merged.Truncated = merged.Truncated || res.Truncated
		for _, m := range res.Matches {
			if len(merged.Matches) >= desired || size >= maxResultBytes {
				merged.Truncated = true
				break
			}
			merged.Matches = append(merged.Matches, m)
			size += m.size()
		}
		if len(merged.Matches) >= desired || size >= maxResultBytes {
			merged.Truncated = true
			break
		}
	}
	if failed != nil && !searched {
		return nil, failed
	}
	qualifySearchResult(source, merged)
	return merged, nil
}

// ── Remote client ────────────────────────────────────────────────────────────

func remoteSourceOrErr(id string) (*remoteSource, error) {
	src := remoteSources[id]
	if src == nil {
		return nil, errUnknownSource
	}
	return src, nil
}

// remoteStatusError maps an agent error response to a local error.
func remoteStatusError(source string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := ""
	var jerr struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &jerr) == nil {
		msg = jerr.Error
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return errNotFound
	case http.StatusForbidden:
		if msg == errNoPerm.Error() {
			return errNoPerm
		}
		return errOutside
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s rejected the agent token", errRemoteUnavailable, source)
	default:
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode >= 500 {
			return fmt.Errorf("%w: %s: %s", errRemoteUnavailable, source, msg)
		}
		return fmt.Errorf("source %s: %s", source, msg)
	}
}

// tookTooLong reports a timeout after connecting: the server is there, but the
// work wasn't done in time.
func tookTooLong(err error) bool {
	var ne net.Error
	var op *net.OpError
	return errors.As(err, &ne) && ne.Timeout() && !(errors.As(err, &op) && op.Op == "dial")
}

func remoteJSON(ctx context.Context, source, endpoint string, q url.Values, out any) error {
	src, err := remoteSourceOrErr(source)
	if err != nil {
		return err
	}
	u := src.apiBase + endpoint
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return errRemoteUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+src.token)
	req.Header.Set(userKeyHeader, fmt.Sprintf("%x", sha256.Sum256([]byte(userKey(ctx)))))
	resp, err := src.client.Do(req)
	if err != nil {
		if tookTooLong(err) {
			return errRemoteTimeout
		}
		return fmt.Errorf("%w: %s", errRemoteUnavailable, source)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return remoteStatusError(source, resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		if tookTooLong(err) {
			return errRemoteTimeout
		}
		return fmt.Errorf("%w: %s returned an invalid response", errRemoteUnavailable, source)
	}
	return nil
}

func remoteList(ctx context.Context, source, rel string, recursive, withTimes bool, scope string) (*ListResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	q.Set("recursive", strconv.FormatBool(recursive))
	q.Set("time_range", strconv.FormatBool(withTimes))
	if scope != "" {
		q.Set("scope", scope)
	}
	var res ListResult
	if err := remoteJSON(ctx, source, "/v1/files", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func remoteRead(ctx context.Context, source, rel string, o ReadOptions, scope string) (*ReadResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	q.Set("offset", strconv.Itoa(o.Offset))
	q.Set("limit", strconv.Itoa(o.Limit))
	q.Set("tail", strconv.Itoa(o.Tail))
	q.Set("from", o.From)
	q.Set("to", o.To)
	q.Set("cursor", strconv.FormatInt(o.Cursor, 10))
	if scope != "" {
		q.Set("scope", scope)
	}
	var res ReadResult
	if err := remoteJSON(ctx, source, "/v1/read", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func remoteSearch(ctx context.Context, source, rel string, opt SearchOptions, scope string) (*SearchResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	q.Set("q", opt.Query)
	q.Set("regex", strconv.FormatBool(opt.Regex))
	q.Set("case_sensitive", strconv.FormatBool(opt.CaseSensitive))
	q.Set("context", strconv.Itoa(opt.Context))
	q.Set("limit", strconv.Itoa(opt.Limit))
	q.Set("glob", opt.FileGlob)
	q.Set("from", opt.From)
	q.Set("to", opt.To)
	if scope != "" {
		q.Set("scope", scope)
	}
	var res SearchResult
	if err := remoteJSON(ctx, source, "/v1/search", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

type remoteStatResult struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
	IsDir    bool   `json:"is_dir"`
}

func remoteStat(ctx context.Context, source, rel, scope string) (*remoteStatResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	if scope != "" {
		q.Set("scope", scope)
	}
	var res remoteStatResult
	if err := remoteJSON(ctx, source, "/v1/stat", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func remoteDownloadRequest(ctx context.Context, source, rel, rangeHeader, scope string) (*http.Response, error) {
	src, err := remoteSourceOrErr(source)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("path", rel)
	if scope != "" {
		q.Set("scope", scope)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.apiBase+"/v1/download?"+q.Encode(), nil)
	if err != nil {
		return nil, errRemoteUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+src.token)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := src.streamClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", errRemoteUnavailable, source)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		err := remoteStatusError(source, resp)
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

func remoteTailProxy(w http.ResponseWriter, r *http.Request, source, rel, scope string, allowed func() bool) {
	src, err := remoteSourceOrErr(source)
	if err != nil {
		httpLogError(w, r, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	q := url.Values{}
	q.Set("path", rel)
	if scope != "" {
		q.Set("scope", scope)
	}
	if v := r.URL.Query().Get("n"); v != "" {
		q.Set("n", v)
	}
	if v := r.URL.Query().Get("since"); v != "" {
		q.Set("since", v)
	}
	// The agent sends a heartbeat, so a long silence means it hangs. Give up then,
	// and the page reconnects.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	silence := time.AfterFunc(4*tailHeartbeat, cancel)
	defer silence.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.apiBase+"/v1/tail?"+q.Encode(), nil)
	if err != nil {
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	req.Header.Set("Authorization", "Bearer "+src.token)
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		req.Header.Set("Last-Event-ID", id)
	}
	resp, err := src.streamClient.Do(req)
	if err != nil {
		httpLogError(w, r, fmt.Errorf("%w: %s", errRemoteUnavailable, source))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		httpLogError(w, r, remoteStatusError(source, resp))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf) // the agent's heartbeat wakes idle streams
		silence.Reset(4 * tailHeartbeat)
		if !allowed() {
			io.WriteString(w, tailExpired)
			flusher.Flush()
			return
		}
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}
