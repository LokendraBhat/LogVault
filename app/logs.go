package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ── Shared log access (used by the JSON API and the MCP server) ──────────────
//
// Everything here is read-only and confined to logsDir. Results are bounded so
// a single call can't stream gigabytes back to a client (or an AI's context).
// Gzipped files (rotated logs like app.log.1.gz) are decompressed transparently.

const (
	maxReadLines      = 2000      // hard cap on lines per read call
	defaultReadLines  = 200       // lines returned when no limit is given
	maxLineBytes      = 4096      // longer lines are truncated in results
	maxScanLineBytes  = 1 << 20   // longer lines are cut while scanning
	tailWindowBytes   = 16 << 20  // tail reads at most the last 16 MB
	maxSearchMatches  = 500       // hard cap on matches per search
	defaultMatches    = 100       // matches returned when no limit is given
	maxSearchFiles    = 2000      // files visited per directory search
	maxContextLines   = 10        // context lines around each match
	maxListEntries    = 5000      // entries returned by a recursive list
	maxTimeSpanFiles  = 500       // files given first/last times in a listing
	lineCountLimit    = 256 << 20 // after a seek, line numbers are counted up to here
	maxQueryBytes     = 1000
	maxRegexSize      = 5000      // steps of a compiled regex; normal ones have under 200
	maxMatchSteps     = 100 << 20 // regex size times line length, under a second
	maxLateLines      = 1000      // entries after the time range in a row that end a scan
	maxProbeTimes     = 1000      // timestamps compared per binary-search probe
	maxResultBytes    = 512 << 10 // log text returned per read or search
	timeDetectBytes   = 64 << 10  // sample used to detect a file's timestamp format
	timeProbeBytes    = 256 << 10 // window read per binary-search probe
	errPathOutsideMsg = "path is outside the logs directory"
)

var (
	errOutside  = errors.New(errPathOutsideMsg)
	errNotFound = errors.New("path not found")
	errNoPerm   = errors.New("the server has no file permission to read this path")
	errIsDir    = errors.New("path is a directory, not a file")
	errNotFile  = errors.New("path is not a regular file")
)

const tsLayout = "2006-01-02T15:04:05Z07:00"

func mapRootErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return errNotFound
	}
	if errors.Is(err, fs.ErrPermission) {
		return errNoPerm
	}
	return errOutside
}

// openLogsRoot opens logsDir as an os.Root, which enforces confinement at the
// filesystem level (including junctions/reparse points on Windows).
func openLogsRoot() (*os.Root, error) {
	r, err := os.OpenRoot(logsDir)
	if err != nil {
		return nil, mapRootErr(err)
	}
	return r, nil
}

// relFromAbs maps an absolute (lexical) path under logsDir to an os.Root path.
func relFromAbs(abs string) (string, error) {
	clean := filepath.Clean(abs)
	base := filepath.Clean(logsDir)
	if clean == base {
		return ".", nil
	}
	if !strings.HasPrefix(clean, base+string(os.PathSeparator)) {
		return "", errOutside
	}
	rel, err := filepath.Rel(base, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", errOutside
	}
	return filepath.ToSlash(rel), nil
}

// relLogPath maps an absolute path under logsDir to one relative to it.
func relLogPath(abs string) string {
	rel, err := relFromAbs(abs)
	if err != nil || rel == "." {
		return ""
	}
	return rel
}

