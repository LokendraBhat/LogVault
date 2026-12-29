package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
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
	source, rel := splitSourcePath(name)
	rel = strings.TrimLeft(rel, "/")

	var fileName, filePath, qualified string
	if source == localSource {
		fp, ok := resolveUI(w, r, rel)
		if !ok {
			return
		}
		fi, err := statLogHandle(fp)
		if err != nil || fi.IsDir() {
			httpLogError(w, r, err)
			return
		}
		fileName = filepath.Base(rel)
		filePath = logsDir + "/" + rel
		qualified = rel
	} else {
		clean, scope, err := remoteExactScope(r.Context(), source, rel)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		rel = clean
		st, err := remoteStat(r.Context(), source, rel, scope)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		if st.IsDir {
			http.NotFound(w, r)
			return
		}
		fileName = filepath.Base(rel)
		filePath = qualifyPath(source, rel)
		qualified = filePath
	}

	streamURL := pageURL("/tail-stream/", qualified)
	streamURLJSON, _ := json.Marshal(streamURL)

	data := TailPageData{
		FileName:     fileName,
		FilePath:     filePath,
		StreamURL:    template.JS(streamURLJSON),
		BrowseURL:    browseURLFromFilePath(qualified),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tailTmpl.Execute(w, data)
}

// ── Live tail stream ─────────────────────────────────────────────────────────

// tailExpired tells the page to reload, which leads to the login page. The
// leading blank line ends an event that was cut off in the middle.
const tailExpired = "\n\nevent: expired\ndata: login\n\n"

// tailHeartbeat keeps proxies from closing idle streams. A variable for tests.
var tailHeartbeat = 15 * time.Second

const (
	tailBacklogDefault   = 200       // lines replayed on a fresh connection (?n=)
	tailBacklogMax       = 2000      // cap for ?n=
	tailBacklogScanBytes = 4 << 20   // how far back to look for backlog lines
	tailMaxResumeGap     = 8 << 20   // larger gaps on resume fall back to backlog
	tailHeadBytes        = 1 << 10   // start of the file that identifies it on resume
	tailMaxLineBytes     = 1 << 20   // a run with no newline is emitted at this size
	tailFlushBytes       = 256 << 10 // flush an event early once this much is buffered
	tailPollInterval     = 300 * time.Millisecond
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

// tailID is the resume point sent to clients: the offset, plus a hash of how the
// file begins up to there. After a rotation or truncation the hash differs, even
// if the new file is already longer than the offset.
func tailID(offset int64, head []byte) string {
	h := fnv.New64a()
	h.Write(head[:min(int64(len(head)), offset)])
	return fmt.Sprintf("%d-%x", offset, h.Sum64())
}

// tailStreamHandler streams log lines via Server-Sent Events.
//
//   - Fresh connection: replays the last ?n= lines (default 200), then follows.
//   - Resume: the Last-Event-ID header (sent automatically by EventSource on
//     reconnect) or ?since= carries the tailID to continue from. Lines that
//     can't be sent any more are announced with a "rotated" or "skipped" event.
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
	allowed := func() bool { return sessionPrincipal(r) != nil }
	source, rel := splitSourcePath(name)
	rel = strings.TrimLeft(rel, "/")
	if source != localSource {
		clean, scope, err := remoteExactScope(r.Context(), source, rel)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		remoteTailProxy(w, r, source, clean, scope, allowed)
		return
	}

	fp, ok := resolveUI(w, r, rel)
	if !ok {
		return
	}
	serveLocalTailStream(w, r, rel, fp, allowed)
}

