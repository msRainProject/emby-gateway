package api

import (
	"bytes"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"

	"relay/web"
)

// SPAHandler returns an http.Handler that serves embedded SvelteKit static assets from web.DistFS()
// and falls back to index.html for client-side SPA routes (/, /admin, /admin/*, /account, /account/*).
func (h *Handler) SPAHandler() http.Handler {
	distFS, err := web.DistFS()
	if err != nil {
		h.deps.Logger.Error("load embedded web dist FS failed", "err", err)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setSecurityHeaders(w)
			http.Error(w, "web assets unavailable", http.StatusInternalServerError)
		})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		cleanURLPath := path.Clean("/" + r.URL.Path)
		trimmed := strings.TrimPrefix(cleanURLPath, "/")

		// Try serving an existing embedded static asset (excluding hidden dotfiles like .gitkeep).
		if trimmed != "" && !hasHiddenPathSegment(trimmed) {
			if info, statErr := fs.Stat(distFS, trimmed); statErr == nil && !info.IsDir() {
				serveEmbeddedFile(w, r, distFS, trimmed, info.ModTime())
				return
			}
		}

		// Fall back to SPA index.html only for recognized SPA routes.
		if isSPARoute(cleanURLPath) {
			serveSPAIndex(w, r, distFS)
			return
		}

		http.NotFound(w, r)
	})
}

func isSPARoute(cleanPath string) bool {
	if cleanPath == "/" || cleanPath == "/index.html" {
		return true
	}
	if cleanPath == "/admin" || strings.HasPrefix(cleanPath, "/admin/") {
		return true
	}
	if cleanPath == "/account" || strings.HasPrefix(cleanPath, "/account/") {
		return true
	}
	return false
}

func hasHiddenPathSegment(relPath string) bool {
	for _, seg := range strings.Split(relPath, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func serveEmbeddedFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, filePath string, modTime time.Time) {
	data, err := fs.ReadFile(fsys, filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	if strings.HasPrefix(filePath, "_app/immutable/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else if filePath == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}

	if ct := mime.TypeByExtension(filepath.Ext(filePath)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeContent(w, r, path.Base(filePath), modTime, bytes.NewReader(data))
}

func serveSPAIndex(w http.ResponseWriter, r *http.Request, fsys fs.FS) {
	info, err := fs.Stat(fsys, "index.html")
	if err != nil {
		http.Error(w, "web UI not built", http.StatusNotFound)
		return
	}
	data, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		http.Error(w, "failed to load web UI", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "index.html", info.ModTime(), bytes.NewReader(data))
}