// openChecked opens rel, a path that access was already checked for. It refuses
// if a symlink was swapped in since then, which could lead to another folder.
func openChecked(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	// Opening a named pipe would wait until something writes to it.
	if st, err := root.Stat(rel); err != nil {
		return nil, nil, mapRootErr(err)
	} else if !st.Mode().IsRegular() && !st.IsDir() {
		return nil, nil, errNotFile
	}
	// O_NONBLOCK: a pipe may have been swapped in since the check above.
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, mapRootErr(err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, mapRootErr(err)
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		f.Close()
		return nil, nil, errNotFile
	}
	canon, err := canonicalLocalRel(root, rel)
	if err == nil && relRoot(canon) != rel {
		err = errOutside
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if cur, err := root.Lstat(rel); err != nil || !os.SameFile(fi, cur) {
		f.Close()
		return nil, nil, errNotFound // replaced while opening
	}
	return f, fi, nil
}

// openLogHandle opens a file inside logsDir through os.Root.
func openLogHandle(fp string) (*os.File, fs.FileInfo, error) {
	rel, err := relFromAbs(fp)
	if err != nil {
		return nil, nil, err
	}
	root, err := openLogsRoot()
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	return openChecked(root, rel)
}

// statLogHandle stats a path inside logsDir through os.Root.
func statLogHandle(fp string) (fs.FileInfo, error) {
	rel, err := relFromAbs(fp)
	if err != nil {
		return nil, err
	}
	root, err := openLogsRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fi, err := root.Stat(rel)
	if err != nil {
		return nil, mapRootErr(err)
	}
	return fi, nil
}

func relRoot(fsRel string) string {
	if fsRel == "" {
		return "."
	}
	return fsRel
}

// canonicalLocalRel resolves every path component and symlink inside root,
// returning a clean path relative to the log root. Absolute symlinks, escapes,
// and symlink loops are rejected. If a component is missing, the path up to it
// is returned with the error.
func canonicalLocalRel(root *os.Root, rel string) (string, error) {
	rel = strings.TrimLeft(strings.ReplaceAll(rel, "\\", "/"), "/")
	pending := strings.Split(rel, "/")
	resolved := []string{}
	hops := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) == 0 {
				return "", errOutside
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		cur := strings.Join(append(append([]string{}, resolved...), comp), "/")
		fi, err := root.Lstat(cur)
		if err != nil {
			return cur, mapRootErr(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > 40 {
				return "", errOutside
			}
			target, err := root.Readlink(cur)
			if err != nil {
				return "", mapRootErr(err)
			}
			target = strings.ReplaceAll(target, "\\", "/")
			if strings.HasPrefix(target, "/") || (len(target) >= 2 && target[1] == ':') {
				return "", errOutside
			}
			pending = append(strings.Split(target, "/"), pending...)
			continue
		}
		resolved = append(resolved, comp)
	}
	return strings.Join(resolved, "/"), nil
}

// resolveLocalAuthorized canonicalizes rel and checks the RBAC access against
// the resolved target. When allowAncestor is true, a directory that is an
// ancestor of a granted prefix is also allowed (its listing is filtered).
func resolveLocalAuthorized(rel string, access *Access, allowAncestor bool) (canonRel, abs string, err error) {
	clean, err := cleanRelPath(rel)
	if err != nil {
		return "", "", err
	}
	root, err := openLogsRoot()
	if err != nil {
		return "", "", err
	}
	defer root.Close()
	canon, err := canonicalLocalRel(root, clean)
	if err != nil {
		if !access.AllowsOrAncestor(localSource, canon) {
			err = errOutside // don't reveal which files exist elsewhere
		}
		return "", "", err
	}
	ok := access.Allows(localSource, canon)
	if !ok && allowAncestor {
		ok = access.AllowsOrAncestor(localSource, canon)
	}
	if !ok {
		return "", "", errOutside
	}
	return canon, filepath.Join(logsDir, filepath.FromSlash(canon)), nil
}

// ── Log file handle ──────────────────────────────────────────────────────────

type logFile struct {
	ctx  context.Context // reading stops when it is cancelled
	slot *searchSlot     // set while searching: long scans take turns
	path string
	info fs.FileInfo
	f    *os.File
	gz   bool
	zr   *gzip.Reader
}

func openLog(ctx context.Context, fp string) (*logFile, error) {
	f, fi, err := openLogHandle(fp)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		f.Close()
		return nil, errIsDir
	}
	fp = filepath.Clean(fp)
	var magic [2]byte
	n, _ := f.ReadAt(magic[:], 0)
	return &logFile{ctx: ctx, path: fp, info: fi, f: f, gz: n == 2 && magic[0] == 0x1f && magic[1] == 0x8b}, nil
}

func (lf *logFile) Close() {
	if lf.zr != nil {
		lf.zr.Close()
	}
	lf.f.Close()
}

// ctxReader fails once ctx is cancelled, so scans stop when the client leaves.
type ctxReader struct {
	ctx  context.Context
	slot *searchSlot
	r    io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.slot != nil {
		if err := c.slot.yield(c.ctx); err != nil {
			return 0, err
		}
	}
	return c.r.Read(b)
}

// reader returns a reader over the (uncompressed) content from byte `start`.
// Gzip streams can't seek, so for them start must be 0.
func (lf *logFile) reader(start int64) (*bufio.Reader, error) {
	size := lf.info.Size()
	if !lf.gz {
		return bufio.NewReaderSize(ctxReader{lf.ctx, lf.slot, io.NewSectionReader(lf.f, start, size-start)}, 64<<10), nil
	}
	zr, err := gzip.NewReader(ctxReader{lf.ctx, lf.slot, io.NewSectionReader(lf.f, 0, size)})
	if err != nil {
		return nil, errors.New("cannot read gzip file: " + err.Error())
	}
	lf.zr = zr
	return bufio.NewReaderSize(zr, 64<<10), nil
}

