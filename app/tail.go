package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ── Tail feature ──────────────────────────────────────────────────────────────

// tailPageHandler serves the tail UI page.
func tailPageHandler(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, p("/tail/"))
	if name == "" {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	fp := filepath.Clean(filepath.Join(logsDir, filepath.FromSlash(name)))
	base := filepath.Clean(logsDir) + string(os.PathSeparator)
	if !strings.HasPrefix(fp, base) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	fi, err := os.Stat(fp)
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	streamURL := p("/tail-stream/" + name)
	streamURLJSON, _ := json.Marshal(streamURL)

	data := TailPageData{
		FileName:     filepath.Base(name),
		FilePath:     logsDir + "/" + name,
		StreamURL:    template.JS(streamURLJSON),
		BrowseURL:    browseURLFromFilePath(name),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tailTmpl.Execute(w, data)
}

// ── Live tail stream ─────────────────────────────────────────────────────────

const (
	tailBacklogDefault   = 200       // lines replayed on a fresh connection (?n=)
	tailBacklogMax       = 2000      // cap for ?n=
	tailBacklogScanBytes = 4 << 20   // how far back to look for backlog lines
	tailMaxResumeGap     = 8 << 20   // larger gaps on resume fall back to backlog
	tailMaxLineBytes     = 1 << 20   // a run with no newline is emitted at this size
	tailFlushBytes       = 256 << 10 // flush an event early once this much is buffered
	tailPollInterval     = 300 * time.Millisecond
	tailHeartbeat        = 15 * time.Second // keeps proxies from closing idle streams
)

// backlogOffset returns the byte offset where the last n lines of f begin,
// looking back at most tailBacklogScanBytes. A trailing partial line counts as one.
func backlogOffset(f *os.File, size int64, n int) int64 {
	if n <= 0 || size == 0 {
		return size
	}
	limit := max(size-tailBacklogScanBytes, 0)
	buf := make([]byte, 64<<10)
	end := size
	found := 0
	earliest := int64(-1) // offset just after the earliest newline seen
	skipLast := true      // a newline as the file's final byte ends the last line
	for end > limit {
		start := max(end-int64(len(buf)), limit)
		chunk := buf[:end-start]
		if _, err := f.ReadAt(chunk, start); err != nil && err != io.EOF {
			break
		}
		for i := len(chunk) - 1; i >= 0; i-- {
			if chunk[i] != '\n' {
				continue
			}
			pos := start + int64(i)
			if skipLast && pos == size-1 {
				skipLast = false
				continue
			}
			found++
			earliest = pos + 1
			if found == n {
				return earliest
			}
		}
		skipLast = false
		end = start
	}
	if limit == 0 {
		return 0
	}
	if earliest >= 0 {
		return earliest // window exhausted: start at a line boundary inside it
	}
	return size
}

// tailStreamHandler streams log lines via Server-Sent Events.
//
//   - Fresh connection: replays the last ?n= lines (default 200), then follows.
//   - Resume: the Last-Event-ID header (sent automatically by EventSource on
//     reconnect) or ?since= carries the byte offset to continue from, so
//     nothing written during a disconnect is lost.
//   - Lines are only sent once complete (newline-terminated); partial writes wait.
//   - Truncation (copytruncate) and rotation (rename + new file) are detected:
//     the old file is drained, the new one followed, and a "rotated" event sent.
//   - Each poll sends all new lines as one event (one write + flush); idle
//     streams get a heartbeat comment so reverse proxies keep them open.
func tailStreamHandler(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, p("/tail-stream/"))
	if name == "" {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	fp := filepath.Clean(filepath.Join(logsDir, filepath.FromSlash(name)))
	base := filepath.Clean(logsDir) + string(os.PathSeparator)
	if !strings.HasPrefix(fp, base) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	f, err := os.Open(fp)
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		f.Close()
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	defer func() { f.Close() }() // f may be swapped on rotation

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	// ── Where to start ──
	q := r.URL.Query()
	backlog := tailBacklogDefault
	if v := q.Get("n"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			backlog = min(n, tailBacklogMax)
		}
	}
	sinceStr := r.Header.Get("Last-Event-ID")
	if sinceStr == "" {
		sinceStr = q.Get("since")
	}
	since, sinceErr := strconv.ParseInt(sinceStr, 10, 64)
	haveSince := sinceStr != "" && sinceErr == nil && since >= 0

	size := fi.Size()
	pos := backlogOffset(f, size, backlog)
	replaced := false
	if haveSince {
		switch {
		case since <= size && size-since <= tailMaxResumeGap:
			pos = since
		case since > size: // file shrank while we were away: truncated or rotated
			replaced = true
			if size <= tailMaxResumeGap {
				pos = 0
			}
		}
	}
	if _, err := f.Seek(pos, io.SeekStart); err != nil {
		http.Error(w, "Seek failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable nginx buffering

	// ── Event writer ──
	var out bytes.Buffer // "data:" lines of the event being built
	var pending []byte   // bytes after the last newline (incomplete line)
	lastWrite := time.Now()

	// lineEnd is the offset just past the last complete line sent: the resume point.
	lineEnd := func() int64 { return pos - int64(len(pending)) }

	flushEvent := func() {
		if out.Len() == 0 {
			return
		}
		fmt.Fprintf(w, "id: %d\n", lineEnd())
		w.Write(out.Bytes())
		io.WriteString(w, "\n")
		out.Reset()
		flusher.Flush()
		lastWrite = time.Now()
	}
	emitLine := func(line []byte) {
		line = bytes.TrimRight(line, "\r")
		out.WriteString("data: ")
		out.Write(line)
		out.WriteByte('\n')
		if out.Len() >= tailFlushBytes {
			flushEvent()
		}
	}

	buf := make([]byte, 64<<10)
	// drain reads everything currently available and emits complete lines.
	drain := func() {
		for {
			k, err := f.Read(buf)
			if k > 0 {
				pos += int64(k)
				pending = append(pending, buf[:k]...)
				for {
					idx := bytes.IndexByte(pending, '\n')
					if idx < 0 {
						break
					}
					emitLine(pending[:idx])
					pending = pending[idx+1:]
				}
				if len(pending) >= tailMaxLineBytes {
					emitLine(pending)
					pending = pending[:0]
				}
				pending = append([]byte(nil), pending...) // don't pin the old backing array
			}
			if err != nil || k == 0 {
				return
			}
		}
	}
	sendRotated := func(reason string) {
		flushEvent()
		fmt.Fprintf(w, "id: %d\nevent: rotated\ndata: %s\n\n", lineEnd(), reason)
		flusher.Flush()
		lastWrite = time.Now()
	}

	// Tell the client where it is, so "Clear" and reconnects can resume.
	io.WriteString(w, "retry: 2000\n")
	fmt.Fprintf(w, "id: %d\nevent: ready\ndata: %d\n\n", lineEnd(), lineEnd())
	flusher.Flush()
	if replaced {
		sendRotated("rotated")
	}

	ticker := time.NewTicker(tailPollInterval)
	defer ticker.Stop()
	ctx := r.Context()
	for {
		drain()

		// Detect rotation / truncation by looking at the path again.
		if cur, err := os.Stat(fp); err == nil {
			if !os.SameFile(fi, cur) {
				if nf, err := os.Open(fp); err == nil {
					drain() // last bytes written to the old file
					if len(pending) > 0 {
						emitLine(pending)
						pending = nil
					}
					flushEvent() // old file's lines carry the old file's offset
					f.Close()
					f, fi, pos, pending = nf, cur, 0, nil
					sendRotated("rotated")
					drain()
				}
			} else if cur.Size() < pos {
				f.Seek(0, io.SeekStart)
				pos, pending = 0, nil
				sendRotated("truncated")
				drain()
			}
		}

		flushEvent()
		if time.Since(lastWrite) >= tailHeartbeat {
			io.WriteString(w, ": ping\n\n")
			flusher.Flush()
			lastWrite = time.Now()
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
