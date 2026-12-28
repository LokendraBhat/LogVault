package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ── Handlers ──────────────────────────────────────────────────────────────────

// entryViews prepares a listing of folder dir for the page: folders first, then
// by name. Links use the name as listed, so a symlink keeps its own path.
func entryViews(dir string, entries []APIEntry) []EntryView {
	views := make([]EntryView, 0, len(entries))
	for _, e := range entries {
		logPath := path.Join(dir, e.Name)
		ev := EntryView{Name: e.Name, IsDir: e.Type == "dir", Modified: e.Modified}
		if t, err := time.Parse(tsLayout, e.Modified); err == nil {
			ev.Modified = t.Local().Format("2006-01-02 15:04")
		}
		if ev.IsDir {
			ev.BrowseURL = pageURL("/browse/", logPath)
		} else {
			ev.Size = formatSize(e.Size)
			ev.SizeBytes = e.Size
			ev.DownloadURL = pageURL("/download/", logPath)
			if !e.Compressed { // the viewer shows raw bytes
				ev.TailURL = pageURL("/tail/", logPath)
				ev.ViewURL = pageURL("/view/", logPath)
			}
		}
		views = append(views, ev)
	}
	slices.SortFunc(views, func(a, b EntryView) int {
		if a.IsDir != b.IsDir {
			if a.IsDir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return views
}

func browseHandler(w http.ResponseWriter, r *http.Request) {
	subPath := strings.Trim(strings.TrimPrefix(r.URL.Path, p("/browse/")), "/")
	source, rel := splitSourcePath(subPath)
	if source == localSource {
		subPath = strings.TrimLeft(rel, "/")
	}
	res, err := listSourceLogs(r.Context(), source, rel, false, false)
	if err != nil {
		httpLogError(w, r, err)
		return
	}
	entries := entryViews(subPath, res.Entries)
	displayPath := subPath
	if source == localSource {
		displayPath = path.Join(logsDir, subPath)
	}

	data := PageData{
		Entries:      entries,
		Count:        len(entries),
		SubPath:      subPath,
		DisplayPath:  displayPath,
		ParentURL:    parentURL(subPath),
		BrowseRoot:   p("/browse/"),
		Crumbs:       buildCrumbs(subPath),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	browserTmpl.Execute(w, data)
}

// attachment is the Content-Disposition value for downloading rel, with quotes
// and non-English letters in the name encoded.
func attachment(rel string) string {
	return mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(rel)})
}

func downloadHandler(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, p("/download/"))
	source, rel := splitSourcePath(name)
	rel = strings.TrimLeft(rel, "/")
	if rel == "" {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	if source != localSource {
		clean, scope, err := remoteExactScope(r.Context(), source, rel)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		rel = clean
		resp, err := remoteDownloadRequest(r.Context(), source, rel, "", scope)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			httpLogError(w, r, errRemoteUnavailable)
			return
		}
		w.Header().Set("Content-Disposition", attachment(rel))
		w.Header().Set("Content-Type", "application/octet-stream")
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			w.Header().Set("Content-Length", cl)
		}
		io.Copy(w, resp.Body)
		return
	}

	fp, ok := resolveUI(w, r, rel)
	if !ok {
		return
	}

	f, fi, err := openLogHandle(fp)
	if err != nil {
		httpLogError(w, r, err)
		return
	}
	defer f.Close()

	if fi.IsDir() {
		http.Error(w, "Cannot download a directory", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Disposition", attachment(rel))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")  // logs grow: never reuse an old copy
	http.ServeContent(w, r, "", fi.ModTime(), f) // supports resuming
}

// viewContent marks where the page gets the log text. No name can fake it, because
// the template escapes quotes.
const viewContent = `"LOG CONTENT"`

// renderViewPage shows the text from log. It is streamed, because many big pages
// at once would not fit in memory. linkPath is the path used in URLs, displayPath
// the one shown to the user.
func renderViewPage(w http.ResponseWriter, linkPath, displayPath string, log io.Reader, truncated bool) {
	data := ViewPageData{
		FileName:     filepath.Base(linkPath),
		FilePath:     displayPath,
		ContentJSON:  template.JS(viewContent),
		Truncated:    truncated,
		DownloadURL:  pageURL("/download/", linkPath),
		BrowseURL:    browseURLFromFilePath(linkPath),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var page strings.Builder
	viewerTmpl.Execute(&page, data)
	before, after, _ := strings.Cut(page.String(), viewContent)
	io.WriteString(w, before+`"`)
	if err := writeJSONText(w, log); err != nil {
		panic(http.ErrAbortHandler) // half a page must not look complete
	}
	io.WriteString(w, `"`+after)
}

// writeJSONText copies r to w as the inside of a JSON string.
func writeJSONText(w io.Writer, r io.Reader) error {
	buf := make([]byte, 32<<10)
	kept := 0 // bytes of a character that was cut off at the end of the last read
	for {
		n, err := r.Read(buf[kept:])
		n += kept
		end := n
		if err == nil {
			for i := max(n-utf8.UTFMax+1, 0); i < n; i++ {
				if utf8.RuneStart(buf[i]) && !utf8.FullRune(buf[i:n]) {
					end = i
					break
				}
			}
		}
		text, _ := json.Marshal(string(buf[:end]))
		if _, werr := w.Write(text[1 : len(text)-1]); werr != nil {
			return werr
		}
		kept = copy(buf, buf[end:n])
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func viewHandler(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, p("/view/"))
	source, rel := splitSourcePath(name)
	rel = strings.TrimLeft(rel, "/")
	if rel == "" {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	const maxBytes = 5 * 1024 * 1024 // 5 MB

	if source != localSource {
		clean, scope, err := remoteExactScope(r.Context(), source, rel)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		rel = clean
		resp, err := remoteDownloadRequest(r.Context(), source, rel, fmt.Sprintf("bytes=-%d", maxBytes), scope)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		defer resp.Body.Close()
		truncated := resp.ContentLength > maxBytes
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if i := strings.LastIndex(cr, "/"); i >= 0 {
				if total, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil && total > maxBytes {
					truncated = true
				}
			}
		}
		q := qualifyPath(source, rel)
		renderViewPage(w, q, q, io.LimitReader(resp.Body, maxBytes), truncated)
		return
	}

	fp, ok := resolveUI(w, r, rel)
	if !ok {
		return
	}

	f, fi, err := openLogHandle(fp)
	if err != nil {
		httpLogError(w, r, err)
		return
	}
	defer f.Close()
	if fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	start := max(fi.Size()-maxBytes, 0)
	renderViewPage(w, rel, logsDir+"/"+rel, io.NewSectionReader(f, start, maxBytes), start > 0)
}

func logoHandler(w http.ResponseWriter, r *http.Request) {
	if logoPath == "" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, logoPath)
}
