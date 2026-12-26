package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// ── Handlers ──────────────────────────────────────────────────────────────────

func browseHandler(w http.ResponseWriter, r *http.Request) {
	subPath := strings.TrimPrefix(r.URL.Path, p("/browse/"))
	subPath = strings.Trim(subPath, "/")

	targetDir, ok := resolveUI(w, r, subPath)
	if !ok {
		return
	}

	logRoot, err := openLogsRoot()
	if err != nil {
		httpLogError(w, r, err)
		return
	}
	defer logRoot.Close()
	relDir, err := relFromAbs(targetDir)
	if err != nil {
		httpLogError(w, r, err)
		return
	}
	info, err := logRoot.Stat(relDir)
	if err != nil {
		httpLogError(w, r, mapRootErr(err))
		return
	}
	if !info.IsDir() {
		http.NotFound(w, r)
		return
	}

	entries, err := listDir(logRoot, relDir, subPath)
	if err != nil {
		entries = []EntryView{}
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
	if name == "" {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	fp, ok := resolveUI(w, r, name)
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

	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(name)))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
	io.Copy(w, f)
}

func viewHandler(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, p("/view/"))
	if name == "" {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	fp, ok := resolveUI(w, r, name)
	if !ok {
		return
	}

	const maxBytes = 5 * 1024 * 1024 // 5 MB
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

	content := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lineCount := strings.Count(content, "\n") + 1
	if strings.HasSuffix(content, "\n") {
		lineCount--
	}

	contentJSON, _ := json.Marshal(content)

	data := ViewPageData{
		FileName:     filepath.Base(name),
		FilePath:     logsDir + "/" + name,
		ContentJSON:  template.JS(contentJSON),
		LineCount:    lineCount,
		Truncated:    truncated,
		DownloadURL:  p("/download/" + name),
		BrowseURL:    browseURLFromFilePath(name),
		AuthEnabled:  auth.enabled,
		LogoutAction: p("/logout"),
		LogoURL:      logoURL,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	viewerTmpl.Execute(w, data)
}

func logoHandler(w http.ResponseWriter, r *http.Request) {
	if logoPath == "" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, logoPath)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"status":"ok","time":"%s"}`, time.Now().UTC().Format(time.RFC3339))
}
