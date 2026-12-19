package webui

import (
	"embed"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

//go:embed all:dist
var embeddedDist embed.FS

var reservedPrefixes = []string{
	"/api/",
	"/v1/",
	"/auth/",
	"/images/",
	"/image-thumbnails/",
	"/files/",
}

// Handler serves the compiled Vue SPA from an optional external directory
// override (--web-dir / CHATGPT2API_WEB_DIR), falling back to the embedded
// dist filesystem compiled into the Go binary.
type Handler struct {
	fsys fs.FS
}

func NewHandler(externalDir string) (*Handler, error) {
	if strings.TrimSpace(externalDir) != "" {
		info, err := os.Stat(externalDir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, os.ErrInvalid
		}
		return &Handler{fsys: os.DirFS(externalDir)}, nil
	}
	sub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		return nil, err
	}
	return &Handler{fsys: sub}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	reqPath := r.URL.Path
	for _, prefix := range reservedPrefixes {
		if strings.HasPrefix(reqPath, prefix) || reqPath == strings.TrimSuffix(prefix, "/") {
			http.NotFound(w, r)
			return
		}
	}

	cleaned := strings.TrimPrefix(path.Clean("/"+reqPath), "/")
	if cleaned == "" || cleaned == "." {
		h.serveFile(w, r, "index.html")
		return
	}

	if h.fileExists(cleaned) {
		h.serveFile(w, r, cleaned)
		return
	}

	// Do not swallow missing static assets (e.g., .js, .css, .png, .map) with index.html.
	if ext := filepath.Ext(cleaned); ext != "" {
		http.NotFound(w, r)
		return
	}
	h.serveFile(w, r, "index.html")
}

func (h *Handler) fileExists(name string) bool {
	info, err := fs.Stat(h.fsys, name)
	return err == nil && !info.IsDir()
}

func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	f, err := h.fsys.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
	} else if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, info.Name(), info.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
