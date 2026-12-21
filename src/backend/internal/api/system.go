package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/config"
	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
)

func mountSystemRoutes(r chi.Router, d Dependencies) {
	// Public endpoints
	r.Get("/version", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"version": config.Version})
	})

	r.Get("/auth/status", func(w http.ResponseWriter, r *http.Request) {
		token := httpx.ExtractBearerToken(r)
		id, _ := d.Auth.Authenticate(token)
		httpx.WriteJSON(w, http.StatusOK, d.Auth.ProjectAuthView(id))
	})

	r.Post("/auth/login", func(w http.ResponseWriter, r *http.Request) {
		token := httpx.ExtractBearerToken(r)
		id, err := d.Auth.Authenticate(token)
		if err != nil {
			httpx.WriteError(w, http.StatusUnauthorized, "认证密钥无效")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, d.Auth.ProjectAuthView(id))
	})

	// Public image & thumbnail assets
	r.Get("/images/*", func(w http.ResponseWriter, r *http.Request) {
		rel := chi.URLParam(r, "*")
		data, ct, _, err := d.ImageStorage.ReadImage(r.Context(), rel)
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "图片不存在")
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})

	// Permanent prompt preview images downloaded at prompt-source sync time.
	r.Get("/prompt-images/*", func(w http.ResponseWriter, r *http.Request) {
		data, ct, err := d.Prompt.ReadPromptImage(chi.URLParam(r, "*"))
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "图片不存在")
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})

	r.Get("/image-thumbnails/*", func(w http.ResponseWriter, r *http.Request) {
		rel := chi.URLParam(r, "*")
		data, ct, err := d.ImageStorage.ReadThumbnail(r.Context(), rel)
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "缩略图不存在")
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})

	// Authenticated (studio + admin) endpoints
	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireIdentity(d.Auth))

		r.Get("/api/third-party-apps", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Settings.GetPublicThirdPartyApps())
		})
		r.Get("/api/model-catalog", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Catalog.GetCatalog())
		})
		r.Post("/api/images/import", importHistoryImagesHandler(d))
	})

	// Admin endpoints
	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireAdmin(d.Auth))

		// Settings
		r.Get("/api/settings", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Settings.GetView())
		})
		r.Patch("/api/settings", func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "读取请求失败")
				return
			}
			res, err := d.Settings.Patch(raw)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, settings.ErrRevisionConflict) {
					status = http.StatusConflict
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Post("/api/settings/retention-cleanup/preview", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				LogRetentionHours   *int `json:"log_retention_hours"`
				ImageRetentionHours *int `json:"image_retention_hours"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			httpx.WriteJSON(w, http.StatusOK, d.Retention.Execute(r.Context(), body.LogRetentionHours, body.ImageRetentionHours, true))
		})
		r.Post("/api/settings/retention-cleanup/run", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				LogRetentionHours   *int `json:"log_retention_hours"`
				ImageRetentionHours *int `json:"image_retention_hours"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			httpx.WriteJSON(w, http.StatusOK, d.Retention.Execute(r.Context(), body.LogRetentionHours, body.ImageRetentionHours, false))
		})
		r.Post("/api/settings/account-cleanup/preview", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AutoRemoveInvalid     *bool `json:"auto_remove_invalid_accounts"`
				AutoRemoveRateLimited *bool `json:"auto_remove_rate_limited_accounts"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			res, err := d.Account.CleanupAccounts(true, body.AutoRemoveInvalid, body.AutoRemoveRateLimited)
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Post("/api/settings/account-cleanup/run", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AutoRemoveInvalid     *bool `json:"auto_remove_invalid_accounts"`
				AutoRemoveRateLimited *bool `json:"auto_remove_rate_limited_accounts"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			res, err := d.Account.CleanupAccounts(false, body.AutoRemoveInvalid, body.AutoRemoveRateLimited)
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})

		// Dashboard
		r.Get("/api/dashboard", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Metrics.BuildDashboard())
		})

		// Logs
		r.Get("/api/logs", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			limit, _ := strconv.Atoi(q.Get("limit"))
			offset, _ := strconv.Atoi(q.Get("offset"))
			page := d.CallLog.Query(calllog.QueryParams{
				Type:           q.Get("type"),
				StartDate:      q.Get("start_date"),
				EndDate:        q.Get("end_date"),
				Status:         q.Get("status"),
				Endpoint:       q.Get("endpoint"),
				Model:          q.Get("model"),
				Account:        q.Get("account"),
				ConversationID: q.Get("conversation_id"),
				Search:         q.Get("search"),
				Limit:          limit,
				Offset:         offset,
			})
			httpx.WriteJSON(w, http.StatusOK, page)
		})
		r.Get("/api/logs/{log_id}", func(w http.ResponseWriter, r *http.Request) {
			detail, err := d.CallLog.GetDetail(chi.URLParam(r, "log_id"))
			if err != nil {
				httpx.WriteError(w, http.StatusNotFound, "调用日志不存在")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, detail)
		})
		r.Post("/api/logs/delete", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				IDs []string `json:"ids"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			removed, err := d.CallLog.Delete(body.IDs)
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("删除日志失败：%s", err.Error()))
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"removed": removed})
		})

		// Monitor
		r.Get("/api/monitor/realtime", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Monitor.Snapshot())
		})
		r.Get("/api/monitor/realtime/{call_id}", func(w http.ResponseWriter, r *http.Request) {
			detail, ok := d.Monitor.Detail(chi.URLParam(r, "call_id"))
			if !ok {
				httpx.WriteError(w, http.StatusNotFound, "实时记录不存在")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, detail)
		})

		// Proxy
		r.Get("/api/proxy/view", func(w http.ResponseWriter, r *http.Request) {
			view, err := d.Proxy.GetView()
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, view)
		})
		r.Post("/api/proxy/defaults", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				DefaultReference  proxy.ProxyReference  `json:"default_reference"`
				FallbackReference *proxy.ProxyReference `json:"fallback_reference"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效代理默认配置")
				return
			}
			res, err := d.Proxy.SaveDefaults(body.DefaultReference, body.FallbackReference)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Post("/api/proxy/groups", func(w http.ResponseWriter, r *http.Request) {
			var patch proxy.GroupPatch
			if err := httpx.DecodeJSON(r, &patch, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效代理组请求")
				return
			}
			res, err := d.Proxy.UpsertGroup(patch)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Delete("/api/proxy/groups/{group_id}", func(w http.ResponseWriter, r *http.Request) {
			res, err := d.Proxy.DeleteGroup(chi.URLParam(r, "group_id"))
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, proxy.ErrNotFound) {
					status = http.StatusNotFound
				} else if errors.Is(err, proxy.ErrInUse) {
					status = http.StatusConflict
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Post("/api/proxy/nodes/import", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Text         string   `json:"text"`
				ExistingURLs []string `json:"existing_urls"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效导入文本")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, d.Proxy.ImportNodes(body.Text, body.ExistingURLs))
		})
		r.Post("/api/proxy/test", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				URL string `json:"url"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"result": d.Proxy.TestProxyURL(r.Context(), body.URL)})
		})
		r.Post("/api/proxy/groups/test", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				ID     string `json:"id"`
				NodeID string `json:"node_id"`
				URL    string `json:"url"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			res, err := d.Proxy.TestGroup(r.Context(), body.ID, body.NodeID, body.URL)
			if err != nil {
				httpx.WriteError(w, http.StatusNotFound, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Get("/api/proxy/runtime", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Proxy.RuntimeStatus())
		})
		r.Post("/api/proxy/clearance/test", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				TargetURL string `json:"target_url"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"result": d.Proxy.TestClearance(r.Context(), body.TargetURL)})
		})

		// Gallery & Image Storage
		r.Get("/api/images", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			page, _ := strconv.Atoi(q.Get("page"))
			pageSize, _ := strconv.Atoi(q.Get("page_size"))
			httpx.WriteJSON(w, http.StatusOK, d.ImageStorage.QueryGallery(q.Get("start_date"), q.Get("end_date"), q.Get("tag"), q.Get("search"), page, pageSize))
		})
		r.Post("/api/images/retention-cleanup", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.ImageStorage.RetentionCleanup(r.Context(), nil, false))
		})
		r.Post("/api/images/delete", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Paths       []string `json:"paths"`
				StartDate   string   `json:"start_date"`
				EndDate     string   `json:"end_date"`
				AllMatching bool     `json:"all_matching"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			removed := d.ImageStorage.Delete(r.Context(), body.Paths, body.StartDate, body.EndDate, body.AllMatching)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"removed": removed})
		})
		r.Post("/api/images/download", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Paths []string `json:"paths"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			zipBytes, err := d.ImageStorage.BuildZip(r.Context(), body.Paths)
			if err != nil {
				httpx.WriteError(w, http.StatusNotFound, "未找到可下载的图片")
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="images.zip"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		})
		r.Get("/api/images/download/*", func(w http.ResponseWriter, r *http.Request) {
			data, ct, fname, err := d.ImageStorage.ReadImage(r.Context(), chi.URLParam(r, "*"))
			if err != nil {
				httpx.WriteError(w, http.StatusNotFound, "图片不存在")
				return
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		})
		r.Post("/api/images/genbox-push", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Path string `json:"path"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			res, err := d.ImageStorage.PushToGenBox(r.Context(), body.Path)
			if err != nil {
				httpx.WriteErrorDetail(w, http.StatusBadRequest, map[string]any{"code": "genbox_push_failed", "message": err.Error()})
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})
		r.Post("/api/images/tags", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Path string   `json:"path"`
				Tags []string `json:"tags"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			tags, err := d.ImageStorage.SetTags(body.Path, body.Tags)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "tags": tags})
		})
		r.Post("/api/images/never-expire", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Paths       []string `json:"paths"`
				NeverExpire bool     `json:"never_expire"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			if len(body.Paths) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "请选择要更新的图片")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, d.ImageStorage.SetNeverExpire(body.Paths, body.NeverExpire))
		})
		r.Get("/api/images/storage", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.ImageStorage.StorageStats())
		})
		r.Post("/api/images/storage/compress", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.ImageStorage.CompressLocal())
		})
		r.Post("/api/images/storage/cleanup-to-target", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			targetMB, _ := strconv.Atoi(q.Get("target_free_mb"))
			if targetMB < 1 {
				targetMB = 500
			}
			dryRun := q.Get("dry_run") == "true" || q.Get("dry_run") == "1"
			httpx.WriteJSON(w, http.StatusOK, d.ImageStorage.CleanupToTargetFreeMB(r.Context(), targetMB, dryRun))
		})
		r.Post("/api/image-storage/test", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"result": d.ImageStorage.TestWebDAV(r.Context())})
		})
		r.Post("/api/image-storage/sync", func(w http.ResponseWriter, r *http.Request) {
			res, err := d.ImageStorage.SyncLocalToWebDAV(r.Context())
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"result": res})
		})

		// Backups (Cloudflare R2)
		r.Post("/api/backup/test", func(w http.ResponseWriter, r *http.Request) {
			code, err := d.Backup.TestConnection(r.Context())
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"result": map[string]any{"ok": true, "status": code}})
		})
		r.Get("/api/backups", func(w http.ResponseWriter, r *http.Request) {
			items, state, err := d.Backup.ListBackups(r.Context())
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "state": state})
		})
		r.Post("/api/backups/run", func(w http.ResponseWriter, r *http.Request) {
			res, err := d.Backup.RunBackup(r.Context())
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"result": res})
		})
		r.Post("/api/backups/delete", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Key string `json:"key"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			if err := d.Backup.DeleteBackup(r.Context(), body.Key); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		})
	})
}