// sample returns up to n bytes from the start of the (uncompressed) content.
func (lf *logFile) sample(n int) []byte {
	var r io.Reader = io.NewSectionReader(lf.f, 0, lf.info.Size())
	if lf.gz {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil
		}
		defer zr.Close()
		r = zr
	}
	buf := make([]byte, n)
	k, _ := io.ReadFull(r, buf)
	return buf[:k]
}

func (lf *logFile) detectFormat() (tsParser, error) {
	return detectFormat(lf.sample(timeDetectBytes))
}

// countLines counts newlines in the first `upto` bytes (plain files only).
func (lf *logFile) countLines(upto int64) int {
	buf := make([]byte, 1<<20)
	n := 0
	for off := int64(0); off < upto; {
		chunk := buf[:min(int64(len(buf)), upto-off)]
		k, err := lf.f.ReadAt(chunk, off)
		n += bytes.Count(chunk[:k], []byte{'\n'})
		off += int64(k)
		if err != nil {
			break
		}
	}
	return n
}

// firstTimeAfter finds the first timestamped line starting after byte pos
// (or at 0) within one probe window. Returns its offset and the latest of the
// next timestamps, so a table with old dates in a message can't mislead the search.
func (lf *logFile) firstTimeAfter(buf []byte, pos int64, parse tsParser) (time.Time, int64, bool) {
	k, _ := lf.f.ReadAt(buf, pos)
	data := buf[:k]
	var latest time.Time
	first, found := int64(0), 0
	i := 0
	if pos > 0 {
		j := bytes.IndexByte(data, '\n')
		if j < 0 {
			return time.Time{}, 0, false
		}
		i = j + 1
	}
	for i < len(data) && found < maxProbeTimes {
		end := bytes.IndexByte(data[i:], '\n')
		if end < 0 {
			break
		}
		if ts, ok := parse(data[i : i+end]); ok {
			if found == 0 {
				first = pos + int64(i)
			}
			found++
			if ts.After(latest) {
				latest = ts
			}
		}
		i += end + 1
	}
	return latest, first, found > 0
}

// seekTime binary-searches a plain (time-ordered) file for a line start at or
// shortly before the first entry at/after `from`. Scanning from the returned
// offset with a time filter yields the exact range.
func (lf *logFile) seekTime(parse tsParser, from time.Time) int64 {
	lo, hi := int64(0), lf.info.Size()
	buf := make([]byte, timeProbeBytes)
	for hi-lo > 64<<10 {
		mid := lo + (hi-lo)/2
		ts, at, ok := lf.firstTimeAfter(buf, mid, parse)
		if ok && ts.Before(from) && at > lo {
			lo = at // everything before this line is earlier than from
		} else {
			hi = mid
		}
	}
	return lo
}

// timeSpan returns the first and (for plain files) last timestamp in the file.
func (lf *logFile) timeSpan(parse tsParser) (first, last time.Time) {
	for _, l := range bytes.Split(lf.sample(timeDetectBytes), []byte{'\n'}) {
		if ts, ok := parse(l); ok {
			first = ts
			break
		}
	}
	if lf.gz {
		return first, time.Time{}
	}
	size := lf.info.Size()
	start := max(size-timeDetectBytes, 0)
	buf := make([]byte, size-start)
	k, _ := lf.f.ReadAt(buf, start)
	lines := bytes.Split(buf[:k], []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		if ts, ok := parse(lines[i]); ok {
			return first, ts
		}
	}
	return first, time.Time{}
}

// ── Line scanner ─────────────────────────────────────────────────────────────

// lineScanner yields lines with their byte offset and line number, optionally
// restricted to a time range. Lines without a timestamp (stack traces,
// continuation lines) belong to the timestamped entry above them.
type lineScanner struct {
	r       *bufio.Reader
	buf     []byte
	off     int64 // uncompressed offset of the next line
	n       int   // number of the next line; 0 = unknown
	parse   tsParser
	tr      timeRange
	inRange bool
	late    int  // entries at/after tr.to in a row
	pastTo  bool // stopped because maxLateLines was reached
	err     error

	text    []byte // current line; valid until the next call
	lineOff int64
	lineN   int
}

