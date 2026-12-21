package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/imagetask"
)

func mountImageTaskRoutes(r chi.Router, d Dependencies) {
	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireIdentity(d.Auth))

		r.Get("/api/image-tasks", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			rawIDs := strings.TrimSpace(r.URL.Query().Get("ids"))
			var ids []string
			if rawIDs != "" {
				for _, part := range strings.Split(rawIDs, ",") {
					if p := strings.TrimSpace(part); p != "" {
						ids = append(ids, p)
					}
				}
			}
			items, missing := d.ImageTask.ListForOwner(id.ID, ids)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "missing_ids": missing})
		})

		r.Post("/api/image-tasks/generations", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			var body struct {
				ClientTaskID    string `json:"client_task_id"`
				Prompt          string `json:"prompt"`
				Model           string `json:"model"`
				N               int    `json:"n"`
				Size            string `json:"size"`
				Quality         string `json:"quality"`
				OutputFormat    string `json:"output_format"`
				FrameCount      int    `json:"frame_count"`
				FrameDurationMs int    `json:"frame_duration_ms"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效生图任务请求")
				return
			}
			genReq := imagetask.GenerateRequest{
				ClientTaskID:    body.ClientTaskID,
				OwnerID:         id.ID,
				Mode:            "generate",
				Prompt:          body.Prompt,
				Model:           body.Model,
				N:               body.N,
				Size:            body.Size,
				Quality:         body.Quality,
				OutputFormat:    body.OutputFormat,
				FrameCount:      body.FrameCount,
				FrameDurationMs: body.FrameDurationMs,
			}
			applyIdentityAccess(&genReq, id)
			row, err := d.ImageTask.Submit(genReq)
			if err != nil {
				writeImageTaskErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, row)
		})

		r.Post("/api/image-tasks/edits", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			pCfg := d.Settings.Get().ProxyRuntime
			req, err := parseImageEditInput(r, d.imageSourceDeps(id), pCfg.ResourceProxyURL, pCfg.SkipSSLVerify)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			req.OwnerID = id.ID
			applyIdentityAccess(&req, id)
			req.Mode = "edit"
			row, err := d.ImageTask.Submit(req)
			if err != nil {
				writeImageTaskErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, row)
		})

		r.Post("/api/image-tasks/{task_id}/resume-poll", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			var body struct {
				ExtraTimeoutSecs float64 `json:"extra_timeout_secs"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			row, err := d.ImageTask.ResumePoll(id.ID, chi.URLParam(r, "task_id"), body.ExtraTimeoutSecs)
			if err != nil {
				writeImageTaskErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, row)
		})
	})
}

func writeImageTaskErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, imagetask.ErrQueueFull):
		httpx.WriteErrorDetail(w, http.StatusServiceUnavailable, map[string]any{"code": "queue_full", "error": err.Error()})
	case errors.Is(err, imagetask.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, err.Error())
	default:
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
	}
}
