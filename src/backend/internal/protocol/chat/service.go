package chat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/protocol/cache"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/protocol/tokenizer"
	"chatgpt2api/internal/upstream/chatgpt"
)

// ImageGeneratorFunc bridges /v1/responses image_generation tool calls to imagetask.Service without circular imports.
type ImageGeneratorFunc func(ctx context.Context, model, prompt string) (b64 string, url string, err error)

// ConversationImageSaverFunc persists images returned inline by an upstream conversation turn.
type ConversationImageSaverFunc func(ctx context.Context, acc database.UpstreamAccount, proxyURL string, fileIDs []string, prompt string) (urls []string, err error)

type Service struct {
	settingsSvc *settings.Service
	accountSvc  *account.Service
	catalogSvc  *catalog.Service
	filterSvc   *filter.Service
	upstream    *chatgpt.Client
	cache       *cache.CompletionCache
	imageGen    ImageGeneratorFunc
	imageSaver  ConversationImageSaverFunc
}

func NewService(
	settingsSvc *settings.Service,
	accountSvc *account.Service,
	catalogSvc *catalog.Service,
	filterSvc *filter.Service,
	upstream *chatgpt.Client,
) *Service {
	return &Service{
		settingsSvc: settingsSvc,
		accountSvc:  accountSvc,
		catalogSvc:  catalogSvc,
		filterSvc:   filterSvc,
		upstream:    upstream,
		cache:       cache.NewCompletionCache(),
	}
}

func (s *Service) SetImageGenerator(fn ImageGeneratorFunc) {
	s.imageGen = fn
}

func (s *Service) SetConversationImageSaver(fn ConversationImageSaverFunc) {
	s.imageSaver = fn
}

type ExecutionMeta struct {
	AccountID        uint64
	AccountEmail     string
	ConversationID   string
	PromptTokens     int
	CompletionTokens int
	Attempts         int
	Switched         bool
	ImageURLs        []string
}

func (s *Service) NormalizeMessages(rawMessages []map[string]any, systemText string) ([]chatgpt.ConversationMessage, [][]byte) {
	cfg := s.settingsSvc.Get()
	var msgs []chatgpt.ConversationMessage
	var images [][]byte

	if sp := strings.TrimSpace(cfg.GlobalSystemPrompt); sp != "" {
		msgs = append(msgs, chatgpt.ConversationMessage{Role: "system", Content: sp})
	}
	if sp := strings.TrimSpace(systemText); sp != "" {
		msgs = append(msgs, chatgpt.ConversationMessage{Role: "system", Content: sp})
	}
	for _, m := range rawMessages {
		role, _ := m["role"].(string)
		if role == "" {
			role = "user"
		}
		if cfg.ChatCompletionCache.DropAssistantHistory && role == "assistant" {
			continue
		}
		text, imgs := extractContentAndImages(m["content"])
		images = append(images, imgs...)
		if strings.TrimSpace(text) == "" && len(imgs) == 0 {
			continue
		}
		if cfg.ChatCompletionCache.DropAdjacentDuplicates && len(msgs) > 0 {
			last := msgs[len(msgs)-1]
			if last.Role == role && last.Content == text {
				continue
			}
		}
		msgs = append(msgs, chatgpt.ConversationMessage{Role: role, Content: text})
	}
	return msgs, images
}

func extractContentAndImages(content any) (string, [][]byte) {
	switch v := content.(type) {
	case string:
		return v, nil
	case []any:
		var parts []string
		var imgs [][]byte
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text", "input_text":
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			case "image_url", "input_image":
				var rawURL string
				if uStr, ok := m["image_url"].(string); ok {
					rawURL = uStr
				} else if uMap, ok := m["image_url"].(map[string]any); ok {
					rawURL, _ = uMap["url"].(string)
				}
				if b := decodeDataURL(rawURL); len(b) > 0 {
					imgs = append(imgs, b)
				}
			case "image":
				// Anthropic base64 image block: {type:"image", source:{type:"base64", data:"..."}}
				if src, ok := m["source"].(map[string]any); ok {
					if dataStr, ok := src["data"].(string); ok && dataStr != "" {
						if b, err := base64.StdEncoding.DecodeString(dataStr); err == nil && len(b) > 0 {
							imgs = append(imgs, b)
						}
					}
				}
			default:
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n"), imgs
	default:
		return "", nil
	}
}