func newLineScanner(r *bufio.Reader, start int64, startLine int, parse tsParser, tr timeRange, resumed bool) *lineScanner {
	return &lineScanner{
		r: r, off: start, n: startLine, parse: parse, tr: tr,
		inRange: parse == nil || tr.from.IsZero() || resumed,
	}
}

// readLine reads one line (without its newline) into s.buf, cutting it at
// maxScanLineBytes. Returns the bytes consumed; 0 means end of input.
func (s *lineScanner) readLine() int64 {
	s.buf = s.buf[:0]
	var consumed int64
	for {
		chunk, err := s.r.ReadSlice('\n')
		consumed += int64(len(chunk))
		if room := maxScanLineBytes - len(s.buf); room > 0 {
			s.buf = append(s.buf, chunk[:min(len(chunk), room)]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			s.err = err
		}
		s.buf = bytes.TrimRight(s.buf, "\r\n")
		return consumed
	}
}

func (s *lineScanner) next() bool {
	for {
		k := s.readLine()
		if k == 0 {
			return false
		}
		s.text, s.lineOff, s.lineN = s.buf, s.off, s.n
		s.off += k
		if s.n > 0 {
			s.n++
		}
		if s.parse != nil {
			if ts, ok := s.parse(s.text); ok {
				if !s.tr.to.IsZero() && !ts.Before(s.tr.to) {
					// One late date can also be part of a message, or two threads
					// logging out of order. Only a long run of them is the end.
					s.inRange = false
					if s.late++; s.late >= maxLateLines {
						s.pastTo = true
						return false
					}
					continue
				}
				s.late = 0
				s.inRange = s.tr.from.IsZero() || !ts.Before(s.tr.from)
			}
		}
		if s.inRange {
			return true
		}
	}
}

// openScanner opens a file positioned for reading, using a binary search to
// jump to tr.from on plain files. cursor > 0 resumes at that byte offset.
func openScanner(lf *logFile, parse tsParser, tr timeRange, cursor int64) (*lineScanner, error) {
	start := int64(0)
	if !lf.gz {
		switch {
		case cursor > 0:
			if cursor > lf.info.Size() {
				return nil, errors.New("cursor is past the end of the file (was it rotated or truncated?)")
			}
			start = cursor
		case parse != nil && !tr.from.IsZero():
			start = lf.seekTime(parse, tr.from)
		}
	}
	r, err := lf.reader(start)
	if err != nil {
		return nil, err
	}
	startLine := 1
	if start > 0 {
		startLine = 0 // unknown unless cheap to count
		if start <= lineCountLimit {
			startLine = lf.countLines(start) + 1
		}
	}
	// gzip can't seek: callers skip lines before cursor themselves (lineOff < cursor).
	return newLineScanner(r, start, startLine, parse, tr, cursor > 0), nil
}

// ── Listing ──────────────────────────────────────────────────────────────────

type APIEntry struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Type       string `json:"type"` // "file" or "dir"
	Size       int64  `json:"size,omitempty"`
	Modified   string `json:"modified"`
	Compressed bool   `json:"compressed,omitempty"`
	FirstTime  string `json:"first_time,omitempty"` // first log timestamp (time_range=true)
	LastTime   string `json:"last_time,omitempty"`  // last log timestamp (plain files only)
}

type ListResult struct {
	Path      string     `json:"path"`
	Entries   []APIEntry `json:"entries"`
	Truncated bool       `json:"truncated,omitempty"`
	Note      string     `json:"note,omitempty"`
}

