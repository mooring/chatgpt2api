package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/auth"
	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/editablefile"
	"chatgpt2api/internal/domain/imagetask"
	"chatgpt2api/internal/protocol/chat"
	"chatgpt2api/internal/protocol/tokenizer"
)

// imageErrorStatus maps an image generation error to an HTTP status,
// setting Retry-After when every account is cooling down / daily-limited.
// applyIdentityAccess copies the caller key's plan/route/group
// authorization into an image request. Admins are unrestricted even if a
// stored key row carries restrictions; empty means unrestricted.
func applyIdentityAccess(req *imagetask.GenerateRequest, id *auth.Identity) {
	if id == nil || id.IsAdmin() {
		return
	}
	req.AllowedPlans = id.AllowedPlans
	req.AllowedRoutes = id.AllowedRoutes
	req.AllowedGroupIDs = id.AllowedGroupIDs
}

// writeImageError writes an image generation error, projecting the stable
// NoImageAccountError code (no_authorized_image_account vs
// image_account_cooling) when present.
func writeImageError(w http.ResponseWriter, err error) {
	status := imageErrorStatus(w, err)
	var noAcc *account.NoImageAccountError
	if errors.As(err, &noAcc) && noAcc.Code != "" {
		httpx.WriteErrorDetail(w, status, map[string]any{
			"code":  noAcc.Code,
			"error": err.Error(),
		})
		return
	}
	httpx.WriteError(w, status, err.Error())
}

