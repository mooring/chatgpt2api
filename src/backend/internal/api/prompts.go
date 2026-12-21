package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/prompt"
)

func mountPromptRoutes(r chi.Router, d Dependencies) {
	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireIdentity(d.Auth))
		r.Get("/api/prompts", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Prompt.GetLibrary())
		})
	})

	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireAdmin(d.Auth))

		r.Post("/api/admin/prompt-sources/refresh", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Prompt.RefreshAll(r.Context()))
		})
		r.Post("/api/admin/prompt-sources/refresh-failed", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Prompt.RefreshFailed(r.Context()))
		})
		r.Post("/api/admin/prompt-sources/{source_id}/refresh", func(w http.ResponseWriter, r *http.Request) {
			view, err := d.Prompt.RefreshSource(r.Context(), chi.URLParam(r, "source_id"))
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, prompt.ErrSourceNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, view)
		})
		r.Post("/api/admin/prompt-sources/{source_id}", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Enabled *bool `json:"enabled"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求体")
				return
			}
			view, err := d.Prompt.UpdateSource(chi.URLParam(r, "source_id"), body.Enabled)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, prompt.ErrSourceNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, view)
		})
	})
}
