// static.go serves the React SPA and hashed assets embedded in the executable.
package main

import (
	"embed"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed all:dist
var embeddedAssets embed.FS

func getMimeType(filePath string) string {
	ext := strings.ToLower(path.Ext(filePath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	default:
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
		return "application/octet-stream"
	}
}

// serveStatic serves only GET/HEAD requests, prefers embedded files, assigns
// long immutable caching to assets, and falls back to index.html for SPA paths.
func (s *server) serveStatic(w http.ResponseWriter, r *http.Request) bool {
	return serveStaticFS(w, r, embeddedAssets)
}

func serveStaticContent(w http.ResponseWriter, r *http.Request, name string, file fs.File) {
	if seeker, ok := file.(io.ReadSeeker); ok {
		var modTime = time.Time{}
		if info, err := file.Stat(); err == nil {
			modTime = info.ModTime()
		}
		http.ServeContent(w, r, name, modTime, seeker)
		return
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, file)
}

func serveStaticFS(w http.ResponseWriter, r *http.Request, assets fs.FS) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}

	distFS, err := fs.Sub(assets, "dist")
	if err != nil {
		return false
	}

	reqPath := path.Clean(r.URL.Path)
	if reqPath == "/" || reqPath == "." {
		reqPath = "index.html"
	} else {
		reqPath = strings.TrimPrefix(reqPath, "/")
	}

	// Try serving the exact file if it exists and is not a directory. Serve the
	// already-open file to avoid reopening it through http.FileServer.
	file, err := distFS.Open(reqPath)
	if err == nil {
		stat, statErr := file.Stat()
		if statErr == nil && !stat.IsDir() {
			defer file.Close()
			w.Header().Set("Content-Type", getMimeType(reqPath))
			if strings.HasPrefix(reqPath, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			serveStaticContent(w, r, reqPath, file)
			return true
		}
		_ = file.Close()
	}
	if strings.HasPrefix(reqPath, "assets/") || reqPath == "assets" {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
		} else {
			http.NotFound(w, r)
		}
		return true
	}

	// Fall back to the SPA entry point for any unresolved path.
	if indexFile, err := distFS.Open("index.html"); err == nil {
		defer indexFile.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		serveStaticContent(w, r, "index.html", indexFile)
		return true
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>UI not built</title><body><main><h1>UI not built</h1>
<p>Build the web interface with <code>npm run build -- --outDir src/server/dist</code> from the repository root, then restart the server.</p>
</main></body></html>`))
	}
	return true
}