func decodeDataURL(raw string) []byte {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(s), "data:") {
		return nil
	}
	idx := strings.IndexByte(s, ',')
	if idx < 0 {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(s[idx+1:])
	if err != nil {
		return nil
	}
	return b
}

// NormalizeThinkingEffort maps OpenAI/Anthropic reasoning effort fields to ChatGPT upstream values.
func NormalizeThinkingEffort(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "none":
		return ""
	case "low", "medium", "high":
		return strings.ToLower(strings.TrimSpace(value))
	case "xhigh", "extended":
		return "extended"
	default:
		return ""
	}
}

// ThinkingEffortFromMap extracts thinking_effort, reasoning_effort, or reasoning.effort from a request map.
func ThinkingEffortFromMap(body map[string]any) string {
	if body == nil {
		return ""
	}
	if v, ok := body["thinking_effort"].(string); ok {
		return NormalizeThinkingEffort(v)
	}
	if v, ok := body["reasoning_effort"].(string); ok {
		return NormalizeThinkingEffort(v)
	}
	if r, ok := body["reasoning"].(map[string]any); ok {
		if eff, ok := r["effort"].(string); ok {
			return NormalizeThinkingEffort(eff)
		}
	}
	if th, ok := body["thinking"].(map[string]any); ok {
		if typ, _ := th["type"].(string); strings.EqualFold(typ, "enabled") {
			return "medium"
		}
	}
	return ""
}

func (s *Service) ExecuteConversation(
	ctx context.Context,
	model string,
	msgs []chatgpt.ConversationMessage,
	images [][]byte,
	webSearch bool,
	thinkingEffort string,
	onDelta func(string) error,
) (chatgpt.ConversationResult, ExecutionMeta, error) {
	var promptBuilder strings.Builder
	for _, m := range msgs {
		promptBuilder.WriteString(m.Content)
		promptBuilder.WriteByte('\n')
	}
	promptText := promptBuilder.String()
	if err := s.filterSvc.CheckPrompt(ctx, promptText); err != nil {
		return chatgpt.ConversationResult{}, ExecutionMeta{}, err
	}

	if strings.TrimSpace(model) == "" {
		model = s.catalogSvc.GetCatalog().Defaults.ChatModel
	}

	exclude := map[uint64]struct{}{}
	maxAttempts := 3
	var lastErr error
	var meta ExecutionMeta
	meta.PromptTokens = tokenizer.CountText(promptText)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		meta.Attempts = attempt
		if attempt > 1 {
			meta.Switched = true
		}
		acc, err := s.accountSvc.SelectAccount(false, exclude)
		if err != nil {
			if lastErr != nil {
				return chatgpt.ConversationResult{}, meta, lastErr
			}
			return chatgpt.ConversationResult{}, meta, err
		}
		exclude[acc.ID] = struct{}{}
		meta.AccountID = acc.ID
		meta.AccountEmail = acc.Email

		// One account may be retried once after an inline 401 token refresh;
		// that retry does not consume another account attempt.
		refreshed := false
		succeeded := false
		var res chatgpt.ConversationResult
		var proxyURL string
		for {
			proxyURL = s.accountSvc.ResolveProxyForAccount(acc)
			var refs []chatgpt.UploadedFile
			for idx, imgBytes := range images {
				if up, uErr := s.upstream.UploadImage(ctx, acc, proxyURL, imgBytes, fmt.Sprintf("img_%d.png", idx+1)); uErr == nil {
					refs = append(refs, up)
				}
			}

			deltaEmitted := false
			var streamErr error
			res, streamErr = s.upstream.StreamConversation(ctx, acc, proxyURL, chatgpt.ConversationRequest{
				Model:           model,
				Messages:        msgs,
				HistoryDisabled: true,
				WebSearch:       webSearch,
				ThinkingEffort:  NormalizeThinkingEffort(thinkingEffort),
				References:      refs,
			}, func(delta string) error {
				deltaEmitted = true
				if onDelta == nil {
					return nil
				}
				return onDelta(delta)
			})
			if streamErr == nil {
				succeeded = true
				break
			}
			err = streamErr
			lastErr = err
			var upErr *chatgpt.UpstreamError
			if !errors.As(err, &upErr) {
				s.accountSvc.RecordOutcome(acc.ID, false, false, false, err.Error())
				return chatgpt.ConversationResult{}, meta, err
			}
			if upErr.AuthInvalid && !refreshed && res.ConversationID == "" && !deltaEmitted {
				refreshedAcc, authFailed, refreshErr := s.accountSvc.RefreshAfter401(ctx, acc)
				if refreshErr == nil {
					acc = refreshedAcc
					refreshed = true
					continue
				}
				if authFailed {
					s.accountSvc.RecordOutcome(acc.ID, false, false, true, upErr.Message)
				} else {
					// Transient refresh failure: fail over without marking
					// the account abnormal.
					s.accountSvc.RecordOutcome(acc.ID, false, false, false,
						fmt.Sprintf("401 后刷新 Access Token 失败：%v", refreshErr))
				}
				break
			}
			s.accountSvc.RecordOutcome(acc.ID, false, upErr.RateLimited, upErr.AuthInvalid, upErr.Message)
			if upErr.RateLimited || upErr.AuthInvalid {
				break
			}
			return chatgpt.ConversationResult{}, meta, err
		}
		if !succeeded {
			// The inner loop broke out on a failover-worthy failure
			// (rate-limited, auth-invalid, or refresh failure).
			if attempt == maxAttempts {
				return chatgpt.ConversationResult{}, meta, lastErr
			}
			continue
		}
		lastErr = nil
		s.accountSvc.RecordOutcome(acc.ID, true, false, false, "")
		meta.ConversationID = res.ConversationID
		if len(res.ImageFileIDs) > 0 && s.imageSaver != nil {
			prompt := lastUserPrompt(msgs)
			savedURLs, saveErr := s.imageSaver(ctx, acc, proxyURL, res.ImageFileIDs, prompt)
			if saveErr != nil && len(savedURLs) == 0 {
				return res, meta, saveErr
			}
			if markdown := formatChatImagesMarkdown(savedURLs); markdown != "" {
				meta.ImageURLs = savedURLs
				delta := markdown
				if strings.TrimSpace(res.Text) != "" {
					delta = "\n\n" + markdown
					res.Text = strings.TrimRight(res.Text, "\n") + "\n\n" + markdown
				} else {
					res.Text = markdown
				}
				if onDelta != nil {
					if cbErr := onDelta(delta); cbErr != nil {
						return res, meta, cbErr
					}
				}
			}
		}
		meta.CompletionTokens = tokenizer.CountText(res.Text)
		return res, meta, nil
	}
	return chatgpt.ConversationResult{}, meta, lastErr
}