// listLocalLogs lists a directory. With recursive=true it walks the whole subtree
// and returns files only. With withTimes=true each file gets the timestamps of
// its first and last log line, to find which (rotated) file covers a period.
func listLocalLogs(ctx context.Context, rel string, recursive, withTimes bool, access *Access) (*ListResult, error) {
	canonRoot, dirAbs, err := resolveLocalAuthorized(rel, access, true)
	if err != nil {
		return nil, err
	}
	fsRoot := relRoot(canonRoot)
	logRoot, err := openLogsRoot()
	if err != nil {
		return nil, err
	}
	defer logRoot.Close()
	fi, err := logRoot.Stat(fsRoot)
	if err != nil {
		return nil, mapRootErr(err)
	}
	if !fi.IsDir() {
		return nil, errors.New("path is a file, not a directory")
	}

	res := &ListResult{Path: relLogPath(dirAbs), Entries: []APIEntry{}}
	timed := 0
	add := func(abs string, info fs.FileInfo, displayName string) {
		e := APIEntry{
			Path:     relLogPath(abs),
			Name:     displayName,
			Type:     "file",
			Modified: info.ModTime().Format(tsLayout),
		}
		if info.IsDir() {
			e.Type = "dir"
		} else {
			e.Size = info.Size()
			e.Compressed = strings.HasSuffix(info.Name(), ".gz")
			if withTimes && timed == maxTimeSpanFiles {
				res.Note = "first_time/last_time are only given for the first " + strconv.Itoa(maxTimeSpanFiles) + " files; list a smaller folder for the rest"
			} else if withTimes {
				timed++
				if lf, err := openLog(ctx, abs); err == nil {
					if parse, err := lf.detectFormat(); err == nil {
						first, last := lf.timeSpan(parse)
						if !first.IsZero() {
							e.FirstTime = first.Format(tsLayout)
						}
						if !last.IsZero() {
							e.LastTime = last.Format(tsLayout)
						}
					}
					lf.Close()
				}
			}
		}
		res.Entries = append(res.Entries, e)
	}

	if !recursive {
		entries, err := fs.ReadDir(logRoot.FS(), fsRoot)
		if err != nil {
			return nil, mapRootErr(err)
		}
		for _, d := range entries {
			childLex := path.Join(fsRoot, d.Name())
			childCanon, err := canonicalLocalRel(logRoot, childLex)
			if err != nil {
				continue
			}
			if !access.AllowsOrAncestor(localSource, childCanon) {
				continue
			}
			info, err := logRoot.Stat(relRoot(childCanon))
			if err != nil {
				continue
			}
			if !info.IsDir() && !access.Allows(localSource, childCanon) {
				continue
			}
			abs := filepath.Join(logsDir, filepath.FromSlash(childCanon))
			add(abs, info, d.Name())
		}
		return res, nil
	}

	seen := map[string]bool{} // a symlink and its target are one file
	fs.WalkDir(logRoot.FS(), fsRoot, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d == nil {
			return nil
		}
		canon, cerr := canonicalLocalRel(logRoot, p)
		if cerr != nil {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if !access.AllowsOrAncestor(localSource, canon) {
				return fs.SkipDir
			}
			return nil
		}
		if !access.Allows(localSource, canon) || seen[canon] {
			return nil
		}
		seen[canon] = true
		if len(res.Entries) >= maxListEntries {
			res.Truncated = true
			return fs.SkipAll
		}
		if info, err := logRoot.Stat(relRoot(canon)); err == nil && !info.IsDir() {
			abs := filepath.Join(logsDir, filepath.FromSlash(canon))
			add(abs, info, path.Base(canon))
		}
		return nil
	})
	return res, ctx.Err()
}

// ── Reading ──────────────────────────────────────────────────────────────────

type LogLine struct {
	N    int    `json:"n"` // 1-based line number (0 when unknown, e.g. deep inside a huge file)
	Text string `json:"text"`
}

type ReadResult struct {
	Path       string     `json:"path"`
	Size       int64      `json:"size"`
	Modified   string     `json:"modified"`
	Compressed bool       `json:"compressed,omitempty"`
	Range      *RangeView `json:"range,omitempty"`
	StartLine  int        `json:"start_line,omitempty"`
	Lines      []LogLine  `json:"lines"`
	TotalLines int        `json:"total_lines,omitempty"` // set when the whole file was scanned
	HasMore    bool       `json:"has_more"`              // more lines follow the returned ones
	NextCursor int64      `json:"next_cursor,omitempty"` // pass as cursor to continue
	FileFirst  string     `json:"file_first_time,omitempty"`
	FileLast   string     `json:"file_last_time,omitempty"`
	Note       string     `json:"note,omitempty"`
}