func imageErrorStatus(w http.ResponseWriter, err error) int {
	var noAcc *account.NoImageAccountError
	if errors.As(err, &noAcc) {
		if noAcc.RetryAfterSecs > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(noAcc.RetryAfterSecs, 10))
			return http.StatusTooManyRequests
		}
		return http.StatusServiceUnavailable
	}
	if errors.Is(err, imagetask.ErrInvalid) {
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

func mountAIRoutes(r chi.Router, d Dependencies) {
	// Public published editable-file download endpoint
	r.Get("/files/*", func(w http.ResponseWriter, r *http.Request) {
		fullPath, fname, err := d.EditableFile.ResolvePublishedFile(chi.URLParam(r, "*"))
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "文件不存在")
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
		http.ServeFile(w, r, fullPath)
	})

	r.Group(func(r chi.Router) {
		r.Use(httpx.RequireIdentity(d.Auth))

		r.Get("/v1/models", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, d.Catalog.GetOpenAIModels())
		})

		r.Post("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			var body struct {
				Model           string           `json:"model"`
				Prompt          string           `json:"prompt"`
				N               int              `json:"n"`
				Stream          bool             `json:"stream"`
				Modalities      []string         `json:"modalities"`
				OutputFormat    string           `json:"output_format"`
				FrameCount      int              `json:"frame_count"`
				FrameDurationMs int              `json:"frame_duration_ms"`
				ThinkingEffort  string           `json:"thinking_effort"`
				ReasoningEffort string           `json:"reasoning_effort"`
				Reasoning       map[string]any   `json:"reasoning"`
				Messages        []map[string]any `json:"messages"`
				Tools           []map[string]any `json:"tools"`
			}
			rawBody, err := readRawJSON(r, &body, 20<<20)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效的 JSON 请求体")
				return
			}

			// Detect image_chat mode (image model OR modalities includes "image")
			isImageChat := d.Catalog.IsImageModel(body.Model)
			for _, m := range body.Modalities {
				if strings.EqualFold(m, "image") {
					isImageChat = true
				}
			}

			if isImageChat {
				handleImageChatCompletion(w, r, d, id, body.Model, body.Messages, body.Prompt, body.N, body.Stream, body.OutputFormat, body.FrameCount, body.FrameDurationMs)
				return
			}

			webSearch := false
			for _, t := range body.Tools {
				if typ, _ := t["type"].(string); strings.Contains(typ, "search") {
					webSearch = true
				}
			}

			effort := chat.NormalizeThinkingEffort(body.ThinkingEffort)
			if effort == "" {
				effort = chat.NormalizeThinkingEffort(body.ReasoningEffort)
			}
			if effort == "" && body.Reasoning != nil {
				if eff, ok := body.Reasoning["effort"].(string); ok {
					effort = chat.NormalizeThinkingEffort(eff)
				}
			}

			if err := expandUploadSourcesInValue(body.Messages, d.imageSourceDeps(id)); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			start := time.Now()
			d.Monitor.StartCall(callID, "/v1/chat/completions", body.Model, "chat")
			cw := newCaptureWriter(w)
			meta, status, err := d.Chat.HandleChatCompletions(r.Context(), cw, body.Model, body.Messages, body.Prompt, body.Stream, webSearch, effort)
			durMs := time.Since(start).Milliseconds()

			callStatus, errCode, errMsg := "success", "", ""
			if err != nil {
				callStatus, errCode, errMsg = "failed", "upstream_error", err.Error()
				if status == http.StatusTooManyRequests {
					callStatus = "rate_limited"
				}
				if !body.Stream || status >= 400 {
					httpx.WriteError(cw, status, err.Error())
				}
			}
			d.Monitor.FinishCallWithTimings(callID, callStatus, status, meta.AccountEmail, errCode, errMsg, meta.Switched, meta.Attempts, map[string]int{"upstream_ms": int(durMs)})
			d.CallLog.Record(calllog.RecordInput{
				CallID: callID, Endpoint: "/v1/chat/completions", Method: http.MethodPost,
				Model: body.Model, CallType: "chat", Status: callStatus, HTTPStatus: status,
				RawRequest: string(rawBody), RawResponse: cw.buf.String(),
				DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID,
				AccountID: meta.AccountID, AccountEmail: meta.AccountEmail,
				AccountSwitched: meta.Switched, AttemptCount: meta.Attempts,
				PromptTokens: meta.PromptTokens, CompletionTokens: meta.CompletionTokens,
				ErrorCode: errCode, ErrorMessage: errMsg, ConversationID: meta.ConversationID,
				ImageURLs: meta.ImageURLs,
				TimingsMs: map[string]int{"upstream_ms": int(durMs)},
			})
		})

		r.Post("/v1/responses", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			var body map[string]any
			rawBody, err := readRawJSON(r, &body, 20<<20)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效的 JSON 请求体")
				return
			}
			model, _ := body["model"].(string)
			stream, _ := body["stream"].(bool)
			if err := expandUploadSourcesInValue(body, d.imageSourceDeps(id)); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			start := time.Now()
			d.Monitor.StartCall(callID, "/v1/responses", model, "responses")
			cw := newCaptureWriter(w)
			meta, status, err := d.Chat.HandleResponses(r.Context(), cw, body)
			durMs := time.Since(start).Milliseconds()
			callStatus, errMsg := "success", ""
			if err != nil {
				callStatus, errMsg = "failed", err.Error()
				if !stream || status >= 400 {
					httpx.WriteError(cw, status, err.Error())
				}
			}
			d.Monitor.FinishCallWithTimings(callID, callStatus, status, meta.AccountEmail, "", errMsg, meta.Switched, meta.Attempts, map[string]int{"upstream_ms": int(durMs)})
			d.CallLog.Record(calllog.RecordInput{
				CallID: callID, Endpoint: "/v1/responses", Method: http.MethodPost,
				Model: model, CallType: "responses", Status: callStatus, HTTPStatus: status,
				RawRequest: string(rawBody), RawResponse: cw.buf.String(),
				DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID,
				AccountID: meta.AccountID, AccountEmail: meta.AccountEmail,
				AccountSwitched: meta.Switched, AttemptCount: meta.Attempts,
				PromptTokens: meta.PromptTokens, CompletionTokens: meta.CompletionTokens,
				ErrorMessage: errMsg, ConversationID: meta.ConversationID,
				ImageURLs: meta.ImageURLs,
				TimingsMs: map[string]int{"upstream_ms": int(durMs)},
			})
		})

		r.Post("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			var body map[string]any
			rawBody, err := readRawJSON(r, &body, 20<<20)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "无效的 JSON 请求体")
				return
			}
			model, _ := body["model"].(string)
			stream, _ := body["stream"].(bool)
			if err := expandUploadSourcesInValue(body, d.imageSourceDeps(id)); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			start := time.Now()
			d.Monitor.StartCall(callID, "/v1/messages", model, "messages")
			cw := newCaptureWriter(w)
			meta, status, err := d.Chat.HandleAnthropicMessages(r.Context(), cw, body)
			durMs := time.Since(start).Milliseconds()
			callStatus, errMsg := "success", ""
			if err != nil {
				callStatus, errMsg = "failed", err.Error()
				if !stream || status >= 400 {
					httpx.WriteError(cw, status, err.Error())
				}
			}
			d.Monitor.FinishCallWithTimings(callID, callStatus, status, meta.AccountEmail, "", errMsg, meta.Switched, meta.Attempts, map[string]int{"upstream_ms": int(durMs)})
			d.CallLog.Record(calllog.RecordInput{
				CallID: callID, Endpoint: "/v1/messages", Method: http.MethodPost,
				Model: model, CallType: "messages", Status: callStatus, HTTPStatus: status,
				RawRequest: string(rawBody), RawResponse: cw.buf.String(),
				DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID,
				AccountID: meta.AccountID, AccountEmail: meta.AccountEmail,
				AccountSwitched: meta.Switched, AttemptCount: meta.Attempts,
				PromptTokens: meta.PromptTokens, CompletionTokens: meta.CompletionTokens,
				ErrorMessage: errMsg, ConversationID: meta.ConversationID,
				ImageURLs: meta.ImageURLs,
				TimingsMs: map[string]int{"upstream_ms": int(durMs)},
			})
		})

		r.Post("/v1/search", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			var body struct {
				Prompt string `json:"prompt"`
			}
			if err := httpx.DecodeJSON(r, &body, 4<<20); err != nil || strings.TrimSpace(body.Prompt) == "" {
				httpx.WriteError(w, http.StatusBadRequest, "prompt 不能为空")
				return
			}
			callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			start := time.Now()
			d.Monitor.StartCall(callID, "/v1/search", "gpt-5.5", "search")
			out, meta, err := d.Chat.HandleSearch(r.Context(), body.Prompt)
			durMs := time.Since(start).Milliseconds()
			if err != nil {
				d.Monitor.FinishCall(callID, "failed", http.StatusBadGateway, meta.AccountEmail, "search_failed", err.Error(), meta.Switched, meta.Attempts)
				d.CallLog.Record(calllog.RecordInput{
					CallID: callID, Endpoint: "/v1/search", Method: http.MethodPost,
					Model: "gpt-5.5", CallType: "search", Status: "failed", HTTPStatus: http.StatusBadGateway,
					DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID, ErrorMessage: err.Error(), RequestSummary: body.Prompt,
				})
				httpx.WriteError(w, http.StatusBadGateway, err.Error())
				return
			}
			d.Monitor.FinishCall(callID, "success", http.StatusOK, meta.AccountEmail, "", "", meta.Switched, meta.Attempts)
			d.CallLog.Record(calllog.RecordInput{
				CallID: callID, Endpoint: "/v1/search", Method: http.MethodPost,
				Model: "gpt-5.5", CallType: "search", Status: "success", HTTPStatus: http.StatusOK,
				DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID,
				AccountID: meta.AccountID, AccountEmail: meta.AccountEmail,
				RequestSummary: body.Prompt, ConversationID: meta.ConversationID,
				ImageURLs: meta.ImageURLs,
				TimingsMs: map[string]int{"upstream_ms": int(durMs)},
			})
			httpx.WriteJSON(w, http.StatusOK, out)
		})

		// OpenAI-compatible Images Generations & Edits (JSON + SSE stream=true)
		imageEndpointHandler := func(mode, endpoint string) http.HandlerFunc {
			eventPrefix := "image_generation"
			if mode == "edit" {
				eventPrefix = "image_edit"
			}
			return func(w http.ResponseWriter, r *http.Request) {
				id := httpx.IdentityFromContext(r.Context())
				pCfg := d.Settings.Get().ProxyRuntime
				req, err := parseImageEditInput(r, d.imageSourceDeps(id), pCfg.ResourceProxyURL, pCfg.SkipSSLVerify)
				if err != nil || strings.TrimSpace(req.Prompt) == "" {
					msg := "prompt 不能为空"
					if err != nil {
						msg = err.Error()
					}
					httpx.WriteError(w, http.StatusBadRequest, msg)
					return
				}
				req.OwnerID = id.ID
				applyIdentityAccess(&req, id)
				req.Mode = mode
				if req.ResponseFormat == "" {
					req.ResponseFormat = "b64_json"
				}

				callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
				start := time.Now()
				d.Monitor.StartCall(callID, endpoint, req.Model, "image")
				res, err := d.ImageTask.GenerateSync(r.Context(), req)
				durMs := time.Since(start).Milliseconds()

				if err != nil {
					d.Monitor.FinishCallWithTimings(callID, "failed", http.StatusBadGateway, res.AccountEmail, "image_failed", err.Error(), res.Switched, res.Attempts, res.TimingsMs)
					d.CallLog.Record(calllog.RecordInput{
						CallID: callID, Endpoint: endpoint, Method: http.MethodPost,
						Model: req.Model, CallType: "image", Status: "failed", HTTPStatus: http.StatusBadGateway,
						DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID,
						AccountID: res.AccountID, AccountEmail: res.AccountEmail,
						AccountSwitched: res.Switched, AttemptCount: res.Attempts,
						ErrorCode: "image_failed", ErrorMessage: err.Error(),
						RequestSummary: req.Prompt, Attempts: res.AttemptLogs, TimingsMs: res.TimingsMs,
					})
					if req.Stream {
						_ = imageErrorStatus(w, err) // sets Retry-After when cooling
						writeImageSSEError(w, eventPrefix+".failed", err.Error())
						return
					}
					writeImageError(w, err)
					return
				}

				dataArr := make([]map[string]any, 0, len(res.Assets))
				var imgURLs []string
				for _, a := range res.Assets {
					item := map[string]any{"revised_prompt": a.RevisedPrompt}
					if req.ResponseFormat == "url" {
						item["url"] = a.URL
					} else {
						item["b64_json"] = a.B64JSON
					}
					if a.MimeType == "image/svg+xml" {
						item["mime_type"] = "image/svg+xml"
					}
					if a.Width != nil {
						item["width"] = *a.Width
					}
					if a.Height != nil {
						item["height"] = *a.Height
					}
					dataArr = append(dataArr, item)
					if a.URL != "" {
						imgURLs = append(imgURLs, a.URL)
					}
				}
				callStatus := "success"
				if len(dataArr) == 0 && res.TextReview != "" {
					callStatus = "text_review"
				}
				inputTextTokens := tokenizer.CountText(req.Prompt)
				inputImageTokens := tokenizer.CountImageBytesInputTokens(req.ReferenceImgs)
				outputImageTokens := 0
				fbW, fbH := tokenizer.ParseImageSize(req.Size)
				for _, a := range res.Assets {
					w, h := fbW, fbH
					if a.Width != nil && *a.Width > 0 && a.Height != nil && *a.Height > 0 {
						w, h = *a.Width, *a.Height
					}
					outputImageTokens += tokenizer.CountGeneratedImageTokens(w, h, req.Quality)
				}
				usageObj := tokenizer.ImageUsage(inputTextTokens, inputImageTokens, outputImageTokens)

				d.Monitor.FinishCallWithTimings(callID, callStatus, http.StatusOK, res.AccountEmail, "", "", res.Switched, res.Attempts, res.TimingsMs)
				d.CallLog.Record(calllog.RecordInput{
					CallID: callID, Endpoint: endpoint, Method: http.MethodPost,
					Model: req.Model, CallType: "image", Status: callStatus, HTTPStatus: http.StatusOK,
					DurationMs: durMs, CallerName: id.Name, CallerKeyID: id.ID,
					AccountID: res.AccountID, AccountEmail: res.AccountEmail,
					AccountSwitched: res.Switched, AttemptCount: res.Attempts,
					PromptTokens: inputTextTokens + inputImageTokens, CompletionTokens: outputImageTokens,
					RequestSummary: req.Prompt, ConversationID: res.ConversationID,
					ImageURLs: imgURLs, Attempts: res.AttemptLogs, TimingsMs: res.TimingsMs,
				})

				if req.Stream {
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					w.Header().Set("Cache-Control", "no-cache")
					w.WriteHeader(http.StatusOK)
					flusher, _ := w.(http.Flusher)
					for _, a := range res.Assets {
						evPayload := map[string]any{
							"type":       eventPrefix + ".completed",
							"created_at": time.Now().Unix(),
							"b64_json":   a.B64JSON,
							"url":        a.URL,
							"usage":      usageObj,
						}
						raw, _ := json.Marshal(evPayload)
						_, _ = fmt.Fprintf(w, "event: %s.completed\ndata: %s\n\n", eventPrefix, raw)
						if flusher != nil {
							flusher.Flush()
						}
					}
					return
				}

				respBody := map[string]any{
					"created": time.Now().Unix(),
					"data":    dataArr,
					"usage":   usageObj,
				}
				if len(dataArr) == 0 && res.TextReview != "" {
					respBody["message"] = res.TextReview
				}
				httpx.WriteJSON(w, http.StatusOK, respBody)
			}
		}
		r.Post("/v1/images/generations", imageEndpointHandler("generate", "/v1/images/generations"))
		r.Post("/v1/images/edits", imageEndpointHandler("edit", "/v1/images/edits"))

		// Editable file tasks (PPT / PSD)
		r.Get("/v1/editable-file-tasks", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			q := r.URL.Query()
			limit, _ := strconv.Atoi(q.Get("limit"))
			var ids []string
			if raw := strings.TrimSpace(q.Get("ids")); raw != "" {
				for _, p := range strings.Split(raw, ",") {
					if t := strings.TrimSpace(p); t != "" {
						ids = append(ids, t)
					}
				}
			}
			items, missing := d.EditableFile.ListTasks(id.ID, ids, limit)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "missing_ids": missing})
		})
		createEditableHandler := func(fixedKind string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				id := httpx.IdentityFromContext(r.Context())
				var body struct {
					Prompt       string   `json:"prompt"`
					Kind         string   `json:"kind"`
					Base64Images []string `json:"base64_images"`
					ClientTaskID string   `json:"client_task_id"`
				}
				if err := httpx.DecodeJSON(r, &body, 50<<20); err != nil {
					httpx.WriteError(w, http.StatusBadRequest, "无效请求体")
					return
				}
				kind := fixedKind
				if kind == "" {
					kind = body.Kind
					if kind == "" {
						kind = "ppt"
					}
				}
				for i, src := range body.Base64Images {
					expanded, expErr := expandUploadSourceString(src, d.imageSourceDeps(id))
					if expErr != nil {
						httpx.WriteError(w, http.StatusBadRequest, expErr.Error())
						return
					}
					body.Base64Images[i] = expanded
				}
				task, err := d.EditableFile.CreateTask(id.ID, kind, body.Prompt, body.ClientTaskID, body.Base64Images)
				if err != nil {
					httpx.WriteError(w, http.StatusBadRequest, err.Error())
					return
				}
				httpx.WriteJSON(w, http.StatusOK, task)
			}
		}
		r.Post("/v1/editable-file-tasks", createEditableHandler(""))
		r.Post("/v1/ppt/generations", createEditableHandler("ppt"))
		r.Post("/v1/psd/generations", createEditableHandler("psd"))
		r.Delete("/v1/editable-file-tasks/{task_id}", func(w http.ResponseWriter, r *http.Request) {
			id := httpx.IdentityFromContext(r.Context())
			tid := chi.URLParam(r, "task_id")
			if err := d.EditableFile.DeleteTask(id.ID, tid); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, editablefile.ErrNotFound) {
					status = http.StatusNotFound
				} else if errors.Is(err, editablefile.ErrConflict) {
					status = http.StatusConflict
				}
				httpx.WriteError(w, status, err.Error())
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"task_id": tid, "deleted": true})
		})
	})
}