func lastUserPrompt(msgs []chatgpt.ConversationMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	if len(msgs) > 0 {
		return msgs[len(msgs)-1].Content
	}
	return ""
}

func formatChatImagesMarkdown(urls []string) string {
	parts := make([]string, 0, len(urls))
	for _, raw := range urls {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("![image_%d](%s)", len(parts)+1, u))
	}
	return strings.Join(parts, "\n\n")
}

type cachedChatResult struct {
	Payload map[string]any
	Text    string
	Meta    ExecutionMeta
}

// HandleChatCompletions serves POST /v1/chat/completions with full TTL cache, in-flight deduplication, and stream cache replay.
func (s *Service) HandleChatCompletions(
	ctx context.Context,
	w http.ResponseWriter,
	model string,
	rawMessages []map[string]any,
	promptFallback string,
	stream bool,
	webSearch bool,
	thinkingEffort ...string,
) (ExecutionMeta, int, error) {
	effort := ""
	if len(thinkingEffort) > 0 {
		effort = NormalizeThinkingEffort(thinkingEffort[0])
	}
	if len(rawMessages) == 0 && strings.TrimSpace(promptFallback) != "" {
		rawMessages = []map[string]any{{"role": "user", "content": promptFallback}}
	}
	if strings.TrimSpace(model) == "" {
		model = s.catalogSvc.GetCatalog().Defaults.ChatModel
	}
	msgs, imgs := s.NormalizeMessages(rawMessages, "")
	if len(msgs) == 0 && len(imgs) == 0 {
		return ExecutionMeta{}, http.StatusBadRequest, errors.New("messages must not be empty")
	}

	cfg := s.settingsSvc.Get()
	cacheKey := cache.MakeKey(model, msgs, struct {
		WS     bool
		Imgs   int
		Effort string
	}{webSearch, len(imgs), effort})

	// Serve from cache (both non-stream and stream replay when stream_cache is enabled)
	if cfg.ChatCompletionCache.Enabled && len(imgs) == 0 {
		if cached, ok := s.cache.Get(cacheKey); ok {
			if cr, ok := cached.(cachedChatResult); ok {
				if !stream {
					writeJSON(w, http.StatusOK, cr.Payload)
					return cr.Meta, http.StatusOK, nil
				}
				if cfg.ChatCompletionCache.StreamCache {
					replayChatSSE(w, model, cr.Text)
					return cr.Meta, http.StatusOK, nil
				}
			}
		}
	}

	completionID := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	created := time.Now().Unix()

	if !stream {
		runNonStream := func() (any, error) {
			res, meta, err := s.ExecuteConversation(ctx, model, msgs, imgs, webSearch, effort, nil)
			if err != nil {
				return cachedChatResult{Meta: meta}, err
			}
			msgObj := map[string]any{
				"role":    "assistant",
				"content": res.Text,
			}
			if len(res.Citations) > 0 {
				anns := make([]map[string]any, 0, len(res.Citations))
				for _, c := range res.Citations {
					anns = append(anns, map[string]any{
						"type": "url_citation",
						"url_citation": map[string]any{
							"start_index": 0,
							"end_index":   0,
							"url":         c.URL,
							"title":       c.Title,
						},
					})
				}
				msgObj["annotations"] = anns
			}
			payload := map[string]any{
				"id":      completionID,
				"object":  "chat.completion",
				"created": created,
				"model":   model,
				"choices": []map[string]any{
					{
						"index":         0,
						"message":       msgObj,
						"finish_reason": "stop",
					},
				},
				"usage": map[string]any{
					"prompt_tokens":     meta.PromptTokens,
					"completion_tokens": meta.CompletionTokens,
					"total_tokens":      meta.PromptTokens + meta.CompletionTokens,
					"prompt_tokens_details": map[string]int{
						"text_tokens":   meta.PromptTokens,
						"image_tokens":  0,
						"cached_tokens": 0,
					},
					"completion_tokens_details": map[string]int{
						"text_tokens":      meta.CompletionTokens,
						"image_tokens":     0,
						"reasoning_tokens": 0,
					},
				},
			}
			cr := cachedChatResult{Payload: payload, Text: res.Text, Meta: meta}
			if cfg.ChatCompletionCache.Enabled && len(imgs) == 0 && len(meta.ImageURLs) == 0 {
				s.cache.Set(cacheKey, cr, time.Duration(cfg.ChatCompletionCache.TTLSeconds)*time.Second, cfg.ChatCompletionCache.MaxEntries)
			}
			return cr, nil
		}

		var rawRes any
		var err error
		if cfg.ChatCompletionCache.Enabled && cfg.ChatCompletionCache.DedupeInflight && len(imgs) == 0 {
			rawRes, err = s.cache.Do(cacheKey, runNonStream)
		} else {
			rawRes, err = runNonStream()
		}
		cr, _ := rawRes.(cachedChatResult)
		if err != nil {
			return cr.Meta, httpStatusFromErr(err), err
		}
		writeJSON(w, http.StatusOK, cr.Payload)
		return cr.Meta, http.StatusOK, nil
	}

	// Streaming SSE
	flusher, _ := w.(http.Flusher)
	headersWritten := false
	startSSE := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		writeSSEData(w, flusher, map[string]any{
			"id": completionID, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}},
		})
	}

	res, meta, err := s.ExecuteConversation(ctx, model, msgs, imgs, webSearch, effort, func(delta string) error {
		startSSE()
		writeSSEData(w, flusher, map[string]any{
			"id": completionID, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": delta}, "finish_reason": nil}},
		})
		return nil
	})
	if err != nil {
		if !headersWritten {
			return meta, httpStatusFromErr(err), err
		}
		writeSSEData(w, flusher, map[string]any{"error": map[string]any{"message": err.Error(), "type": "upstream_error"}})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return meta, http.StatusOK, err
	}
	startSSE()
	writeSSEData(w, flusher, map[string]any{
		"id": completionID, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}

	if cfg.ChatCompletionCache.Enabled && cfg.ChatCompletionCache.StreamCache && len(imgs) == 0 && len(meta.ImageURLs) == 0 && res.Text != "" {
		s.cache.Set(cacheKey, cachedChatResult{
			Text: res.Text,
			Meta: meta,
			Payload: map[string]any{
				"id": completionID, "object": "chat.completion", "created": created, "model": model,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": res.Text}, "finish_reason": "stop"}},
			},
		}, time.Duration(cfg.ChatCompletionCache.TTLSeconds)*time.Second, cfg.ChatCompletionCache.MaxEntries)
	}
	return meta, http.StatusOK, nil
}

