package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/auth"
	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/remoteimport"
	"chatgpt2api/internal/upstream/oauth"
)

func mountAccountRoutes(r chi.Router, d Dependencies) {
	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireAdmin(d.Auth))

		// User Keys
		r.Get("/api/auth/users", func(w http.ResponseWriter, r *http.Request) {
			items, err := d.Auth.ListUserKeys()
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			availablePlans, err := d.Account.AvailablePlans()
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"items":            items,
				"available_plans":  availablePlans,
				"available_routes": auth.AvailableRoutes,
			})
		})
		r.Post("/api/auth/users", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Name          string   `json:"name"`
				AllowedPlans  []string `json:"allowed_plans"`
				AllowedRoutes []string `json:"allowed_routes"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			item, rawKey, err := d.Auth.CreateUserKeyWithAccess(body.Name, body.AllowedPlans, body.AllowedRoutes)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, auth.ErrDuplicateName) || errors.Is(err, auth.ErrInvalidRequest) {
					status = http.StatusBadRequest
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"item": item, "raw_key": rawKey})
		})
		r.Post("/api/auth/users/{key_id}", func(w http.ResponseWriter, r *http.Request) {
			keyID := chi.URLParam(r, "key_id")
			var body struct {
				Name          *string   `json:"name"`
				Enabled       *bool     `json:"enabled"`
				Key           *string   `json:"key"`
				AllowedPlans  *[]string `json:"allowed_plans"`
				AllowedRoutes *[]string `json:"allowed_routes"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效的 JSON 请求体")
				return
			}
			item, err := d.Auth.UpdateUserKeyWithAccess(keyID, body.Name, body.Enabled, body.Key, body.AllowedPlans, body.AllowedRoutes)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, auth.ErrNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"item": item})
		})
		r.Delete("/api/auth/users/{key_id}", func(w http.ResponseWriter, r *http.Request) {
			keyID := chi.URLParam(r, "key_id")
			if err := d.Auth.DeleteUserKey(keyID); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, auth.ErrNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted_id": keyID})
		})

		// Account Groups
		r.Get("/api/account-groups", func(w http.ResponseWriter, r *http.Request) {
			groups, _ := d.Account.ListGroups()
			pgs, _ := d.Proxy.ListGroups()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"groups": groups, "proxy_groups": pgs})
		})
		r.Post("/api/account-groups", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				ID           string `json:"id"`
				Name         string `json:"name"`
				Proxy        string `json:"proxy"`
				ProxyGroupID string `json:"proxy_group_id"`
				Notes        string `json:"notes"`
				CreateOnly   bool   `json:"create_only"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求体")
				return
			}
			grp, err := d.Account.UpsertGroup(body.ID, body.Name, body.Proxy, body.ProxyGroupID, body.Notes, body.CreateOnly)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			groups, _ := d.Account.ListGroups()
			pgs, _ := d.Proxy.ListGroups()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"group": grp, "groups": groups, "proxy_groups": pgs})
		})
		r.Delete("/api/account-groups/{group_id}", func(w http.ResponseWriter, r *http.Request) {
			gid := chi.URLParam(r, "group_id")
			updatedIDs, err := d.Account.DeleteGroup(gid)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, account.ErrGroupNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			groups, _ := d.Account.ListGroups()
			pgs, _ := d.Proxy.ListGroups()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"deleted":      gid,
				"groups":       groups,
				"proxy_groups": pgs,
				"updated_ids":  updatedIDs,
				"removed_ids":  []string{},
				"errors":       []any{},
				"events":       []any{},
				"items":        []any{},
			})
		})

		// Accounts list & detail
		r.Get("/api/accounts", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			page, _ := strconv.Atoi(q.Get("page"))
			if page < 1 {
				page = 1
			}
			pageSize, _ := strconv.Atoi(q.Get("page_size"))
			if pageSize < 1 {
				pageSize = 500
			}
			items, total, allTotal, err := d.Account.List(page, pageSize, q.Get("keyword"), q.Get("status"), q.Get("group_id"), q.Get("memory_state"))
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"items":     items,
				"total":     total,
				"all_total": allTotal,
				"page":      page,
				"page_size": pageSize,
			})
		})
		r.Post("/api/accounts/selection-preview", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Selection *account.SelectionScope `json:"selection"`
			}
			if err := httpx.DecodeJSON(r, &body, 2<<20); err != nil || body.Selection == nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效选择范围")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, nil, nil, false)
			excluded := body.Selection.ExcludedAccountIDs
			if excluded == nil {
				excluded = []string{}
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"matching_count":       len(targets) + len(excluded),
				"selected_count":       len(targets),
				"excluded_account_ids": excluded,
				"errors":               errs,
			})
		})
		r.Get("/api/accounts/{account_id}", func(w http.ResponseWriter, r *http.Request) {
			acc, err := d.Account.GetByID(chi.URLParam(r, "account_id"))
			if err != nil {
				httpx.WriteError(w, http.StatusNotFound, "账号不存在")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"item": d.Account.ProjectDetail(acc)})
		})
		r.Get("/api/accounts/{account_id}/access-token", func(w http.ResponseWriter, r *http.Request) {
			acc, err := d.Account.GetByID(chi.URLParam(r, "account_id"))
			if err != nil || strings.TrimSpace(acc.AccessToken) == "" {
				httpx.WriteError(w, http.StatusNotFound, "Access Token 不存在")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"access_token": acc.AccessToken})
		})
		r.Get("/api/accounts/{account_id}/refresh-token", func(w http.ResponseWriter, r *http.Request) {
			acc, err := d.Account.GetByID(chi.URLParam(r, "account_id"))
			if err != nil || strings.TrimSpace(acc.RefreshToken) == "" {
				httpx.WriteError(w, http.StatusNotFound, "Refresh Token 不存在")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"refresh_token": acc.RefreshToken})
		})
		r.Post("/api/accounts/{account_id}/test", func(w http.ResponseWriter, r *http.Request) {
			accID := chi.URLParam(r, "account_id")
			acc, err := d.Account.GetByID(accID)
			if err != nil {
				httpx.WriteError(w, http.StatusNotFound, "账号不存在")
				return
			}
			var body struct {
				Mode   string `json:"mode"`
				Model  string `json:"model"`
				Prompt string `json:"prompt"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效测试请求")
				return
			}
			if body.Mode == "" {
				body.Mode = "chat"
			}
			beforeRow := d.Account.ProjectDetail(acc)
			var content string
			var durMs int64
			var testErr error
			modeLabel := "对话"
			if body.Mode == "image" {
				modeLabel = "生图"
				if body.Model == "" {
					body.Model = d.Catalog.GetCatalog().Defaults.ImageModel
				}
				if body.Prompt == "" {
					body.Prompt = "A minimal geometric cube icon."
				}
				content, durMs, testErr = d.ImageTask.RunSingleAccountImageTest(r.Context(), acc, body.Model, body.Prompt)
			} else {
				if body.Model == "" {
					body.Model = d.Catalog.GetCatalog().Defaults.ChatModel
				}
				if body.Prompt == "" {
					body.Prompt = "Reply with OK."
				}
				content, durMs, testErr = d.Chat.RunAccountTest(r.Context(), acc, body.Model, body.Prompt)
			}
			afterRow, syncErr := d.Account.SyncSingleAccount(r.Context(), accID)
			afterQuotaLabel := beforeRow.QuotaLabel
			quotaDeducted := false
			if syncErr == nil {
				afterQuotaLabel = afterRow.QuotaLabel
				if !beforeRow.QuotaUnknown && !afterRow.QuotaUnknown && afterRow.QuotaRemaining < beforeRow.QuotaRemaining {
					quotaDeducted = true
				}
			}
			status, label, tone, errCode, errMsg := "success", "测试成功", "success", "", ""
			httpStatus := http.StatusOK
			if testErr != nil {
				status, label, tone, errCode, errMsg = "failed", "测试失败", "danger", "test_failed", testErr.Error()
				httpStatus = http.StatusBadGateway
			}
			caller := httpx.IdentityFromContext(r.Context())
			callerName, callerKeyID := "Admin", "admin"
			if caller != nil {
				callerName, callerKeyID = caller.Name, caller.ID
			}
			callType := "chat"
			var imgURLs []string
			if body.Mode == "image" {
				callType = "image"
				if content != "" {
					imgURLs = []string{content}
				}
			}
			d.CallLog.Record(calllog.RecordInput{
				Endpoint:        "/api/accounts/{account_id}/test",
				Method:          http.MethodPost,
				Model:           body.Model,
				CallType:        callType,
				Status:          status,
				HTTPStatus:      httpStatus,
				DurationMs:      durMs,
				CallerName:      callerName,
				CallerKeyID:     callerKeyID,
				AccountID:       acc.ID,
				AccountEmail:    acc.Email,
				AttemptCount:    1,
				ErrorCode:       errCode,
				ErrorMessage:    errMsg,
				RequestSummary:  body.Prompt,
				ResponseSummary: content,
				ImageURLs:       imgURLs,
				TimingsMs:       map[string]int{"upstream_ms": int(durMs)},
			})
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"status":             status,
				"status_label":       label,
				"tone":               tone,
				"account_id":         accID,
				"account_label":      acc.Email,
				"mode":               body.Mode,
				"mode_label":         modeLabel,
				"model":              body.Model,
				"duration_ms":        durMs,
				"content":            content,
				"quota_before_label": beforeRow.QuotaLabel,
				"quota_after_label":  afterQuotaLabel,
				"quota_deducted":     quotaDeducted,
				"error_code":         errCode,
				"error_message":      errMsg,
			})
		})

		// Account import/create
		r.Post("/api/accounts", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tokens          []string         `json:"tokens"`
				Accounts        []map[string]any `json:"accounts"`
				SyncAfterImport *bool            `json:"sync_after_import"`
				Refresh         *bool            `json:"refresh"`
				ReturnItems     *bool            `json:"return_items"`
				TargetGroupID   *string          `json:"target_group_id"`
			}
			if err := httpx.DecodeJSON(r, &body, 20<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效导入请求")
				return
			}
			var inputs []account.ImportInput
			for _, tok := range body.Tokens {
				if strings.TrimSpace(tok) != "" {
					inputs = append(inputs, account.ImportInput{AccessToken: strings.TrimSpace(tok)})
				}
			}
			for _, item := range body.Accounts {
				at := pickStr(item, "access_token", "accessToken", "token")
				if at == "" {
					continue
				}
				in := account.ImportInput{
					AccessToken:  at,
					RefreshToken: pickStr(item, "refresh_token", "refreshToken"),
					IDToken:      pickStr(item, "id_token", "idToken"),
					Email:        pickStr(item, "email"),
					UserID:       pickStr(item, "user_id", "account_id"),
					PlanType:     pickStr(item, "plan_type", "type"),
					SourceType:   pickStr(item, "source_type", "export_type"),
					Status:       pickStr(item, "status"),
					Proxy:        pickStr(item, "proxy"),
					GroupID:      pickStr(item, "group_id"),
				}
				if q, ok := item["quota"].(float64); ok {
					qi := int(q)
					in.Quota = &qi
				}
				inputs = append(inputs, in)
			}
			syncAfter := false
			if body.SyncAfterImport != nil {
				syncAfter = *body.SyncAfterImport
			} else if body.Refresh != nil {
				syncAfter = *body.Refresh
			}
			retItems := true
			if body.ReturnItems != nil {
				retItems = *body.ReturnItems
			}
			res, err := d.Account.ImportAccounts(r.Context(), inputs, body.TargetGroupID, syncAfter, retItems)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, res)
		})

		// Async batch delete
		r.Delete("/api/accounts", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs []string                `json:"account_ids"`
				Tokens     []string                `json:"tokens"`
				Selection  *account.SelectionScope `json:"selection"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效删除请求")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.Tokens, false)
			if len(targets) == 0 && len(errs) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "未指定要删除的账号")
				return
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			pid, targetIDs := d.Account.DeleteAsync(targets, errs...)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"progress_id": pid,
				"target_ids":  targetIDs,
				"errors":      errs,
			})
		})

		r.Post("/api/accounts/import-cleanup", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccessTokens []string `json:"access_tokens"`
				AccountIDs   []string `json:"account_ids"`
				Remove       bool     `json:"remove"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			if len(body.AccountIDs) == 0 && len(body.AccessTokens) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "account_ids is required")
				return
			}
			targets, errs := d.Account.ResolveSelection(nil, body.AccountIDs, body.AccessTokens, false)
			if errs == nil {
				errs = []account.MutationError{}
			}
			abnormalCnt, removedIDs, events, cleanupErr := d.Account.CleanupImportedAbnormal(targets, body.Remove)
			if cleanupErr != nil {
				httpx.WriteError(w, http.StatusInternalServerError, cleanupErr.Error())
				return
			}
			admissionEvents := account.OperationErrorEvents("delete_account", errs, 0, time.Now().UTC())
			for index := range events {
				events[index].Sequence = len(admissionEvents) + index + 1
			}
			events = append(admissionEvents, events...)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"checked":     len(targets),
				"abnormal":    abnormalCnt,
				"removed":     len(removedIDs),
				"updated_ids": []string{},
				"removed_ids": removedIDs,
				"errors":      errs,
				"events":      events,
				"items":       []any{},
			})
		})

		r.Post("/api/accounts/refresh-access-token", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Selection    *account.SelectionScope `json:"selection"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, false)
			if len(targets) == 0 && len(errs) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "未选择任何账号")
				return
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			pid, ids := d.Account.RefreshAccessTokenAsync(targets, errs...)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"progress_id": pid, "target_ids": ids, "errors": errs})
		})

		r.Post("/api/accounts/cooldown/clear", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Selection    *account.SelectionScope `json:"selection"`
				Kind         string                  `json:"kind"` // "" | "all" | "image" | "upload"
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, false)
			if len(targets) == 0 && len(errs) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "未选择任何账号")
				return
			}
			ids := make([]string, 0, len(targets))
			for _, t := range targets {
				ids = append(ids, strconv.FormatUint(t.ID, 10))
			}
			cleared, err := d.Account.ClearCooldown(ids, body.Kind)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, account.ErrValidation) {
					status = http.StatusBadRequest
				} else if errors.Is(err, account.ErrNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"cleared_ids": cleared, "kind": body.Kind, "errors": errs,
			})
		})

		r.Post("/api/accounts/memory", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Action       string                  `json:"action"`
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Selection    *account.SelectionScope `json:"selection"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			switch body.Action {
			case "enable", "disable", "refresh", "clear":
			default:
				httpx.WriteError(w, http.StatusBadRequest, "不支持的记忆操作类型")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, false)
			if len(targets) == 0 && len(errs) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "未选择任何账号")
				return
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			pid, ids := d.Account.ManageMemoryAsync(targets, body.Action, errs...)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"progress_id": pid, "target_ids": ids, "errors": errs})
		})

		r.Post("/api/accounts/conversations/clear", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Selection    *account.SelectionScope `json:"selection"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, false)
			if len(targets) == 0 && len(errs) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "未选择任何账号")
				return
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			pid, ids := d.Account.ClearConversationsAsync(targets, errs...)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"progress_id": pid, "target_ids": ids, "errors": errs})
		})

		syncHandler := func(legacy bool) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					AccountIDs   []string                `json:"account_ids"`
					AccessTokens []string                `json:"access_tokens"`
					Selection    *account.SelectionScope `json:"selection"`
				}
				_ = httpx.DecodeJSON(r, &body, 4<<20)
				targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, true)
				if errs == nil {
					errs = []account.MutationError{}
				}
				pid, ids := d.Account.SyncAsync(targets, legacy, errs...)
				httpx.WriteJSON(w, http.StatusOK, map[string]any{"progress_id": pid, "target_ids": ids, "errors": errs})
			}
		}
		r.Post("/api/accounts/sync", syncHandler(false))
		r.Post("/api/accounts/refresh", syncHandler(true))

		progressHandler := func(w http.ResponseWriter, r *http.Request) {
			prog, ok := d.Account.GetProgress(chi.URLParam(r, "progress_id"))
			if !ok {
				httpx.WriteError(w, http.StatusNotFound, "操作任务不存在")
				return
			}
			httpx.WriteJSON(w, http.StatusOK, prog)
		}
		r.Get("/api/accounts/operations/{progress_id}", progressHandler)
		r.Get("/api/accounts/refresh/progress/{progress_id}", progressHandler)

		r.Post("/api/accounts/export", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Format       string                  `json:"format"`
				Selection    *account.SelectionScope `json:"selection"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			if body.Format == "" {
				body.Format = "json"
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, true)
			if len(errs) > 0 {
				httpx.WriteErrorDetail(w, http.StatusBadRequest, map[string]any{"error": "部分账号不存在", "errors": errs})
				return
			}
			data, ct, fname, err := d.Account.ExportAccounts(targets, body.Format)
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
			w.Header().Set("X-Export-Requested", strconv.Itoa(len(targets)))
			w.Header().Set("X-Exported", strconv.Itoa(len(targets)))
			w.Header().Set("X-Skipped", "0")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		})

		r.Post("/api/accounts/update", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				ID           string  `json:"id"`
				AccessToken  string  `json:"access_token"`
				RefreshToken string  `json:"refresh_token"`
				Type         *string `json:"type"`
				SourceType   *string `json:"source_type"`
				Quota        *int    `json:"quota"`
				Proxy        *string `json:"proxy"`
				GroupID      *string `json:"group_id"`
			}
			if err := httpx.DecodeJSON(r, &body, 2<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效更新请求")
				return
			}
			item, err := d.Account.UpdateSingle(body.ID, body.AccessToken, body.RefreshToken, body.Type, body.SourceType, body.Quota, body.Proxy, body.GroupID)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, account.ErrNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"updated":       1,
				"removed":       0,
				"updated_ids":   []string{item.ID},
				"removed_ids":   []string{},
				"errors":        []any{},
				"events":        []any{},
				"items":         []account.AccountRow{item},
				"item":          item,
				"status_label":  "已完成",
				"tone":          "success",
				"message":       "账号已更新",
				"summary_items": []account.OperationSummaryItem{{Key: "updated", Label: "已更新", Value: 1}},
			})
		})

		r.Post("/api/accounts/batch-update", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Selection    *account.SelectionScope `json:"selection"`
				Status       *string                 `json:"status"`
				Operation    *string                 `json:"operation"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil || body.Status == nil {
				httpx.WriteError(w, http.StatusBadRequest, "status 不能为空")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, false)
			if len(targets) == 0 && len(errs) == 0 {
				httpx.WriteError(w, http.StatusBadRequest, "未选择任何账号")
				return
			}
			if errs == nil {
				errs = []account.MutationError{}
			}
			pid, ids := d.Account.BatchUpdateAsync(targets, *body.Status, errs...)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"progress_id": pid, "target_ids": ids, "errors": errs})
		})

		r.Post("/api/accounts/group", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs   []string                `json:"account_ids"`
				AccessTokens []string                `json:"access_tokens"`
				Selection    *account.SelectionScope `json:"selection"`
				GroupID      string                  `json:"group_id"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效分组绑定请求")
				return
			}
			targets, errs := d.Account.ResolveSelection(body.Selection, body.AccountIDs, body.AccessTokens, false)
			updatedIDs, err := d.Account.BindGroup(targets, body.GroupID)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, account.ErrGroupNotFound) {
					status = http.StatusNotFound
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			groups, _ := d.Account.ListGroups()
			pgs, _ := d.Proxy.ListGroups()
			if errs == nil {
				errs = []account.MutationError{}
			}
			events := account.OperationErrorEvents("bind_group", errs, 0, time.Now().UTC())
			statusLabel, tone := "已完成", "success"
			message := "账号分组已更新"
			if len(errs) > 0 {
				if len(updatedIDs) == 0 {
					statusLabel, tone = "失败", "danger"
				} else {
					statusLabel, tone = "部分完成", "warning"
				}
				message = fmt.Sprintf("账号分组已更新 %d 个，失败 %d 个", len(updatedIDs), len(errs))
			}
			summaryItems := []account.OperationSummaryItem{{Key: "updated", Label: "已更新", Value: len(updatedIDs)}}
			if len(errs) > 0 {
				summaryItems = append(summaryItems, account.OperationSummaryItem{
					Key: "failed", Label: "失败", Value: len(errs), Tone: "danger",
				})
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"group_id":      body.GroupID,
				"groups":        groups,
				"proxy_groups":  pgs,
				"updated":       len(updatedIDs),
				"removed":       0,
				"updated_ids":   updatedIDs,
				"removed_ids":   []string{},
				"errors":        errs,
				"events":        events,
				"items":         []any{},
				"status_label":  statusLabel,
				"tone":          tone,
				"message":       message,
				"summary_items": summaryItems,
			})
		})

		// OAuth
		r.Post("/api/accounts/oauth/start", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				EmailHint string `json:"email_hint"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			sid, authURL := d.Account.OAuthManager().Start(body.EmailHint)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"session_id":          sid,
				"authorize_url":       authURL,
				"expires_in":          "600",
				"redirect_uri_prefix": oauth.OAuthRedirectURI,
			})
		})
		r.Post("/api/accounts/oauth/finish", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				SessionID     string  `json:"session_id"`
				Callback      string  `json:"callback"`
				TargetGroupID *string `json:"target_group_id"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效 OAuth 回调")
				return
			}
			proxyURL, _ := d.Proxy.ResolveEgress("", "", "", "", "", "")
			cfg := d.Settings.Get()
			tok, err := d.Account.OAuthManager().Finish(r.Context(), body.SessionID, body.Callback, proxyURL, cfg.ProxyRuntime.SkipSSLVerify)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			res, err := d.Account.ImportAccounts(r.Context(), []account.ImportInput{{
				AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, IDToken: tok.IDToken, SourceType: "codex",
			}}, body.TargetGroupID, false, true)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"added":       res.Added,
				"skipped":     res.Skipped,
				"synced":      0,
				"updated_ids": res.UpdatedIDs,
				"removed_ids": []string{},
				"errors":      res.Errors,
				"events":      res.Events,
				"items":       res.Items,
			})
		})

		// CPA Pools
		r.Get("/api/cpa/pools", func(w http.ResponseWriter, r *http.Request) {
			pools, err := d.RemoteImport.ListCPAPools()
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"pools": pools})
		})
		r.Post("/api/cpa/pools", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Name      string `json:"name"`
				BaseURL   string `json:"base_url"`
				SecretKey string `json:"secret_key"`
			}
			if err := httpx.DecodeJSON(r, &body, 1<<20); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效请求")
				return
			}
			pool, err := d.RemoteImport.CreateCPAPool(body.Name, body.BaseURL, body.SecretKey)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			pools, _ := d.RemoteImport.ListCPAPools()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"pool": pool, "pools": pools})
		})
		r.Post("/api/cpa/pools/{pool_id}", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Name      *string `json:"name"`
				BaseURL   *string `json:"base_url"`
				SecretKey *string `json:"secret_key"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			pool, err := d.RemoteImport.UpdateCPAPool(chi.URLParam(r, "pool_id"), body.Name, body.BaseURL, body.SecretKey)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			pools, _ := d.RemoteImport.ListCPAPools()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"pool": pool, "pools": pools})
		})
		r.Delete("/api/cpa/pools/{pool_id}", func(w http.ResponseWriter, r *http.Request) {
			if err := d.RemoteImport.DeleteCPAPool(chi.URLParam(r, "pool_id")); err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			pools, _ := d.RemoteImport.ListCPAPools()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"pools": pools})
		})
		r.Get("/api/cpa/pools/{pool_id}/files", func(w http.ResponseWriter, r *http.Request) {
			pid := chi.URLParam(r, "pool_id")
			files, err := d.RemoteImport.ListCPAFiles(r.Context(), pid)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"pool_id": pid, "files": files})
		})
		r.Post("/api/cpa/pools/{pool_id}/import", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Names         []string `json:"names"`
				TargetGroupID *string  `json:"target_group_id"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			job, err := d.RemoteImport.StartCPAImport(chi.URLParam(r, "pool_id"), body.Names, body.TargetGroupID)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"import_job": job})
		})
		r.Get("/api/cpa/pools/{pool_id}/import", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"import_job": d.RemoteImport.GetJob(chi.URLParam(r, "pool_id"))})
		})

		// Sub2API Servers
		r.Get("/api/sub2api/servers", func(w http.ResponseWriter, r *http.Request) {
			servers, err := d.RemoteImport.ListSub2APIServers()
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"servers": servers})
		})
		r.Post("/api/sub2api/servers", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Name     string `json:"name"`
				BaseURL  string `json:"base_url"`
				Email    string `json:"email"`
				Password string `json:"password"`
				APIKey   string `json:"api_key"`
				GroupID  string `json:"group_id"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			srv, err := d.RemoteImport.CreateSub2APIServer(body.Name, body.BaseURL, body.Email, body.Password, body.APIKey, body.GroupID)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			servers, _ := d.RemoteImport.ListSub2APIServers()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"server": srv, "servers": servers})
		})
		r.Post("/api/sub2api/servers/{server_id}", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Name     *string `json:"name"`
				BaseURL  *string `json:"base_url"`
				Email    *string `json:"email"`
				Password *string `json:"password"`
				APIKey   *string `json:"api_key"`
				GroupID  *string `json:"group_id"`
			}
			_ = httpx.DecodeJSON(r, &body, 1<<20)
			srv, err := d.RemoteImport.UpdateSub2APIServer(chi.URLParam(r, "server_id"), body.Name, body.BaseURL, body.Email, body.Password, body.APIKey, body.GroupID)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			servers, _ := d.RemoteImport.ListSub2APIServers()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"server": srv, "servers": servers})
		})
		r.Delete("/api/sub2api/servers/{server_id}", func(w http.ResponseWriter, r *http.Request) {
			if err := d.RemoteImport.DeleteSub2APIServer(chi.URLParam(r, "server_id")); err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			servers, _ := d.RemoteImport.ListSub2APIServers()
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"servers": servers})
		})
		r.Get("/api/sub2api/servers/{server_id}/groups", func(w http.ResponseWriter, r *http.Request) {
			sid := chi.URLParam(r, "server_id")
			groups, err := d.RemoteImport.Sub2APIGroups(r.Context(), sid)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"server_id": sid, "groups": groups})
		})
		r.Get("/api/sub2api/servers/{server_id}/accounts", func(w http.ResponseWriter, r *http.Request) {
			sid := chi.URLParam(r, "server_id")
			var gidPtr *string
			if r.URL.Query().Has("group_id") {
				v := r.URL.Query().Get("group_id")
				gidPtr = &v
			}
			accs, err := d.RemoteImport.Sub2APIAccounts(r.Context(), sid, gidPtr)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"server_id": sid, "accounts": accs})
		})
		r.Post("/api/sub2api/servers/{server_id}/import", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AccountIDs          []string                           `json:"account_ids"`
				GroupBindings       []remoteimport.Sub2APIGroupBinding `json:"group_bindings"`
				CreateAccountGroups *bool                              `json:"create_account_groups"`
				TargetGroupID       *string                            `json:"target_group_id"`
			}
			_ = httpx.DecodeJSON(r, &body, 4<<20)
			createGroups := true
			if body.CreateAccountGroups != nil {
				createGroups = *body.CreateAccountGroups
			}
			job, err := d.RemoteImport.StartSub2APIImport(chi.URLParam(r, "server_id"), body.AccountIDs, body.TargetGroupID, body.GroupBindings, createGroups)
			if err != nil {
				writeRemoteImportErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"import_job": job})
		})
		r.Get("/api/sub2api/servers/{server_id}/import", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"import_job": d.RemoteImport.GetJob(chi.URLParam(r, "server_id"))})
		})
	})
}

func writeRemoteImportErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, remoteimport.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, remoteimport.ErrConflict):
		httpx.WriteError(w, http.StatusConflict, err.Error())
	case errors.Is(err, remoteimport.ErrInvalid):
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		httpx.WriteError(w, http.StatusBadGateway, err.Error())
	}
}

func pickStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