type ReadOptions struct {
	Offset   int    // 1-based first line (line mode)
	Limit    int    // lines per call
	Tail     int    // last N lines (of the file, or of the time range)
	From, To string // time range: [from, to)
	Cursor   int64  // resume at this byte offset (from next_cursor)
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

func trimLine(b []byte) string {
	if len(b) > maxLineBytes {
		return string(b[:maxLineBytes]) + " …[truncated]"
	}
	return string(b)
}

// readLocalLog returns lines from a file:
//   - tail > 0: the last N lines (of the file, or of the from/to range)
//   - from/to:  entries in that time range, limit per call, continue via cursor
//   - otherwise `limit` lines starting at 1-based line `offset`
func readLocalLog(ctx context.Context, rel string, o ReadOptions, access *Access) (*ReadResult, error) {
	canonRel, fp, err := resolveLocalAuthorized(rel, access, false)
	if err != nil {
		return nil, err
	}
	lf, err := openLog(ctx, fp)
	if err != nil {
		return nil, err
	}
	defer lf.Close()

	res := &ReadResult{
		Path:       canonRel,
		Size:       lf.info.Size(),
		Modified:   lf.info.ModTime().Format(tsLayout),
		Compressed: lf.gz,
		Lines:      []LogLine{},
	}

	tr, err := parseTimeRange(o.From, o.To, time.Now())
	if err != nil {
		return nil, err
	}
	var parse tsParser
	if tr.active() {
		if parse, err = lf.detectFormat(); err != nil {
			return nil, err
		}
		res.Range = tr.view()
	}

	// Plain tail without a time range: only read the end of big files.
	if o.Tail > 0 && parse == nil && !lf.gz && lf.info.Size() > tailWindowBytes && o.Cursor == 0 {
		o.Cursor = lf.info.Size() - tailWindowBytes
		res.Note = "file larger than 16 MB: tail read from the last 16 MB"
	}

	sc, err := openScanner(lf, parse, tr, o.Cursor)
	if err != nil {
		return nil, err
	}
	if res.Note != "" {
		sc.off += sc.readLine() // drop the partial line we seeked into
		if sc.n > 0 {
			sc.n++
		}
	}
	skipBefore := int64(0)
	if lf.gz {
		skipBefore = o.Cursor
	}

	if o.Tail > 0 {
		tail := clampLimit(o.Tail, defaultReadLines, maxReadLines)
		ring := make([]LogLine, 0, tail)
		size, cut := 0, false
		for sc.next() {
			if sc.lineOff < skipBefore {
				continue
			}
			ring = append(ring, LogLine{N: sc.lineN, Text: trimLine(sc.text)})
			size += len(ring[len(ring)-1].Text)
			for len(ring) > tail || size > maxResultBytes {
				cut = len(ring) <= tail
				size -= len(ring[0].Text)
				ring = ring[1:]
			}
		}
		if cut {
			res.Note = strings.TrimSpace(res.Note + " long lines: only the last " + strconv.Itoa(len(ring)) + " fit in one reply")
		}
		res.Lines = ring
	} else {
		limit := clampLimit(o.Limit, defaultReadLines, maxReadLines)
		offset := 1
		if parse == nil && o.Cursor == 0 && o.Offset > 1 {
			offset = o.Offset
		}
		size := 0
		for sc.next() {
			if sc.lineOff < skipBefore || (sc.lineN > 0 && sc.lineN < offset) {
				continue
			}
			if len(res.Lines) == limit || size >= maxResultBytes {
				res.HasMore = true
				res.NextCursor = sc.lineOff
				break
			}
			res.Lines = append(res.Lines, LogLine{N: sc.lineN, Text: trimLine(sc.text)})
			size += len(res.Lines[len(res.Lines)-1].Text)
		}
	}

	if len(res.Lines) > 0 {
		res.StartLine = res.Lines[0].N
	}
	if !res.HasMore && !sc.pastTo && sc.n > 0 {
		res.TotalLines = sc.n - 1
	}
	if sc.err != nil {
		res.Note = strings.TrimSpace(res.Note + " file ended unexpectedly: " + sc.err.Error())
	}
	if parse != nil {
		first, last := lf.timeSpan(parse)
		if !first.IsZero() {
			res.FileFirst = first.Format(tsLayout)
		}
		if !last.IsZero() {
			res.FileLast = last.Format(tsLayout)
		}
		if len(res.Lines) == 0 {
			res.Note = "no entries in this time range in this file; check file_first_time/file_last_time — " +
				"older entries may be in a rotated file (list_logs with time_range=true shows each file's span)"
		}
	}
	return res, nil
}

// ── Searching ────────────────────────────────────────────────────────────────

type SearchMatch struct {
	Path   string    `json:"path"`
	Line   int       `json:"line"`
	Text   string    `json:"text"`
	Before []LogLine `json:"before,omitempty"`
	After  []LogLine `json:"after,omitempty"`
}

// size is the amount of log text in the match.
func (m SearchMatch) size() int {
	n := len(m.Text)
	for _, l := range m.Before {
		n += len(l.Text)
	}
	for _, l := range m.After {
		n += len(l.Text)
	}
	return n
}

type SearchResult struct {
	Query           string        `json:"query"`
	Path            string        `json:"path"`
	Range           *RangeView    `json:"range,omitempty"`
	FilesScanned    int           `json:"files_scanned"`
	FilesSkipped    int           `json:"files_skipped,omitempty"`    // time filter: no timestamps or too old
	FilesUnreadable int           `json:"files_unreadable,omitempty"` // no permission or damaged: results are incomplete
	Matches         []SearchMatch `json:"matches"`
	Note            string        `json:"note,omitempty"`
	Truncated       bool          `json:"truncated"` // stopped early at the match/file limit
}

type SearchOptions struct {
	Query         string
	Regex         bool
	CaseSensitive bool
	Context       int
	Limit         int
	FileGlob      string // optional, matched against the base name, e.g. "*.log"
	From, To      string // optional time range
}

// searchSlots limits how many searches scan files at once, so a burst of big
// searches can't take all CPU time. Others wait in line for a free slot.
var searchSlots = newFairSlots(max(2, runtime.GOMAXPROCS(0)))

// searchTurn is how long a search keeps its slot before it lines up again, so
// small searches don't wait for big ones to finish. A variable for tests.
var searchTurn = time.Second

type searchSlot struct {
	user  string
	held  bool
	since time.Time
}

func (s *searchSlot) take(ctx context.Context) error {
	if err := searchSlots.take(ctx, s.user); err != nil {
		return err
	}
	s.held, s.since = true, time.Now()
	return nil
}

func (s *searchSlot) release() {
	if s.held {
		searchSlots.release(s.user)
		s.held = false
	}
}

func (s *searchSlot) yield(ctx context.Context) error {
	if time.Since(s.since) < searchTurn {
		return nil
	}
	s.release()
	return s.take(ctx)
}

// matcher returns the line test for a search. Short patterns such as
// "(a?){1000}" repeated can expand to gigabytes, so size is limited twice. A match
// can't be interrupted, so big patterns only get the first maxLine bytes of a line.
func matcher(opt SearchOptions) (match func([]byte) bool, maxLine int, err error) {
	if len(opt.Query) > maxQueryBytes {
		return nil, 0, fmt.Errorf("query is too long (at most %d bytes)", maxQueryBytes)
	}
	if !opt.Regex && opt.CaseSensitive {
		q := []byte(opt.Query)
		return func(s []byte) bool { return bytes.Contains(s, q) }, maxScanLineBytes, nil
	}
	pat := opt.Query
	if !opt.Regex {
		pat = regexp.QuoteMeta(pat)
	}
	if !opt.CaseSensitive {
		pat = "(?i)" + pat
	}
	tree, err := syntax.Parse(pat, syntax.Perl)
	if err != nil {
		return nil, 0, errors.New("invalid query: " + err.Error())
	}
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return nil, 0, errors.New("invalid query: " + err.Error())
	}
	if len(prog.Inst) > maxRegexSize {
		return nil, 0, errors.New("regex is too complex; use fewer or smaller {n,m} repeats")
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, 0, errors.New("invalid query: " + err.Error())
	}
	return re.Match, maxMatchSteps / len(prog.Inst), nil
}