// serveLocalTailStream streams the local log file fp, requested as name, via
// Server-Sent Events. Every heartbeat it ends the stream if allowed reports false
// (logout, expiry) or if name is a symlink that now leads to another file.
func serveLocalTailStream(w http.ResponseWriter, r *http.Request, name, fp string, allowed func() bool) {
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
	sinceOff, _, hasHash := strings.Cut(sinceStr, "-")
	since, sinceErr := strconv.ParseInt(sinceOff, 10, 64)
	haveSince := sinceStr != "" && sinceErr == nil && since >= 0

	var (
		log      *os.File
		end      int64 // the watcher sends what follows; before it, we read
		watch    *tailWatcher
		sub      *tailSub
		replaced bool
		head     []byte // first bytes of the file, up to tailHeadBytes
		pos      int64
	)
	rel := relLogPath(fp)
	if rel == "" {
		http.NotFound(w, r)
		return
	}
	for attempt := 0; ; attempt++ {
		f, fi, err := openLogHandle(fp)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		if fi.IsDir() {
			f.Close()
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}
		size := fi.Size()
		pos = backlogOffset(f, size, backlog)
		replaced = false
		head = make([]byte, tailHeadBytes)
		n, _ := f.ReadAt(head, 0)
		head = head[:n]
		if haveSince {
			replaced = since > size || hasHash && tailID(since, head) != sinceStr
			switch {
			case !replaced && size-since <= tailMaxResumeGap:
				pos = since
			case replaced: // truncated or rotated while we were away
				if size <= tailMaxResumeGap {
					pos = 0
				}
			}
		}
		var errSub error
		watch, sub, end, errSub = tailStreams.subscribe(rel, fi)
		if errSub == nil {
			if cur, err := f.Stat(); err == nil && cur.Size() >= pos || attempt >= 3 {
				log = f
				break
			}
			tailStreams.unsubscribe(watch, sub) // truncated since we chose pos
			errSub = errTailChanged
		}
		f.Close()
		if errSub == errTailChanged && attempt < 3 {
			continue
		}
		http.Error(w, "File changed, retry", http.StatusInternalServerError)
		return
	}
	defer tailStreams.unsubscribe(watch, sub)
	defer log.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable nginx buffering

	// ── Event writer ──
	var out bytes.Buffer // "data:" lines of the event being built
	var pending []byte   // bytes after the last newline (incomplete line)

	// lineEnd is the offset just past the last complete line sent: the resume point.
	lineEnd := func() int64 { return pos - int64(len(pending)) }

	flushEvent := func() {
		if out.Len() == 0 {
			return
		}
		fmt.Fprintf(w, "id: %s\n", tailID(lineEnd(), head))
		w.Write(out.Bytes())
		io.WriteString(w, "\n")
		out.Reset()
		flusher.Flush()
	}
	emitLine := func(line []byte) {
		line = bytes.TrimRight(line, "\r")
		// A bare CR inside a line would end the SSE data field and let log
		// contents inject events; replace it with a space.
		if bytes.IndexByte(line, '\r') >= 0 {
			line = bytes.ReplaceAll(line, []byte{'\r'}, []byte{' '})
		}
		out.WriteString("data: ")
		out.Write(line)
		out.WriteByte('\n')
		if out.Len() >= tailFlushBytes {
			flushEvent()
		}
	}
	sendRotated := func(reason string) {
		flushEvent()
		fmt.Fprintf(w, "id: %s\nevent: rotated\ndata: %s\n\n", tailID(lineEnd(), head), reason)
		flusher.Flush()
	}
	applyData := func(off int64, data []byte) bool {
		if off+int64(len(data)) <= pos {
			return true
		}
		if off < pos {
			data = data[pos-off:]
		} else if off > pos {
			return false
		}
		if h := int64(len(head)); h < tailHeadBytes && pos <= h && h < pos+int64(len(data)) {
			head = append(head, data[h-pos:min(int64(len(data)), tailHeadBytes-pos)]...)
		}
		pos += int64(len(data))
		pending = append(pending, data...)
		for {
			idx := bytes.IndexByte(pending, '\n')
			if idx < 0 {
				break
			}
			// Remove the line first: emitLine may flush, and the event's id must
			// point past this line or it is sent again after a reconnect.
			line := pending[:idx]
			pending = pending[idx+1:]
			emitLine(line)
		}
		if len(pending) >= tailMaxLineBytes {
			line := pending
			pending = nil
			emitLine(line)
		}
		pending = append([]byte(nil), pending...) // don't pin the old backing array
		return true
	}
	processEvent := func(ev tailEvent) bool {
		if !ev.rotated {
			return applyData(ev.off, ev.data)
		}
		if ev.reason == "truncated" {
			if pos <= ev.size {
				return true // our position is still valid in the new file
			}
			pos, pending, head = 0, nil, nil
			sendRotated("truncated")
			return true
		}
		if len(pending) > 0 {
			line := pending
			pending = nil
			emitLine(line)
		}
		flushEvent() // old file's lines carry the old file's offset
		pos, head = 0, nil
		sendRotated("rotated")
		return true
	}

	// Tell the client where it is, so "Clear" and reconnects can resume.
	io.WriteString(w, "retry: 2000\n")
	fmt.Fprintf(w, "id: %s\nevent: ready\ndata: %d\n\n", tailID(lineEnd(), head), lineEnd())
	flusher.Flush()
	if replaced {
		sendRotated("rotated")
	}
	if haveSince && pos > 0 && (replaced || pos != since) {
		io.WriteString(w, "event: skipped\ndata: too much was written while disconnected\n\n")
		flusher.Flush()
	}
	for buf := make([]byte, 64<<10); pos < end; {
		n, _ := log.ReadAt(buf[:min(int64(len(buf)), end-pos)], pos)
		if n == 0 {
			return // truncated meanwhile; the client reconnects
		}
		applyData(pos, buf[:n])
		flushEvent()
	}
	log.Close()

	heartbeat := time.NewTicker(tailHeartbeat)
	defer heartbeat.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.ch:
			if !ok {
				return
			}
			if !processEvent(ev) {
				return
			}
			for draining := true; draining; {
				select {
				case ev2, ok2 := <-sub.ch:
					if !ok2 {
						flushEvent()
						return
					}
					if !processEvent(ev2) {
						return
					}
				default:
					draining = false
				}
			}
			flushEvent()
		case <-heartbeat.C:
			if !allowed() {
				io.WriteString(w, tailExpired)
				flusher.Flush()
				return
			}
			flushEvent()
			_, cur, err := resolveLocalAuthorized(name, accessFromRequest(r), false)
			if errors.Is(err, errOutside) || err == nil && cur != fp {
				// The client reconnects at the start of the new file, with a new check.
				fmt.Fprintf(w, "id: %s\nevent: rotated\ndata: rotated\n\n", tailID(0, nil))
				flusher.Flush()
				return
			}
			io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
