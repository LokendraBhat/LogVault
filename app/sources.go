package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ── Sources (local directory + remote LogVault agents) ───────────────────────

const localSource = "local"

var (
	errUnknownSource      = errors.New("unknown source")
	errRemoteUnavailable  = errors.New("remote source unavailable")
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
	if strings.HasPrefix(s, localSource+":") {
		return localSource, strings.TrimPrefix(s, localSource+":")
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
	rel = strings.Trim(strings.TrimSpace(rel), "/")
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
	rel = strings.TrimLeft(rel, "/")
	if source == localSource {
		return listLocalLogs(rel, recursive, withTimes)
	}
	res, err := remoteList(ctx, source, rel, recursive, withTimes)
	if err != nil {
		return nil, err
	}
	qualifyListResult(source, res)
	return res, nil
}

func readSourceLog(ctx context.Context, source, rel string, o ReadOptions) (*ReadResult, error) {
	rel = strings.TrimLeft(rel, "/")
	if source == localSource {
		return readLocalLog(rel, o)
	}
	res, err := remoteRead(ctx, source, rel, o)
	if err != nil {
		return nil, err
	}
	qualifyReadResult(source, res)
	return res, nil
}

func searchSourceLogs(ctx context.Context, source, rel string, opt SearchOptions) (*SearchResult, error) {
	rel = strings.TrimLeft(rel, "/")
	if source == localSource {
		return searchLocalLogs(rel, opt)
	}
	res, err := remoteSearch(ctx, source, rel, opt)
	if err != nil {
		return nil, err
	}
	qualifySearchResult(source, res)
	return res, nil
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
		return errOutside
	case http.StatusUnauthorized:
		return fmt.Errorf("source %s rejected credentials", source)
	default:
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("source %s: %s", source, msg)
	}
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
	resp, err := src.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s", errRemoteUnavailable, source)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return remoteStatusError(source, resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return fmt.Errorf("source %s returned an invalid response", source)
	}
	return nil
}

func remoteList(ctx context.Context, source, rel string, recursive, withTimes bool) (*ListResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	q.Set("recursive", strconv.FormatBool(recursive))
	q.Set("time_range", strconv.FormatBool(withTimes))
	var res ListResult
	if err := remoteJSON(ctx, source, "/v1/files", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func remoteRead(ctx context.Context, source, rel string, o ReadOptions) (*ReadResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	q.Set("offset", strconv.Itoa(o.Offset))
	q.Set("limit", strconv.Itoa(o.Limit))
	q.Set("tail", strconv.Itoa(o.Tail))
	q.Set("from", o.From)
	q.Set("to", o.To)
	q.Set("cursor", strconv.FormatInt(o.Cursor, 10))
	var res ReadResult
	if err := remoteJSON(ctx, source, "/v1/read", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func remoteSearch(ctx context.Context, source, rel string, opt SearchOptions) (*SearchResult, error) {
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

func remoteStat(ctx context.Context, source, rel string) (*remoteStatResult, error) {
	q := url.Values{}
	q.Set("path", rel)
	var res remoteStatResult
	if err := remoteJSON(ctx, source, "/v1/stat", q, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func remoteDownloadRequest(ctx context.Context, source, rel, rangeHeader string) (*http.Response, error) {
	src, err := remoteSourceOrErr(source)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("path", rel)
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

func remoteTailProxy(w http.ResponseWriter, r *http.Request, source, rel string) {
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
	if v := r.URL.Query().Get("n"); v != "" {
		q.Set("n", v)
	}
	if v := r.URL.Query().Get("since"); v != "" {
		q.Set("since", v)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, src.apiBase+"/v1/tail?"+q.Encode(), nil)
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
		http.Error(w, "Remote source unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := remoteStatusError(source, resp)
		if errors.Is(e, errNotFound) {
			http.NotFound(w, r)
		} else if errors.Is(e, errOutside) {
			http.Error(w, "Access denied", http.StatusForbidden)
		} else {
			http.Error(w, "Remote source error", http.StatusBadGateway)
		}
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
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
