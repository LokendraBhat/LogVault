package main

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Tests for problems found in audits: time ranges, resuming a tail, search limits.

func timeWindow(t *testing.T, name, from, to, query string) int {
	t.Helper()
	res, err := searchLogs(context.Background(), name, SearchOptions{Query: query, Limit: 500, From: from, To: to})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return len(res.Matches)
}

func TestTimeFormats(t *testing.T) {
	reset(t)
	defer func(l *time.Location) { time.Local = l }(time.Local)
	time.Local = time.FixedZone("NPT", 5*3600+45*60)
	msg := strings.Repeat("m", 400)
	var docker, padded strings.Builder
	docker.WriteString(`{"log":"short","time":"2026-01-02T05:00:00Z"}` + "\n")
	padded.WriteString("DEBUG 2026-01-02 05:00:00 start\n")
	for i := range 50 {
		fmt.Fprintf(&docker, `{"log":"ERROR %s","stream":"stderr","time":"2026-01-02T06:%02d:00.123456789Z"}`+"\n", msg, i)
		fmt.Fprintf(&padded, " WARN 2026-01-02 06:%02d:00 ERROR\n", i)
	}
	writeLog(t, "docker.log", docker.String())
	writeLog(t, "padded.log", padded.String())
	writeLog(t, "pg.log", "2026-01-02 06:10:00.123 UTC [77] ERROR\n")
	for _, c := range []struct {
		name, from, to string
		want           int
	}{
		{"docker.log", "2026-01-02T06:00:00Z", "2026-01-02T07:00:00Z", 50},
		{"docker.log", "2026-01-02T04:00:00Z", "2026-01-02T05:30:00Z", 0},
		{"padded.log", "2026-01-02 06:00", "2026-01-02 07:00", 50},
		{"pg.log", "2026-01-02T06:00:00Z", "2026-01-02T07:00:00Z", 1},
		{"pg.log", "2026-01-02 06:00", "2026-01-02 07:00", 0},
	} {
		if n := timeWindow(t, c.name, c.from, c.to, "ERROR"); n != c.want {
			t.Errorf("%s %s to %s: %d matches, want %d", c.name, c.from, c.to, n, c.want)
		}
	}
}

// Old dates in a printed table must not send the binary search past the range.
func TestTimeWindowWithTables(t *testing.T) {
	reset(t)
	rng := rand.New(rand.NewSource(1))
	var b strings.Builder
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)
	for i := range 20000 {
		fmt.Fprintf(&b, "%s entry %d\n", at.Add(time.Duration(i)*time.Second).Format("2006-01-02 15:04:05"), i)
		if rng.Intn(200) == 0 {
			b.WriteString(strings.Repeat("| 7 | 2020-01-01 00:00:00 | paid |\n", 200))
		}
	}
	writeLog(t, "tables.log", b.String())
	for range 100 {
		from := at.Add(time.Duration(rng.Intn(19900)) * time.Second)
		if n := timeWindow(t, "tables.log", from.Format("2006-01-02 15:04:05"), from.Add(time.Minute).Format("2006-01-02 15:04:05"), " entry "); n != 60 {
			t.Fatalf("minute from %s: %d entries, want 60", from.Format("15:04:05"), n)
		}
	}
}

func firstID(t *testing.T, lines <-chan string) string {
	t.Helper()
	for l := range lines {
		if id, ok := strings.CutPrefix(l, "id: "); ok {
			return id
		}
	}
	t.Fatal("no id")
	return ""
}

func TestTailResume(t *testing.T) {
	reset(t)
	fp := filepath.Join(logsDir, "a.log")
	writeLog(t, "a.log", "old 1\nold 2\n")
	id := firstID(t, openTail(t, "/tail-stream/a.log?n=0", ""))

	writeLog(t, "a.log", "old 1\nold 2\nold 3\n")
	lines := openTail(t, "/tail-stream/a.log?since="+id, "")
	for l := range lines {
		if strings.Contains(l, "old 2") || strings.Contains(l, "rotated") {
			t.Fatalf("unchanged file: got %q", l)
		}
		if l == "data: old 3" {
			break
		}
	}

	// Replaced while away, and already longer than the resume offset.
	for how, replace := range map[string]func(){
		"rotated":   func() { os.Rename(fp, fp+".1") },
		"truncated": func() { os.Truncate(fp, 0) },
	} {
		writeLog(t, "a.log", "old 1\nold 2\n")
		replace()
		writeLog(t, "a.log", "new 1\nnew 2\nnew 3\n")
		lines := openTail(t, "/tail-stream/a.log?since="+id, "")
		if !sawLine(lines, "event: rotated", 2*time.Second) || !sawLine(lines, "data: new 1", 2*time.Second) {
			t.Errorf("%s while away: start of the new file is missing", how)
		}
	}

	big := "old 1\nold 2\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", 100000)
	writeLog(t, "a.log", big)
	if !sawLine(openTail(t, "/tail-stream/a.log?since="+id, ""), "event: skipped", 2*time.Second) {
		t.Error("a gap over 8 MB is not announced")
	}
}