func replayChatSSE(w http.ResponseWriter, model, text string) {
	id := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	created := time.Now().Unix()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	writeSSEData(w, flusher, map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": nil}},
	})
	writeSSEData(w, flusher, map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// HandleResponses serves POST /v1/responses including web_search_call and image_generation_call output items.
func (s *Service) HandleResponses(ctx context.Context, w http.ResponseWriter, body map[string]any) (ExecutionMeta, int, error) {
	model, _ := body["model"].(string)
	if strings.TrimSpace(model) == "" {
		model = s.catalogSvc.GetCatalog().Defaults.ChatModel
	}
	instructions, _ := body["instructions"].(string)
	stream, _ := body["stream"].(bool)
	effort := ThinkingEffortFromMap(body)

	wantWebSearch := false
	wantImageGen := s.catalogSvc.IsImageModel(model)
	if tools, ok := body["tools"].([]any); ok {
		for _, t := range tools {
			if tm, ok := t.(map[string]any); ok {
				typ, _ := tm["type"].(string)
				if strings.Contains(typ, "search") {
					wantWebSearch = true
				}
				if typ == "image_generation" {
					wantImageGen = true
				}
			}
		}
	}

	var rawMsgs []map[string]any
	switch inp := body["input"].(type) {
	case string:
		rawMsgs = []map[string]any{{"role": "user", "content": inp}}
	case []any:
		for _, item := range inp {
			if m, ok := item.(map[string]any); ok {
				rawMsgs = append(rawMsgs, m)
			}
		}
	}
	msgs, imgs := s.NormalizeMessages(rawMsgs, instructions)
	if len(msgs) == 0 && len(imgs) == 0 {
		return ExecutionMeta{}, http.StatusBadRequest, errors.New("input must not be empty")
	}

	respID := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	created := time.Now().Unix()

	// Image generation tool path for /v1/responses
	if wantImageGen && s.imageGen != nil {
		prompt := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				prompt = msgs[i].Content
				break
			}
		}
		b64, imgURL, err := s.imageGen(ctx, model, prompt)
		if err != nil {
			return ExecutionMeta{}, httpStatusFromErr(err), err
		}
		callOut := map[string]any{
			"id":     "ig_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
			"type":   "image_generation_call",
			"status": "completed",
			"result": b64,
		}
		if b64 == "" && imgURL != "" {
			callOut["result"] = imgURL
		}
		fullResp := map[string]any{
			"id": respID, "object": "response", "created_at": created, "status": "completed",
			"error": nil, "incomplete_details": nil, "model": model,
			"output": []map[string]any{callOut}, "parallel_tool_calls": false,
		}
		if stream {
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			writeSSEEvent(w, flusher, "response.created", map[string]any{"type": "response.created", "response": fullResp})
			writeSSEEvent(w, flusher, "response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": callOut})
			writeSSEEvent(w, flusher, "response.completed", map[string]any{"type": "response.completed", "response": fullResp})
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return ExecutionMeta{}, http.StatusOK, nil
		}
		writeJSON(w, http.StatusOK, fullResp)
		return ExecutionMeta{}, http.StatusOK, nil
	}

	if !stream {
		res, meta, err := s.ExecuteConversation(ctx, model, msgs, imgs, wantWebSearch, effort, nil)
		if err != nil {
			return meta, httpStatusFromErr(err), err
		}
		output := []map[string]any{}
		if wantWebSearch {
			output = append(output, map[string]any{
				"id":     "ws_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
				"type":   "web_search_call",
				"status": "completed",
			})
		}
		anns := []map[string]any{}
		for _, c := range res.Citations {
			anns = append(anns, map[string]any{"type": "url_citation", "url": c.URL, "title": c.Title})
		}
		output = append(output, map[string]any{
			"id":     msgID,
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": res.Text, "annotations": anns},
			},
		})
		payload := map[string]any{
			"id":                  respID,
			"object":              "response",
			"created_at":          created,
			"status":              "completed",
			"error":               nil,
			"incomplete_details":  nil,
			"model":               model,
			"output":              output,
			"parallel_tool_calls": false,
			"usage": map[string]any{
				"input_tokens":  meta.PromptTokens,
				"output_tokens": meta.CompletionTokens,
				"total_tokens":  meta.PromptTokens + meta.CompletionTokens,
				"input_tokens_details": map[string]int{
					"text_tokens": meta.PromptTokens, "image_tokens": 0, "cached_tokens": 0,
				},
				"output_tokens_details": map[string]int{
					"text_tokens": meta.CompletionTokens, "image_tokens": 0, "reasoning_tokens": 0,
				},
			},
		}
		writeJSON(w, http.StatusOK, payload)
		return meta, http.StatusOK, nil
	}

	flusher, _ := w.(http.Flusher)
	headersWritten := false
	startSSE := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		writeSSEEvent(w, flusher, "response.created", map[string]any{
			"type":     "response.created",
			"response": map[string]any{"id": respID, "object": "response", "created_at": created, "status": "in_progress", "model": model, "output": []any{}},
		})
		if wantWebSearch {
			wsID := "ws_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			writeSSEEvent(w, flusher, "response.web_search_call.completed", map[string]any{
				"type": "response.web_search_call.completed", "item_id": wsID, "output_index": 0,
			})
		}
		writeSSEEvent(w, flusher, "response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": 0,
			"item": map[string]any{"id": msgID, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}},
		})
	}

	res, meta, err := s.ExecuteConversation(ctx, model, msgs, imgs, wantWebSearch, effort, func(delta string) error {
		startSSE()
		writeSSEEvent(w, flusher, "response.output_text.delta", map[string]any{
			"type": "response.output_text.delta", "item_id": msgID, "output_index": 0, "content_index": 0, "delta": delta,
		})
		return nil
	})
	if err != nil {
		if !headersWritten {
			return meta, httpStatusFromErr(err), err
		}
		return meta, http.StatusOK, err
	}
	startSSE()
	writeSSEEvent(w, flusher, "response.output_text.done", map[string]any{
		"type": "response.output_text.done", "item_id": msgID, "output_index": 0, "content_index": 0, "text": res.Text,
	})
	writeSSEEvent(w, flusher, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id": respID, "object": "response", "created_at": created, "status": "completed", "model": model,
			"output": []map[string]any{{"id": msgID, "type": "message", "status": "completed", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": res.Text, "annotations": []any{}}}}},
		},
	})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return meta, http.StatusOK, nil
}

