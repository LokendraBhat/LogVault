package main

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"time"
)

// ── Log timestamp detection & time-range arguments ───────────────────────────
//
// Lines are matched against a few common timestamp shapes. A file's format is
// detected once from its first lines, then only that format is tried per line.
// Timestamps without a zone are read in the server's local zone (set TZ).

// tsParser extracts the timestamp from a log line, if it has one.
type tsParser func(line []byte) (time.Time, bool)

type tsFormat struct {
	name  string
	parse tsParser
}

const tsSearchBytes = 200 // timestamps are looked for in the start of each line

var months = map[string]time.Month{
	"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6,
	"Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12,
}

var (
	// 2026-12-10T06:00:01Z, 2026-12-10 06:00:01,123, [2026-12-10 06:00:01], 2026/12/10 06:00:01 +0545
	isoRe = regexp.MustCompile(`(\d{4})[-/](\d{2})[-/](\d{2})[T ](\d{2}):(\d{2}):(\d{2})(?:[.,](\d{1,9}))?(?: ?(Z|UTC|GMT|[+-]\d{2}:?\d{2}))?`)
	// nginx / apache access logs: [10/Dec/2026:06:00:01 +0000]
	clfRe = regexp.MustCompile(`(\d{2})/(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)/(\d{4}):(\d{2}):(\d{2}):(\d{2}) ([+-]\d{4})`)
	// syslog: Dec 10 06:00:01 (no year)
	syslogRe = regexp.MustCompile(`^(?:<\d+>)?(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +(\d{1,2}) (\d{2}):(\d{2}):(\d{2})`)
)

var tsFormats = []tsFormat{
	{"iso", parseISO},
	{"clf", parseCLF},
	{"syslog", parseSyslog},
}

func head(line []byte) []byte {
	if len(line) > tsSearchBytes {
		return line[:tsSearchBytes]
	}
	return line
}

func atoi(b []byte) int {
	n := 0
	for _, c := range b {
		n = n*10 + int(c-'0')
	}
	return n
}

// zoneFrom parses "Z", "UTC", "GMT", "+05:45", "+0545", "-07"; nil → server local zone.
func zoneFrom(z []byte) *time.Location {
	if len(z) == 0 {
		return time.Local
	}
	if c := z[0]; c == 'Z' || c == 'U' || c == 'G' {
		return time.UTC
	}
	s := strings.ReplaceAll(string(z[1:]), ":", "")
	if len(s) < 4 {
		return time.Local
	}
	secs := (atoi([]byte(s[:2]))*60 + atoi([]byte(s[2:4]))) * 60
	if z[0] == '-' {
		secs = -secs
	}
	return time.FixedZone("", secs)
}

func validClock(mo time.Month, d, h, mi, s int) bool {
	return mo >= 1 && mo <= 12 && d >= 1 && d <= 31 && h < 24 && mi < 60 && s < 61
}

func parseISO(line []byte) (time.Time, bool) {
	m := isoRe.FindSubmatch(head(line))
	if m == nil && len(line) > tsSearchBytes && line[0] == '{' {
		m = isoRe.FindSubmatch(line[len(line)-tsSearchBytes:]) // Docker and logrus JSON put the time last
	}
	if m == nil {
		return time.Time{}, false
	}
	y, mo, d := atoi(m[1]), time.Month(atoi(m[2])), atoi(m[3])
	h, mi, s := atoi(m[4]), atoi(m[5]), atoi(m[6])
	if y < 1970 || y > 2200 || !validClock(mo, d, h, mi, s) {
		return time.Time{}, false
	}
	ns := 0
	if len(m[7]) > 0 {
		frac := string(m[7]) + "000000000"
		ns = atoi([]byte(frac[:9]))
	}
	return time.Date(y, mo, d, h, mi, s, ns, zoneFrom(m[8])), true
}

func parseCLF(line []byte) (time.Time, bool) {
	m := clfRe.FindSubmatch(head(line))
	if m == nil {
		return time.Time{}, false
	}
	d, mo, y := atoi(m[1]), months[string(m[2])], atoi(m[3])
	h, mi, s := atoi(m[4]), atoi(m[5]), atoi(m[6])
	if !validClock(mo, d, h, mi, s) {
		return time.Time{}, false
	}
	return time.Date(y, mo, d, h, mi, s, 0, zoneFrom(m[7])), true
}