// searchLocalLogs greps a file, or every file under a directory, for a keyword or
// regex, optionally only within a time range.
func searchLocalLogs(ctx context.Context, rel string, opt SearchOptions, access *Access) (*SearchResult, error) {
	if opt.Query == "" {
		return nil, errors.New("query is required")
	}
	canonRoot, rootAbs, err := resolveLocalAuthorized(rel, access, true)
	if err != nil {
		return nil, err
	}
	fsRoot := relRoot(canonRoot)
	logRoot, err := openLogsRoot()
	if err != nil {
		return nil, err
	}
	defer logRoot.Close()
	fi, err := logRoot.Stat(fsRoot)
	if err != nil {
		return nil, mapRootErr(err)
	}
	if !fi.IsDir() && !access.Allows(localSource, canonRoot) {
		return nil, errOutside
	}

	if opt.FileGlob != "" {
		if _, err := filepath.Match(opt.FileGlob, ""); err != nil {
			return nil, errors.New("invalid file_glob: " + err.Error())
		}
	}
	tr, err := parseTimeRange(opt.From, opt.To, time.Now())
	if err != nil {
		return nil, err
	}

	limit := clampLimit(opt.Limit, defaultMatches, maxSearchMatches)
	ctxN := min(max(opt.Context, 0), maxContextLines)

	slot := &searchSlot{user: userKey(ctx)}
	if err := slot.take(ctx); err != nil {
		return nil, err
	}
	defer slot.release()
	// Compiled while holding a slot: a big pattern takes a lot of memory.
	match, maxLine, err := matcher(opt)
	if err != nil {
		return nil, err
	}

	res := &SearchResult{Query: opt.Query, Path: canonRoot, Matches: []SearchMatch{}}
	if tr.active() {
		res.Range = tr.view()
	}

	size := 0 // log text collected so far
	scanFile := func(path string, single bool) error {
		if err := slot.yield(ctx); err != nil { // files can be skipped without reading much
			return err
		}
		lf, err := openLog(ctx, path)
		if err != nil {
			return err
		}
		lf.slot = slot
		defer lf.Close()
		var parse tsParser
		if tr.active() {
			if !single && !tr.from.IsZero() && lf.info.ModTime().Before(tr.from) {
				res.FilesSkipped++ // last written before the range starts
				return nil
			}
			if parse, err = lf.detectFormat(); err != nil {
				if single {
					return err
				}
				res.FilesSkipped++
				return nil
			}
		}
		sc, err := openScanner(lf, parse, tr, 0)
		if err != nil {
			return err
		}
		res.FilesScanned++
		relp := relLogPath(path)
		var before []LogLine
		var pending []int // indices into res.Matches still collecting "after" context
		for sc.next() {
			ll := LogLine{N: sc.lineN}
			needText := ctxN > 0 || len(pending) > 0
			if needText {
				ll.Text = trimLine(sc.text)
			}

			kept := pending[:0]
			for _, i := range pending {
				m := &res.Matches[i]
				m.After = append(m.After, ll)
				size += len(ll.Text)
				if len(m.After) < ctxN {
					kept = append(kept, i)
				}
			}
			pending = kept
			if res.Truncated {
				if len(pending) == 0 || size >= maxResultBytes {
					return nil
				}
				continue // only complete the context of earlier matches
			}

			text := sc.text
			if len(text) > maxLine {
				text = text[:maxLine]
				res.Note = fmt.Sprintf("complex query: only the first %d KB of very long lines were searched", maxLine>>10)
			}
			if maxLine < maxScanLineBytes {
				if err := slot.yield(ctx); err != nil { // reading alone is too rare a chance
					return err
				}
			}
			if match(text) {
				if len(res.Matches) >= limit || size >= maxResultBytes {
					res.Truncated = true
					if len(pending) == 0 || size >= maxResultBytes {
						return nil
					}
					continue
				}
				if !needText {
					ll.Text = trimLine(sc.text)
				}
				m := SearchMatch{Path: relp, Line: ll.N, Text: ll.Text}
				if ctxN > 0 {
					m.Before = append([]LogLine(nil), before...)
				}
				res.Matches = append(res.Matches, m)
				size += m.size()
				if ctxN > 0 {
					pending = append(pending, len(res.Matches)-1)
				}
			}
			if ctxN > 0 {
				before = append(before, ll)
				if len(before) > ctxN {
					before = before[1:]
				}
			}
		}
		if sc.err != nil {
			res.FilesUnreadable++ // damaged, for example a cut-off .gz
		}
		return nil
	}

	if !fi.IsDir() {
		if err := scanFile(rootAbs, true); err != nil {
			return nil, err
		}
		return res, ctx.Err()
	}

	seen := map[string]bool{} // a symlink and its target are one file
	fs.WalkDir(logRoot.FS(), fsRoot, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d == nil {
			if errors.Is(err, fs.ErrPermission) && access.Allows(localSource, p) {
				res.FilesUnreadable++ // a whole folder
			}
			return nil
		}
		canon, cerr := canonicalLocalRel(logRoot, p)
		if cerr != nil {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if !access.AllowsOrAncestor(localSource, canon) {
				return fs.SkipDir
			}
			return nil
		}
		if !access.Allows(localSource, canon) || seen[canon] {
			return nil
		}
		seen[canon] = true
		if res.Truncated {
			return fs.SkipAll
		}
		if opt.FileGlob != "" {
			if ok, _ := filepath.Match(opt.FileGlob, path.Base(canon)); !ok {
				return nil
			}
		}
		if res.FilesScanned >= maxSearchFiles {
			res.Truncated = true
			return fs.SkipAll
		}
		abs := filepath.Join(logsDir, filepath.FromSlash(canon))
		// Symlinks to folders, pipes and files deleted meanwhile are no problem.
		if err := scanFile(abs, false); err != nil && !errors.Is(err, errIsDir) && !errors.Is(err, errNotFile) && !errors.Is(err, errNotFound) {
			res.FilesUnreadable++
		}
		return nil
	})
	return res, ctx.Err()
}
