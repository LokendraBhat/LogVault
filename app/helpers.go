package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ── Helpers ───────────────────────────────────────────────────────────────────

// httpLogError writes the standard error response for a log path failure.
func httpLogError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errOutside):
		http.Error(w, "Access denied", http.StatusForbidden)
	case errors.Is(err, errNoPerm):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, errRemoteTimeout):
		http.Error(w, err.Error(), http.StatusGatewayTimeout)
	case errors.Is(err, errRemoteUnavailable):
		http.Error(w, err.Error(), http.StatusBadGateway)
	default:
		http.NotFound(w, r)
	}
}

// resolveUI resolves a URL-supplied relative log path, checks RBAC access
// against the canonical target, and writes the error response on failure.
func resolveUI(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	_, fp, err := resolveLocalAuthorized(name, accessFromRequest(r), false)
	if err != nil {
		httpLogError(w, r, err)
		return "", false
	}
	return fp, true
}

func formatSize(bytes int64) string {
	switch {
	case bytes < 1024:
		return fmt.Sprintf("%d B", bytes)
	case bytes < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(bytes)/1024)
	case bytes < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
	default:
		return fmt.Sprintf("%.2f GB", float64(bytes)/(1024*1024*1024))
	}
}

// buildCrumbs builds the breadcrumb trail for a given subPath.
func buildCrumbs(subPath string) []Crumb {
	if subPath == "" {
		return nil
	}
	parts := strings.Split(subPath, "/")
	crumbs := make([]Crumb, len(parts))
	for i, part := range parts {
		crumbs[i] = Crumb{
			Name:   part,
			URL:    pageURL("/browse/", strings.Join(parts[:i+1], "/")),
			IsLast: i == len(parts)-1,
		}
	}
	return crumbs
}

// parentURL returns the browse URL for the parent of subPath.
func parentURL(subPath string) string {
	idx := strings.LastIndex(subPath, "/")
	if idx < 0 {
		return p("/browse/")
	}
	return pageURL("/browse/", subPath[:idx])
}

// browseURLFromFilePath returns the browse URL for the directory containing
// the given file path (relative to logsDir).
func browseURLFromFilePath(name string) string {
	idx := strings.LastIndex(name, "/")
	if idx < 0 {
		return p("/browse/")
	}
	return pageURL("/browse/", name[:idx])
}