func parseSyslog(line []byte) (time.Time, bool) {
	m := syslogRe.FindSubmatch(head(line))
	if m == nil {
		return time.Time{}, false
	}
	mo, d := months[string(m[1])], atoi(m[2])
	h, mi, s := atoi(m[3]), atoi(m[4]), atoi(m[5])
	if !validClock(mo, d, h, mi, s) {
		return time.Time{}, false
	}
	now := time.Now()
	t := time.Date(now.Year(), mo, d, h, mi, s, 0, time.Local)
	if t.After(now.Add(48 * time.Hour)) { // "Dec 31" read in January is last year
		t = t.AddDate(-1, 0, 0)
	}
	return t, true
}

var errNoTimestamps = errors.New("no recognizable timestamps in this file " +
	"(supported: 2006-01-02 15:04:05 / ISO-8601, syslog \"Jan 2 15:04:05\", nginx/apache \"02/Jan/2006:15:04:05 -0700\"); " +
	"use offset/limit, tail, or search_logs instead")

// detectFormat picks the timestamp format that matches the most of the given lines.
func detectFormat(sample []byte) (tsParser, error) {
	lines := bytes.Split(sample, []byte{'\n'})
	if len(lines) > 300 {
		lines = lines[:300]
	}
	var best tsParser
	bestN := 0
	for _, f := range tsFormats {
		n := 0
		for _, l := range lines {
			if _, ok := f.parse(l); ok {
				n++
			}
		}
		if n > bestN {
			best, bestN = f.parse, n
		}
	}
	if best == nil {
		return nil, errNoTimestamps
	}
	// Where entries start at the left edge, a date on an indented line is part of
	// a message. Files with indented entries (such as formatted JSON) keep them.
	// Only the first date after each unindented line is counted as an entry.
	entries, flush, seen := 0, 0, false
	for _, l := range lines {
		if !indented(l) {
			seen = false
		}
		if _, ok := best(l); ok && !seen {
			seen = true
			entries++
			if !indented(l) {
				flush++
			}
		}
	}
	if flush*2 <= entries {
		return best, nil
	}
	return func(line []byte) (time.Time, bool) {
		if indented(line) {
			return time.Time{}, false
		}
		return best(line)
	}, nil
}

// indented ignores a single space: it pads short level names (" INFO 2026-...").
func indented(line []byte) bool {
	return bytes.HasPrefix(line, []byte("\t")) || bytes.HasPrefix(line, []byte("  ")) || bytes.HasPrefix(line, []byte(" \t"))
}

// ── Time-range arguments (from / to) ─────────────────────────────────────────

type timeRange struct{ from, to time.Time }

func (t timeRange) active() bool { return !t.from.IsZero() || !t.to.IsZero() }

type RangeView struct {
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	Timezone string `json:"timezone"`
}

func (t timeRange) view() *RangeView {
	v := &RangeView{Timezone: time.Now().Format("MST -07:00")}
	if !t.from.IsZero() {
		v.From = t.from.Format(time.RFC3339)
	}
	if !t.to.IsZero() {
		v.To = t.to.Format(time.RFC3339)
	}
	return v
}

const timeArgHelp = `use e.g. "06:00", "2026-12-10 06:00", "2026-12-10T06:00:00Z", "today", "yesterday", "-2h" or "30m ago"`

// parseTimeArg turns a from/to argument into a time. Times without a date
// mean today; values without a zone use the server's local zone.
func parseTimeArg(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	switch strings.ToLower(s) {
	case "now":
		return now, nil
	case "today":
		return midnight, nil
	case "yesterday":
		return midnight.AddDate(0, 0, -1), nil
	}
	if rest, ok := strings.CutSuffix(s, " ago"); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(rest)); err == nil {
			return now.Add(-d), nil
		}
	}
	if strings.HasPrefix(s, "-") {
		if d, err := time.ParseDuration(s); err == nil {
			return now.Add(d), nil
		}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.Local), nil
		}
	}
	return time.Time{}, errors.New("cannot parse time " + `"` + s + `": ` + timeArgHelp)
}

func parseTimeRange(from, to string, now time.Time) (timeRange, error) {
	var tr timeRange
	var err error
	if tr.from, err = parseTimeArg(from, now); err != nil {
		return tr, err
	}
	if tr.to, err = parseTimeArg(to, now); err != nil {
		return tr, err
	}
	if !tr.from.IsZero() && !tr.to.IsZero() && !tr.from.Before(tr.to) {
		return tr, errors.New("from must be before to")
	}
	return tr, nil
}