// The id keeps matching while a file grows past the part that is hashed.
func TestTailIDWhileGrowing(t *testing.T) {
	reset(t)
	writeLog(t, "g.log", "")
	lines := openTail(t, "/tail-stream/g.log", "")
	id := firstID(t, lines)
	f, err := os.OpenFile(filepath.Join(logsDir, "g.log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range 6 {
		fmt.Fprintf(f, "%d %s\n", i, strings.Repeat("y", 300))
		time.Sleep(50 * time.Millisecond)
		id = firstID(t, lines)
		if sawLine(openTail(t, "/tail-stream/g.log?since="+id, ""), "event: rotated", 100*time.Millisecond) {
			t.Fatalf("after line %d: id %s no longer matches", i, id)
		}
	}
}

func TestTailFollowsMovedSymlink(t *testing.T) {
	defer func(d time.Duration) { tailHeartbeat = d }(tailHeartbeat)
	tailHeartbeat = 100 * time.Millisecond
	reset(t)
	link := filepath.Join(logsDir, "app/current.log")
	writeLog(t, "app/1.log", "day one\n")
	writeLog(t, "app/2.log", "day two\n")
	os.Symlink("1.log", link)
	lines := openTail(t, "/tail-stream/app/current.log", "")
	if !sawLine(lines, "data: day one", 2*time.Second) {
		t.Fatal("no first line")
	}
	os.Remove(link)
	os.Symlink("2.log", link)
	last := ""
	for l := range lines { // the server ends the stream
		if id, ok := strings.CutPrefix(l, "id: "); ok {
			last = id
		}
	}
	if !sawLine(openTail(t, "/tail-stream/app/current.log?since="+last, ""), "data: day two", 2*time.Second) {
		t.Errorf("reconnect with id %q misses the new file", last)
	}
}

func TestSearchPatternLimits(t *testing.T) {
	reset(t)
	for q, ok := range map[string]bool{
		strings.Repeat("(?:a?){1000}", 80):   false,
		strings.Repeat("x", 1001):            false,
		"caf\xe9":                            false,
		"((a{0,30}){0,30})b":                 true,
		`\d{1,3}(\.\d{1,3}){3} .{0,500}LINE`: true,
		strings.Repeat("é", 500):             true,
	} {
		_, err := searchLogs(context.Background(), "team-a", SearchOptions{Query: q, Regex: strings.ContainsAny(q, "({")})
		if (err == nil) != ok {
			t.Errorf("%.30q: %v, want ok=%v", q, err, ok)
		}
	}
}

func TestContextOfLastMatch(t *testing.T) {
	reset(t)
	writeLog(t, "c.log", "ERROR 1\nERROR 2\nat x\nat y\n")
	res, err := searchLogs(context.Background(), "c.log", SearchOptions{Query: "ERROR", Limit: 1, Context: 3})
	if err != nil || len(res.Matches) != 1 || len(res.Matches[0].After) != 3 || !res.Truncated {
		t.Errorf("%+v %v", res, err)
	}
}

func TestOfflineAgentWithFolderGrants(t *testing.T) {
	reset(t)
	startAgent(t)
	s := loginAs(t, "down:/a", "web:/nginx", "web:/db")
	wantCode(t, "offline agent", do("/browse/down:/", s, ""), 502)
	writeLog(t, "nginx/t.log", "2026-01-02 06:00:00 R-T\n")
	if b := do("/api/search?q=R-T&path=web:/&from=2026-01-02+05:00", s, "").Body.String(); !strings.Contains(b, `"range"`) {
		t.Errorf("no range in a merged search: %s", b)
	}
}