// HandleAnthropicMessages serves POST /v1/messages with multimodal base64 images and tool_use block support.
func (s *Service) HandleAnthropicMessages(ctx context.Context, w http.ResponseWriter, body map[string]any) (ExecutionMeta, int, error) {
	model, _ := body["model"].(string)
	if strings.TrimSpace(model) == "" {
		model = s.catalogSvc.GetCatalog().Defaults.ChatModel
	}
	stream, _ := body["stream"].(bool)
	sysText := tokenizer.ExtractTextFromContent(body["system"])

	// Inject Anthropic tool schemas into system prompt when tools are supplied
	hasTools := false
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		hasTools = true
		toolsJSON, _ := json.Marshal(tools)
		toolInstr := fmt.Sprintf("Available tools (JSON schema): %s\nIf you call a tool, respond ONLY with JSON: {\"tool_use\":{\"name\":\"<tool_name>\",\"input\":{...}}}.", string(toolsJSON))
		if sysText != "" {
			sysText += "\n\n" + toolInstr
		} else {
			sysText = toolInstr
		}
	}

	var rawMsgs []map[string]any
	if arr, ok := body["messages"].([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				rawMsgs = append(rawMsgs, m)
			}
		}
	}
	msgs, imgs := s.NormalizeMessages(rawMsgs, sysText)
	if len(msgs) == 0 && len(imgs) == 0 {
		return ExecutionMeta{}, http.StatusBadRequest, errors.New("messages must not be empty")
	}

	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	effort := ThinkingEffortFromMap(body)
	if !stream {
		res, meta, err := s.ExecuteConversation(ctx, model, msgs, imgs, false, effort, nil)
		if err != nil {
			return meta, httpStatusFromErr(err), err
		}
		content := []map[string]any{{"type": "text", "text": res.Text}}
		stopReason := "end_turn"
		if hasTools {
			if tu, ok := parseToolUseResponse(res.Text); ok {
				content = []map[string]any{tu}
				stopReason = "tool_use"
			}
		}
		payload := map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       content,
			"stop_reason":   stopReason,
			"stop_sequence": nil,
			"usage": map[string]int{
				"input_tokens":  meta.PromptTokens,
				"output_tokens": meta.CompletionTokens,
			},
		}
		writeJSON(w, http.StatusOK, payload)
		return meta, http.StatusOK, nil
	}

	flusher, _ := w.(http.Flusher)
	headersWritten := false
	startSSE := func(inputTokens int) {
		if headersWritten {
			return
		}
		headersWritten = true
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		writeSSEEvent(w, flusher, "message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": msgID, "type": "message", "role": "assistant", "model": model,
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": map[string]int{"input_tokens": inputTokens, "output_tokens": 0},
			},
		})
		writeSSEEvent(w, flusher, "content_block_start", map[string]any{
			"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""},
		})
	}

	_, meta, err := s.ExecuteConversation(ctx, model, msgs, imgs, false, effort, func(delta string) error {
		startSSE(0)
		writeSSEEvent(w, flusher, "content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": delta},
		})
		return nil
	})
	if err != nil {
		if !headersWritten {
			return meta, httpStatusFromErr(err), err
		}
		writeSSEEvent(w, flusher, "error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": err.Error()}})
		return meta, http.StatusOK, err
	}
	startSSE(meta.PromptTokens)
	writeSSEEvent(w, flusher, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	writeSSEEvent(w, flusher, "message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]int{"output_tokens": meta.CompletionTokens},
	})
	writeSSEEvent(w, flusher, "message_stop", map[string]any{"type": "message_stop"})
	return meta, http.StatusOK, nil
}

