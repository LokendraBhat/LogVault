package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
)

// ── Handlers ──────────────────────────────────────────────────────────────────

func entryViewsFromAPI(entries []APIEntry) []EntryView {
	views := make([]EntryView, 0, len(entries))
	for _, e := range entries {
		ev := EntryView{
			Name:     e.Name,
			IsDir:    e.Type == "dir",
			Modified: e.Modified,
		}
		if ev.IsDir {
			ev.BrowseURL = pageURL("/browse/", e.Path)
		} else {
			ev.Size = formatSize(e.Size)
			ev.SizeBytes = e.Size
			ev.DownloadURL = pageURL("/download/", e.Path)
			if !e.Compressed { // the viewer shows raw bytes
				ev.TailURL = pageURL("/tail/", e.Path)
				ev.ViewURL = pageURL("/view/", e.Path)
			}
		}
		views = append(views, ev)
	}
	return views
}

func browseHandler(w http.ResponseWriter, r *http.Request) {
	subPath := strings.TrimPrefix(r.URL.Path, p("/browse/"))
	subPath = strings.Trim(subPath, "/")
	source, rel := splitSourcePath(subPath)
	rel = strings.TrimLeft(rel, "/")

	access := accessFromRequest(r)
	var entries []EntryView
	if source == localSource {
		subPath = rel
		if rel == "" && authModeCurrent == authModeRBAC && !access.HasSource(localSource) {
			// Remote-only user at the global root: show allowed remote sources only.
		} else {
			canonRel, _, err := resolveLocalAuthorized(rel, access, true)
			if err != nil {
				httpLogError(w, r, err)
				return
			}
			logRoot, err := openLogsRoot()
			if err != nil {
				httpLogError(w, r, err)
				return
			}
			defer logRoot.Close()
			fsRel := relRoot(canonRel)
			info, err := logRoot.Stat(fsRel)
			if err != nil {
				httpLogError(w, r, mapRootErr(err))
				return
			}
			if !info.IsDir() {
				http.NotFound(w, r)
				return
			}
			entries, err = listDir(logRoot, fsRel, subPath, access)
			if err != nil {
				entries = []EntryView{}
			}
		}
		if subPath == "" {
			for _, id := range remoteSourceOrder {
				if !access.HasSource(id) {
					continue
				}
				entries = append(entries, EntryView{
					Name:      id + ":",
					IsDir:     true,
					BrowseURL: pageURL("/browse/", id+":/"),
				})
			}
		}
	} else {
		res, err := listSourceLogs(r.Context(), source, rel, false, false)
		if err != nil {
			httpLogError(w, r, err)
			return
		}
		entries = entryViewsFromAPI(res.Entries)
	}

	data := PageData{
		Entries:      entries,
		Count:        len(entries),
		SubPath:      subPath,
		ParentURL:    parentURL(subPath),
		BrowseRoot:   p("/browse/"),
		Crumbs:       buildCrumbs(subPath),
		Port:         getEnv("PORT", "8080"),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	browserTmpl.Execute(w, data)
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
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(rel)))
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

	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(rel)))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
	io.Copy(w, f)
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
