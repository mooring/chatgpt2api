package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/upload"
)

// Reference-image uploads: POST /api/uploads stores one image (multipart,
// field "file", also accepts "image") content-addressed under the caller's
// owner directory; GET /api/uploads/{name} serves it back to the owner (or
// an admin). Both require authentication; the returned URL is what Studio
// state/history and image tasks persist instead of base64 data URLs.
func mountUploadRoutes(r chi.Router, d Dependencies) {
	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireIdentity(d.Auth))
		r.Post("/api/uploads", d.handleUploadCreate)
		r.Get("/api/uploads/{name}", func(w http.ResponseWriter, r *http.Request) {
			d.handleUploadRead(w, r, chi.URLParam(r, "name"))
		})
	})
}

func (d Dependencies) handleUploadCreate(w http.ResponseWriter, r *http.Request) {
	id := httpx.IdentityFromContext(r.Context())
	if id == nil {
		httpx.WriteError(w, http.StatusUnauthorized, "未认证或密钥无效")
		return
	}
	if d.Upload == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "上传存储不可用")
		return
	}
	// Bound the whole multipart body before parsing: file limit plus
	// multipart framing overhead.
	r.Body = http.MaxBytesReader(w, r.Body, upload.MaxBytes+(1<<20))
	if err := r.ParseMultipartForm(upload.MaxBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "参考图超过 10MB 限制")
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, "解析 multipart 表单失败")
		return
	}
	var data []byte
	for _, field := range []string{"file", "image"} {
		files := r.MultipartForm.File[field]
		if len(files) == 0 {
			continue
		}
		f, err := files[0].Open()
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "读取上传文件失败")
			return
		}
		data, err = io.ReadAll(io.LimitReader(f, upload.MaxBytes+1))
		_ = f.Close()
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "读取上传文件失败")
			return
		}
		break
	}
	if data == nil {
		httpx.WriteError(w, http.StatusBadRequest, "缺少上传文件（file 字段）")
		return
	}
	res, err := d.Upload.Save(id.ID, data)
	if err != nil {
		switch {
		case errors.Is(err, upload.ErrTooLarge):
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "参考图超过 10MB 限制")
		case errors.Is(err, upload.ErrUnsupportedType):
			httpx.WriteError(w, http.StatusBadRequest, "仅支持 PNG、JPEG、WebP、GIF 参考图")
		default:
			httpx.WriteError(w, http.StatusInternalServerError, "保存参考图失败")
		}
		return
	}
	httpx.WriteJSON(w, http.StatusOK, res)
}

func (d Dependencies) handleUploadRead(w http.ResponseWriter, r *http.Request, name string) {
	id := httpx.IdentityFromContext(r.Context())
	if id == nil {
		httpx.WriteError(w, http.StatusUnauthorized, "未认证或密钥无效")
		return
	}
	if d.Upload == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "上传存储不可用")
		return
	}
	data, contentType, err := d.Upload.Read(id.ID, id.IsAdmin(), name)
	if err != nil {
		// Invalid names (incl. traversal) and cross-owner reads both 404:
		// neither existence nor layout is leaked.
		httpx.WriteError(w, http.StatusNotFound, "参考图不存在")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Content-Disposition", `inline; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