func handleImageChatCompletion(
	w http.ResponseWriter,
	r *http.Request,
	d Dependencies,
	identity *auth.Identity,
	model string,
	messages []map[string]any,
	promptFallback string,
	n int,
	stream bool,
	outputFormat string,
	frameCount, frameDurationMs int,
) {
	prompt := strings.TrimSpace(promptFallback)
	var refImgs [][]byte
	var refImgRefs []string
	pCfg := d.Settings.Get().ProxyRuntime
	for i := len(messages) - 1; i >= 0; i-- {
		if role, _ := messages[i]["role"].(string); role == "user" {
			if prompt == "" {
				if txt := strings.TrimSpace(tokenizer.ExtractTextFromContent(messages[i]["content"])); txt != "" {
					prompt = txt
				}
			}
			// Extract multimodal image inputs from user message parts
			if parts, ok := messages[i]["content"].([]any); ok {
				for _, part := range parts {
					pm, ok := part.(map[string]any)
					if !ok {
						continue
					}
					typ, _ := pm["type"].(string)
					if typ == "image_url" || typ == "input_image" || typ == "image" {
						if srcs, err := extractImageSourceStrings(pm); err == nil {
							for _, src := range srcs {
								if len(refImgs) >= maxImageInputs {
									break
								}
								if imgBytes, ref, rErr := resolveImageSourceStringRef(r.Context(), src, d.imageSourceDeps(identity), pCfg.ResourceProxyURL, pCfg.SkipSSLVerify); rErr == nil && len(imgBytes) > 0 {
									refImgs = append(refImgs, imgBytes)
									refImgRefs = append(refImgRefs, ref)
								}
							}
						}
					}
				}
			}
			if prompt != "" && len(refImgs) > 0 {
				break
			}
		}
	}
	if prompt == "" {
		httpx.WriteError(w, http.StatusBadRequest, "prompt 不能为空")
		return
	}
	if n < 1 {
		n = 1
	}
	mode := "generate"
	if len(refImgs) > 0 {
		mode = "edit"
	}

	callerID, callerName := identity.ID, identity.Name
	callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	start := time.Now()
	d.Monitor.StartCall(callID, "/v1/chat/completions", model, "image_chat")
	genReq := imagetask.GenerateRequest{
		OwnerID:          callerID,
		Mode:             mode,
		Prompt:           prompt,
		Model:            model,
		N:                n,
		OutputFormat:     outputFormat,
		FrameCount:       frameCount,
		FrameDurationMs:  frameDurationMs,
		ResponseFormat:   "b64_json",
		ReferenceImgs:    refImgs,
		ReferenceImgRefs: refImgRefs,
	}
	applyIdentityAccess(&genReq, identity)
	res, err := d.ImageTask.GenerateSync(r.Context(), genReq)
	durMs := time.Since(start).Milliseconds()

	if err != nil {
		d.Monitor.FinishCallWithTimings(callID, "failed", http.StatusBadGateway, res.AccountEmail, "image_chat_failed", err.Error(), res.Switched, res.Attempts, res.TimingsMs)
		d.CallLog.Record(calllog.RecordInput{
			CallID: callID, Endpoint: "/v1/chat/completions", Method: http.MethodPost,
			Model: model, CallType: "image_chat", Status: "failed", HTTPStatus: http.StatusBadGateway,
			DurationMs: durMs, CallerName: callerName, CallerKeyID: callerID,
			AccountEmail: res.AccountEmail, AccountSwitched: res.Switched, AttemptCount: res.Attempts,
			ErrorMessage: err.Error(), RequestSummary: prompt, Attempts: res.AttemptLogs, TimingsMs: res.TimingsMs,
		})
		writeImageError(w, err)
		return
	}

	var mdParts []string
	var imgURLs []string
	for idx, a := range res.Assets {
		if a.B64JSON != "" {
			mimeType := strings.TrimSpace(a.MimeType)
			if mimeType == "" {
				mimeType = "image/png"
			}
			mdParts = append(mdParts, fmt.Sprintf("![image_%d](data:%s;base64,%s)", idx+1, mimeType, a.B64JSON))
			if a.URL != "" {
				imgURLs = append(imgURLs, a.URL)
			}
			continue
		}
		if a.URL != "" {
			mdParts = append(mdParts, fmt.Sprintf("![image_%d](%s)", idx+1, a.URL))
			imgURLs = append(imgURLs, a.URL)
		}
	}
	content := strings.Join(mdParts, "\n\n")
	callStatus := "success"
	if content == "" && res.TextReview != "" {
		content = res.TextReview
		callStatus = "text_review"
	}

	inTextTokens := tokenizer.CountText(prompt)
	inImgTokens := tokenizer.CountImageBytesInputTokens(refImgs)
	outImgTokens := 0
	for _, a := range res.Assets {
		w, h := 1024, 1024
		if a.Width != nil && *a.Width > 0 && a.Height != nil && *a.Height > 0 {
			w, h = *a.Width, *a.Height
		}
		outImgTokens += tokenizer.CountGeneratedImageTokens(w, h, "auto")
	}
	chatUsage := tokenizer.ChatUsageFromImageUsage(tokenizer.ImageUsage(inTextTokens, inImgTokens, outImgTokens))

	d.Monitor.FinishCallWithTimings(callID, callStatus, http.StatusOK, res.AccountEmail, "", "", res.Switched, res.Attempts, res.TimingsMs)
	d.CallLog.Record(calllog.RecordInput{
		CallID: callID, Endpoint: "/v1/chat/completions", Method: http.MethodPost,
		Model: model, CallType: "image_chat", Status: callStatus, HTTPStatus: http.StatusOK,
		DurationMs: durMs, CallerName: callerName, CallerKeyID: callerID,
		AccountID: res.AccountID, AccountEmail: res.AccountEmail,
		AccountSwitched: res.Switched, AttemptCount: res.Attempts,
		PromptTokens: inTextTokens + inImgTokens, CompletionTokens: outImgTokens,
		RequestSummary: prompt, ResponseSummary: content, ConversationID: res.ConversationID,
		ImageURLs: imgURLs, Attempts: res.AttemptLogs, TimingsMs: res.TimingsMs,
	})

	cmplID := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	created := time.Now().Unix()

	if stream {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		chunks := []map[string]any{
			{"id": cmplID, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": content}, "finish_reason": nil}}},
			{"id": cmplID, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
		}
		for _, ch := range chunks {
			raw, _ := json.Marshal(ch)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id": cmplID, "object": "chat.completion", "created": created, "model": model,
		"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   chatUsage,
	})
}

func writeImageSSEError(w http.ResponseWriter, eventName, errMsg string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	raw, _ := json.Marshal(map[string]any{"type": eventName, "error": map[string]any{"message": errMsg}})
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, raw)
}