func parseToolUseResponse(text string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	var parsed struct {
		ToolUse *struct {
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"tool_use"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed.ToolUse == nil || parsed.ToolUse.Name == "" {
		return nil, false
	}
	inp := parsed.ToolUse.Input
	if inp == nil {
		inp = map[string]any{}
	}
	return map[string]any{
		"type":  "tool_use",
		"id":    "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
		"name":  parsed.ToolUse.Name,
		"input": inp,
	}, true
}

// HandleSearch serves POST /v1/search.
func (s *Service) HandleSearch(ctx context.Context, prompt string) (map[string]any, ExecutionMeta, error) {
	msgs := []chatgpt.ConversationMessage{{Role: "user", Content: prompt}}
	res, meta, err := s.ExecuteConversation(ctx, "gpt-5.5", msgs, nil, true, "", nil)
	if err != nil {
		return nil, meta, err
	}
	sources := res.Citations
	if sources == nil {
		sources = []chatgpt.Citation{}
	}
	return map[string]any{
		"conversation_id":      res.ConversationID,
		"status":               "finished_successfully",
		"answer":               res.Text,
		"sources":              sources,
		"image_groups":         []any{},
		"assistant_message_id": res.AssistantMessageID,
		"create_time":          float64(time.Now().Unix()),
	}, meta, nil
}

// RunAccountTest executes a targeted single-account chat test for POST /api/accounts/{id}/test.
func (s *Service) RunAccountTest(ctx context.Context, acc database.UpstreamAccount, model, prompt string) (string, int64, error) {
	start := time.Now()
	proxyURL := s.accountSvc.ResolveProxyForAccount(acc)
	res, err := s.upstream.StreamConversation(ctx, acc, proxyURL, chatgpt.ConversationRequest{
		Model:           model,
		Messages:        []chatgpt.ConversationMessage{{Role: "user", Content: prompt}},
		HistoryDisabled: true,
	}, nil)
	return res.Text, time.Since(start).Milliseconds(), err
}

func httpStatusFromErr(err error) int {
	if errors.Is(err, filter.ErrContentBlocked) {
		return http.StatusBadRequest
	}
	if errors.Is(err, account.ErrNoAccount) {
		return http.StatusServiceUnavailable
	}
	var upErr *chatgpt.UpstreamError
	if errors.As(err, &upErr) {
		if upErr.PrepareRejected {
			return http.StatusUnprocessableEntity
		}
		if upErr.StatusCode >= 400 {
			return upErr.StatusCode
		}
	}
	return http.StatusBadGateway
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeSSEData(w http.ResponseWriter, f http.Flusher, payload any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	if f != nil {
		f.Flush()
	}
}

func writeSSEEvent(w http.ResponseWriter, f http.Flusher, event string, payload any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	if f != nil {
		f.Flush()
	}
}
