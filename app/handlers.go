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

// renderViewPage shows raw. linkPath is the path used in URLs, displayPath the
// one shown to the user.
func renderViewPage(w http.ResponseWriter, linkPath, displayPath string, raw []byte, truncated bool) {
	content := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lineCount := strings.Count(content, "\n") + 1
	if strings.HasSuffix(content, "\n") {
		lineCount--
	}

	contentJSON, _ := json.Marshal(content)

	data := ViewPageData{
		FileName:     filepath.Base(linkPath),
		FilePath:     displayPath,
		ContentJSON:  template.JS(contentJSON),
		LineCount:    lineCount,
		Truncated:    truncated,
		DownloadURL:  pageURL("/download/", linkPath),
		BrowseURL:    browseURLFromFilePath(linkPath),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	viewerTmpl.Execute(w, data)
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
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
		if err != nil {
			httpLogError(w, r, errRemoteUnavailable)
			return
		}
		truncated := false
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if i := strings.LastIndex(cr, "/"); i >= 0 {
				if total, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil && total > int64(len(raw)) {
					truncated = true
				}
			}
		} else if resp.ContentLength > int64(len(raw)) {
			truncated = true
		}
		q := qualifyPath(source, rel)
		renderViewPage(w, q, q, raw, truncated)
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

	truncated := fi.Size() > maxBytes
	if truncated {
		f.Seek(-maxBytes, io.SeekEnd)
	}
	raw, _ := io.ReadAll(f)
	renderViewPage(w, rel, logsDir+"/"+rel, raw, truncated)
}

func logoHandler(w http.ResponseWriter, r *http.Request) {
	if logoPath == "" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, logoPath)
}
