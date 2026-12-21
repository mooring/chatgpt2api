package chatgpt

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/media"
	"chatgpt2api/internal/upstream/tlsclient"
)

const (
	BaseURL        = "https://chatgpt.com/backend-api"
	ClientVersion  = "prod-a194cd50d4416d3c0b47c740f206b12ce60f5887"
	ClientBuildNum = "6708908"
)

var (
	fileServicePtrRe  = regexp.MustCompile(`(?:file-service|sediment)://([A-Za-z0-9_-]+)`)
	realImageFileRe   = regexp.MustCompile(`\bfile_00000000[a-f0-9]{24}\b`)
	citationBlockRe   = regexp.MustCompile(`\x{e200}cite\x{e202}([^\x{e201}]*)\x{e201}`)
	internalBlockRe   = regexp.MustCompile(`\x{e200}[a-zA-Z0-9_]+\x{e202}[^\x{e201}]*\x{e201}`)
	editablePPTPathRe = regexp.MustCompile(`(?i)(?:sandbox:)?(/mnt/data/[^\s"'\)\]]+\.(?:pptx?|zip))`)
	editablePSDPathRe = regexp.MustCompile(`(?i)(?:sandbox:)?(/mnt/data/[^\s"'\)\]]+\.(?:psd|zip))`)
)

type UpstreamError struct {
	StatusCode  int
	Code        string
	Message     string
	RateLimited bool
	AuthInvalid bool
	// PrepareRejected marks a request-body rejection from the conversation
	// prepare step (HTTP 422, or HTTP 400 "Invalid conversation body"). The
	// request itself is invalid, so switching accounts cannot help; callers
	// must stop instead of failing over.
	PrepareRejected bool
	// RetryAfterSecs is the parsed Retry-After response header in seconds
	// (0 when absent or unparsable). It feeds dynamic cooldown scheduling.
	RetryAfterSecs int64
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
}

func parseUpstreamErrorMessage(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return ""
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) == nil {
		for _, key := range []string{"detail", "message"} {
			if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
		if detail, ok := payload["detail"].(map[string]any); ok {
			for _, key := range []string{"message", "error"} {
				if value, ok := detail[key].(string); ok && strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			}
		}
		if errObj, ok := payload["error"].(map[string]any); ok {
			if value, ok := errObj["message"].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
		if value, ok := payload["error"].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return text
}

func newUpstreamError(statusCode int, rawBody []byte) *UpstreamError {
	return newUpstreamErrorWithHeaders(statusCode, rawBody, nil)
}

// parseRetryAfterHeader parses a Retry-After header value (delta-seconds
// or HTTP-date) into seconds from now; 0 when absent/invalid/past.
func parseRetryAfterHeader(v string, now time.Time) int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs > 0 {
			return secs
		}
		return 0
	}
	if t, err := http.ParseTime(v); err == nil {
		if secs := int64(t.Sub(now).Seconds()); secs > 0 {
			return secs
		}
	}
	return 0
}

func newUpstreamErrorWithHeaders(statusCode int, rawBody []byte, header http.Header) *UpstreamError {
	message := parseUpstreamErrorMessage(rawBody)
	if message == "" {
		message = http.StatusText(statusCode)
	}
	retryAfter := int64(0)
	if header != nil {
		retryAfter = parseRetryAfterHeader(header.Get("Retry-After"), time.Now())
	}
	return &UpstreamError{
		RetryAfterSecs: retryAfter,
		StatusCode:     statusCode,
		Code:           fmt.Sprintf("http_%d", statusCode),
		Message:        message,
		RateLimited:    statusCode == http.StatusTooManyRequests || statusCode == http.StatusForbidden,
		AuthInvalid:    statusCode == http.StatusUnauthorized,
		PrepareRejected: statusCode == http.StatusUnprocessableEntity ||
			(statusCode == http.StatusBadRequest &&
				strings.Contains(strings.ToLower(message), "invalid conversation body")),
	}
}

type Citation struct {
	Title      string `json:"title"`
	URL        string `json:"url"`
	Snippet    string `json:"snippet"`
	SourceType string `json:"source_type"`
}

type UploadedFile struct {
	FileID        string
	LibraryFileID string
	FileName      string
	FileSize      int
	MimeType      string
	Width         int
	Height        int
}

type ConversationMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ConversationRequest struct {
	Model           string
	Messages        []ConversationMessage
	HistoryDisabled bool
	WebSearch       bool
	ImageMode       bool
	References      []UploadedFile
	ConversationID  string
	ThinkingEffort  string
}

type ConversationResult struct {
	ConversationID     string
	AssistantMessageID string
	Text               string
	Citations          []Citation
	ImageFileIDs       []string
	FinishReason       string
}

type EditableArtifact struct {
	AttachmentID string
	FileID       string
	Name         string
	MimeType     string
	SandboxPath  string
	MessageID    string
}

type ConversationSnapshot struct {
	ConversationID string
	ImageFileIDs   []string
	AssistantText  string
	Terminal       bool
	Artifacts      []EditableArtifact
}

type Client struct {
	settingsSvc *settings.Service
	baseURL     string
}

func NewClient(settingsSvc *settings.Service) *Client {
	return &Client{
		settingsSvc: settingsSvc,
		baseURL:     BaseURL,
	}
}

func (c *Client) SetBaseURL(u string) {
	c.baseURL = strings.TrimRight(strings.TrimSpace(u), "/")
}

func (c *Client) buildHeaders(acc database.UpstreamAccount, cfg settings.Values) map[string]string {
	ua := cfg.ProxyRuntime.Clearance.UserAgent
	if ua == "" {
		ua = settings.DefaultUserAgent
	}
	h := map[string]string{
		"Authorization":           "Bearer " + strings.TrimSpace(acc.AccessToken),
		"Content-Type":            "application/json",
		"Accept":                  "application/json",
		"Origin":                  "https://chatgpt.com",
		"Referer":                 "https://chatgpt.com/",
		"User-Agent":              ua,
		"OAI-Language":            "zh-CN",
		"OAI-Session-Id":          uuid.NewString(),
		"OAI-Client-Version":      ClientVersion,
		"OAI-Client-Build-Number": ClientBuildNum,
	}
	h["OAI-Device-Id"] = deviceIDFor(acc)
	if acc.WorkspaceID != "" {
		h["ChatGPT-Account-Id"] = acc.WorkspaceID
	}
	if cfg.ProxyRuntime.Clearance.Enabled {
		var cookies []string
		if raw := strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFCookies); raw != "" {
			cookies = append(cookies, raw)
		}
		if cf := strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFClearance); cf != "" {
			cookies = append(cookies, "cf_clearance="+cf)
		}
		if len(cookies) > 0 {
			h["Cookie"] = strings.Join(cookies, "; ")
		}
	}
	return h
}

func deviceIDFor(acc database.UpstreamAccount) string {
	if id := strings.TrimSpace(acc.DeviceID); id != "" {
		return id
	}
	seed := strings.TrimSpace(acc.AccountUID)
	if seed == "" {
		seed = strings.TrimSpace(acc.AccessTokenHash)
	}
	if seed == "" {
		seed = strings.TrimSpace(acc.AccessToken)
	}
	if seed == "" {
		seed = fmt.Sprintf("account-%d", acc.ID)
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("chatgpt2api-account-device:"+seed)).String()
}

func (c *Client) newReqOpts(proxyURL string, timeout time.Duration) tlsclient.Options {
	cfg := c.settingsSvc.Get()
	return tlsclient.Options{
		ProxyURL:      proxyURL,
		SkipSSLVerify: cfg.ProxyRuntime.SkipSSLVerify,
		Timeout:       timeout,
		UserAgent:     cfg.ProxyRuntime.Clearance.UserAgent,
		Impersonate:   true,
	}
}

func shouldResetSession(statusCode int, codes []int) bool {
	for _, code := range codes {
		if code == statusCode {
			return true
		}
	}
	return false
}

func resolveResourceProxy(cfg settings.Values, fallback string) string {
	if u := strings.TrimSpace(cfg.ProxyRuntime.ResourceProxyURL); u != "" {
		return u
	}
	return fallback
}

// SyncAccount implements account.UpstreamOps with full /me, /accounts/check, and /conversation/init quota extraction.
func (c *Client) SyncAccount(ctx context.Context, acc database.UpstreamAccount, proxyURL string) account.UpstreamSyncOutcome {
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 25*time.Second))
	headers := c.buildHeaders(acc, cfg)

	var meResp struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	rMe, err := cli.R().SetContext(ctx).SetHeaders(headers).SetSuccessResult(&meResp).Get(c.baseURL + "/me")
	if err != nil {
		return account.UpstreamSyncOutcome{Error: err.Error()}
	}
	if rMe.StatusCode == http.StatusUnauthorized {
		detail := parseUpstreamErrorMessage(rMe.Bytes())
		if detail == "" {
			detail = "认证失败 HTTP 401"
		}
		return account.UpstreamSyncOutcome{Status: "abnormal", Error: detail}
	}
	if rMe.StatusCode == http.StatusForbidden {
		detail := parseUpstreamErrorMessage(rMe.Bytes())
		if detail == "" {
			detail = "上游访问受限 HTTP 403"
		}
		return account.UpstreamSyncOutcome{Status: "limited", Error: detail}
	}
	if rMe.StatusCode == http.StatusTooManyRequests {
		return account.UpstreamSyncOutcome{Status: "limited", Error: "上游限流 HTTP 429"}
	}
	if rMe.StatusCode >= 400 {
		detail := parseUpstreamErrorMessage(rMe.Bytes())
		if detail == "" {
			detail = fmt.Sprintf("上游同步失败 HTTP %d", rMe.StatusCode)
		}
		return account.UpstreamSyncOutcome{Error: detail}
	}

	plan := acc.PlanType
	accountID := acc.WorkspaceID
	var checkResp map[string]any
	rCheck, err := cli.R().SetContext(ctx).SetHeaders(headers).SetSuccessResult(&checkResp).Get(c.baseURL + "/accounts/check/v4-2023-04-27")
	if err == nil && rCheck.StatusCode == http.StatusOK {
		if accountsObj, ok := checkResp["accounts"].(map[string]any); ok {
			if defObj, ok := accountsObj["default"].(map[string]any); ok {
				if accMeta, ok := defObj["account"].(map[string]any); ok {
					if aid, ok := accMeta["account_id"].(string); ok && aid != "" {
						accountID = aid
					}
				}
				if ent, ok := defObj["entitlement"].(map[string]any); ok {
					if p, ok := ent["subscription_plan"].(string); ok && p != "" {
						plan = strings.TrimPrefix(strings.ToLower(p), "chatgpt")
					}
				}
			}
		}
	}

	// Extract image_gen quota and reset timestamp from /conversation/init
	quotaRemaining := 0
	quotaUnknown := true
	quotaUnlimited := false
	var quotaResetAt *int64

	var initResp map[string]any
	initHeaders := copyMap(headers)
	if accountID != "" {
		initHeaders["ChatGPT-Account-Id"] = accountID
	}
	rInit, initErr := cli.R().SetContext(ctx).SetHeaders(initHeaders).SetBody(map[string]any{}).SetSuccessResult(&initResp).Post(c.baseURL + "/conversation/init")
	if initErr == nil && rInit.StatusCode >= 200 && rInit.StatusCode < 300 {
		if limits, ok := initResp["limits_progress"].([]any); ok {
			for _, item := range limits {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if fname, _ := m["feature_name"].(string); fname == "image_gen" {
					quotaUnknown = false
					if rem, ok := m["remaining"].(float64); ok {
						quotaRemaining = int(rem)
					}
					if resetStr, ok := m["reset_after"].(string); ok && resetStr != "" {
						if t, pErr := time.Parse(time.RFC3339, resetStr); pErr == nil {
							ts := t.Unix()
							quotaResetAt = &ts
						}
					}
					break
				}
			}
		}
	}
	if plan == "pro" {
		quotaUnlimited = true
		quotaUnknown = false
	}

	status := "active"
	if !quotaUnknown && !quotaUnlimited && quotaRemaining <= 0 {
		status = "limited"
	}

	return account.UpstreamSyncOutcome{
		Email:          meResp.Email,
		UserID:         meResp.ID,
		AccountID:      accountID,
		PlanType:       plan,
		QuotaRemaining: quotaRemaining,
		QuotaUnknown:   quotaUnknown,
		QuotaUnlimited: quotaUnlimited,
		QuotaResetAt:   quotaResetAt,
		Status:         status,
	}
}

// ManageMemory implements account.UpstreamOps with post-write read-back verification (verified vs pending vs failed).
func (c *Client) ManageMemory(ctx context.Context, acc database.UpstreamAccount, action string, proxyURL string) account.UpstreamMemoryOutcome {
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 25*time.Second))
	headers := c.buildHeaders(acc, cfg)
	if acc.WorkspaceID != "" {
		headers["ChatGPT-Account-ID"] = acc.WorkspaceID
	}

	readMemoryEnabled := func() (state string, err error) {
		getHeaders := copyMap(headers)
		getHeaders["Oai-Ep-Cache-Bypass"] = "true"
		var payload map[string]any
		resp, reqErr := cli.R().SetContext(ctx).SetHeaders(getHeaders).SetSuccessResult(&payload).Get(c.baseURL + "/settings/user")
		if reqErr != nil {
			return "", reqErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("查询记忆状态失败 HTTP %d", resp.StatusCode)
		}
		val, found, valid := findM3MValue(payload)
		if !found {
			return "unknown", nil
		}
		if !valid {
			return "", errors.New("上游 m3m 字段格式异常")
		}
		if val {
			return "enabled", nil
		}
		return "disabled", nil
	}

	switch action {
	case "clear":
		resp, err := cli.R().SetContext(ctx).SetHeaders(headers).Delete(c.baseURL + "/memories")
		if err != nil {
			return account.UpstreamMemoryOutcome{Error: err.Error()}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return account.UpstreamMemoryOutcome{Error: fmt.Sprintf("清空记忆失败 HTTP %d", resp.StatusCode)}
		}
		// Post-clear read-back verification
		getHeaders := copyMap(headers)
		getHeaders["Oai-Ep-Cache-Bypass"] = "true"
		var memResp struct {
			Memories []any `json:"memories"`
		}
		vResp, vErr := cli.R().SetContext(ctx).SetHeaders(getHeaders).SetSuccessResult(&memResp).Get(c.baseURL + "/memories")
		if vErr != nil || vResp.StatusCode < 200 || vResp.StatusCode >= 300 {
			return account.UpstreamMemoryOutcome{Pending: true}
		}
		if len(memResp.Memories) == 0 {
			return account.UpstreamMemoryOutcome{Confirmed: true}
		}
		return account.UpstreamMemoryOutcome{Pending: true}

	case "enable", "disable":
		wantBool := action == "enable"
		wantState := "disabled"
		if wantBool {
			wantState = "enabled"
		}
		resp, err := cli.R().SetContext(ctx).SetHeaders(headers).
			SetQueryParam("feature", "m3m").
			SetQueryParam("value", fmt.Sprintf("%v", wantBool)).
			Patch(c.baseURL + "/settings/account_user_setting")
		if err != nil {
			return account.UpstreamMemoryOutcome{Error: err.Error()}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return account.UpstreamMemoryOutcome{Error: fmt.Sprintf("更新记忆设置失败 HTTP %d", resp.StatusCode)}
		}
		// Post-write read-back verification
		readBack, rbErr := readMemoryEnabled()
		if rbErr != nil || readBack != wantState {
			return account.UpstreamMemoryOutcome{State: readBack, Pending: true}
		}
		return account.UpstreamMemoryOutcome{State: readBack, Confirmed: true}

	default: // refresh
		state, err := readMemoryEnabled()
		if err != nil {
			return account.UpstreamMemoryOutcome{Error: err.Error()}
		}
		return account.UpstreamMemoryOutcome{State: state, Confirmed: true}
	}
}

// ClearConversations hides all of the account's official-site
// conversations via PATCH /conversations {is_visible:false} and reports
// the upstream status code so callers can drive the 401 refresh retry.
func (c *Client) ClearConversations(ctx context.Context, acc database.UpstreamAccount, proxyURL string) account.UpstreamClearConversationsOutcome {
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 25*time.Second))
	headers := c.buildHeaders(acc, cfg)
	if acc.WorkspaceID != "" {
		headers["ChatGPT-Account-ID"] = acc.WorkspaceID
	}
	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).
		SetBody(map[string]any{"is_visible": false}).
		Patch(c.baseURL + "/conversations")
	if err != nil {
		return account.UpstreamClearConversationsOutcome{Error: err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := parseUpstreamErrorMessage(resp.Bytes())
		msg := fmt.Sprintf("清空官网聊天失败 HTTP %d", resp.StatusCode)
		if detail != "" {
			msg += "：" + detail
		}
		return account.UpstreamClearConversationsOutcome{StatusCode: resp.StatusCode, Error: msg}
	}
	return account.UpstreamClearConversationsOutcome{StatusCode: resp.StatusCode}
}

func findM3MValue(node any) (val bool, found bool, valid bool) {
	m, ok := node.(map[string]any)
	if !ok {
		return false, false, false
	}
	for k, v := range m {
		if strings.EqualFold(k, "m3m") {
			for {
				if sub, ok := v.(map[string]any); ok {
					next, has := sub["enabled"]
					if !has {
						next, has = sub["value"]
					}
					if !has {
						next, has = sub["is_enabled"]
					}
					if has {
						v = next
						continue
					}
				}
				break
			}
			switch tv := v.(type) {
			case bool:
				return tv, true, true
			case string:
				low := strings.ToLower(strings.TrimSpace(tv))
				if low == "true" {
					return true, true, true
				}
				if low == "false" {
					return false, true, true
				}
			}
			return false, true, false
		}
		if subVal, subFound, subValid := findM3MValue(v); subFound {
			return subVal, true, subValid
		}
	}
	return false, false, false
}

// UploadImage uploads a raster image to ChatGPT's multimodal file service (/backend-api/files -> PUT -> /uploaded).
func (c *Client) UploadImage(ctx context.Context, acc database.UpstreamAccount, proxyURL string, data []byte, filename string) (UploadedFile, error) {
	if len(data) == 0 {
		return UploadedFile{}, errors.New("image data is empty")
	}
	fmtName, w, h, err := media.DetectFormatAndSize(data)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("decode image metadata: %w", err)
	}
	mimeType, ext := media.MimeAndExt(fmtName)
	if strings.TrimSpace(filename) == "" {
		filename = "image" + ext
	}

	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 60*time.Second))
	headers := c.buildHeaders(acc, cfg)

	var meta struct {
		FileID        string `json:"file_id"`
		UploadURL     string `json:"upload_url"`
		LibraryFileID string `json:"library_file_id"`
	}
	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).
		SetBody(map[string]any{
			"file_name": filename,
			"file_size": len(data),
			"use_case":  "multimodal",
			"width":     w,
			"height":    h,
		}).
		SetSuccessResult(&meta).
		Post(c.baseURL + "/files")
	if err != nil {
		return UploadedFile{}, fmt.Errorf("request file upload slot: %w", err)
	}
	if resp.StatusCode >= 400 {
		// Account-authenticated endpoint: surface the same UpstreamError
		// classification as conversation calls so 401/429 handling is unified.
		return UploadedFile{}, newUpstreamErrorWithHeaders(resp.StatusCode, resp.Bytes(), resp.Header)
	}
	if meta.FileID == "" || meta.UploadURL == "" {
		return UploadedFile{}, fmt.Errorf("file upload init failed: HTTP %d", resp.StatusCode)
	}

	// Upload bytes to signed blob storage URL
	putCli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 120*time.Second))
	putResp, err := putCli.R().SetContext(ctx).
		SetHeaders(map[string]string{
			"Content-Type":   mimeType,
			"x-ms-blob-type": "BlockBlob",
			"x-ms-version":   "2020-04-08",
			"Origin":         "https://chatgpt.com",
			"Referer":        "https://chatgpt.com/",
		}).
		SetBodyBytes(data).
		Put(meta.UploadURL)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("upload image blob: %w", err)
	}
	if putResp.StatusCode >= 400 {
		return UploadedFile{}, fmt.Errorf("upload image blob failed: HTTP %d", putResp.StatusCode)
	}

	// Finalize upload
	finResp, err := cli.R().SetContext(ctx).SetHeaders(headers).
		SetBodyString("{}").
		Post(fmt.Sprintf("%s/files/%s/uploaded", c.baseURL, meta.FileID))
	if err != nil {
		return UploadedFile{}, fmt.Errorf("finalize image upload: %w", err)
	}
	if finResp.StatusCode >= 400 {
		return UploadedFile{}, newUpstreamErrorWithHeaders(finResp.StatusCode, finResp.Bytes(), finResp.Header)
	}

	return UploadedFile{
		FileID:        meta.FileID,
		LibraryFileID: meta.LibraryFileID,
		FileName:      filename,
		FileSize:      len(data),
		MimeType:      mimeType,
		Width:         w,
		Height:        h,
	}, nil
}

// GenerateCodexImage invokes ChatGPT Codex Responses SSE endpoint for codex-gpt-image-2.
func (c *Client) GenerateCodexImage(ctx context.Context, acc database.UpstreamAccount, proxyURL, prompt string, refImages [][]byte) ([][]byte, error) {
	cfg := c.settingsSvc.Get()
	timeout := time.Duration(cfg.ImageStreamTimeoutSecs) * time.Second
	if timeout < 90*time.Second {
		timeout = 120 * time.Second
	}
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, timeout))
	cli.DisableAutoReadResponse()

	headers := c.buildHeaders(acc, cfg)
	headers["Accept"] = "text/event-stream"

	contentItems := []map[string]any{{"type": "input_text", "text": prompt}}
	for _, img := range refImages {
		fmtName, _, _, _ := media.DetectFormatAndSize(img)
		mimeType, _ := media.MimeAndExt(fmtName)
		contentItems = append(contentItems, map[string]any{
			"type":      "input_image",
			"image_url": "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(img),
		})
	}

	payload := map[string]any{
		"model":        "gpt-5.5",
		"instructions": "Use the image_generation tool to create exactly one image for the user's request. Return the generated image result.",
		"input": []map[string]any{
			{"role": "user", "content": contentItems},
		},
		"tools":  []map[string]any{{"type": "image_generation"}},
		"stream": true,
		"store":  false,
	}

	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).SetBody(payload).Post(c.baseURL + "/codex/responses")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, newUpstreamErrorWithHeaders(resp.StatusCode, rawErr, resp.Header)
	}

	var results [][]byte
	seen := map[string]struct{}{}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		extractCodexImages(ev, &results, seen)
	}
	if len(results) == 0 {
		return nil, errors.New("Codex 未返回图像结果")
	}
	return results, nil
}

func extractCodexImages(node any, out *[][]byte, seen map[string]struct{}) {
	switch v := node.(type) {
	case map[string]any:
		if typ, _ := v["type"].(string); typ == "image_generation_call" || typ == "response.image_generation_call.completed" {
			if b64, ok := v["result"].(string); ok && len(b64) > 64 {
				if _, dup := seen[b64[:64]]; !dup {
					if raw, err := base64.StdEncoding.DecodeString(b64); err == nil && len(raw) > 0 {
						seen[b64[:64]] = struct{}{}
						*out = append(*out, raw)
					}
				}
			}
		}
		if b64, ok := v["partial_image_b64"].(string); ok && len(b64) > 64 {
			// Skip partials unless no final result
			_ = b64
		}
		for _, child := range v {
			extractCodexImages(child, out, seen)
		}
	case []any:
		for _, item := range v {
			extractCodexImages(item, out, seen)
		}
	}
}

func mapUpstreamModelSlug(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case m == "", m == "auto", strings.HasPrefix(m, "gpt-image-2.5"), strings.HasPrefix(m, "gpt-image-2.6"):
		return "auto"
	case m == "gpt-5.6":
		return "gpt-5.6-terra-wm"
	default:
		return model
	}
}

// StreamConversation executes a ChatGPT backend-api conversation turn and streams text deltas.
func (c *Client) StreamConversation(
	ctx context.Context,
	acc database.UpstreamAccount,
	proxyURL string,
	req ConversationRequest,
	onDelta func(delta string) error,
) (ConversationResult, error) {
	cfg := c.settingsSvc.Get()
	var timeout time.Duration
	if req.ImageMode {
		timeout = time.Duration(cfg.ImageStreamTimeoutSecs) * time.Second
		if timeout < 10*time.Second {
			timeout = 80 * time.Second
		}
	} else {
		timeout = time.Duration(cfg.ConsoleRequestTimeoutSecs) * time.Second
		if timeout < 30*time.Second {
			timeout = 120 * time.Second
		}
	}
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, timeout))

	headers := c.buildHeaders(acc, cfg)
	headers["Accept"] = "text/event-stream"
	requirements, requirementsErr := c.getChatRequirements(ctx, cli, acc, headers)
	if requirementsErr != nil {
		return ConversationResult{}, requirementsErr
	}
	applyChatRequirements(headers, requirements)

	var promptParts []string
	lastUserPrompt := ""
	for _, msg := range req.Messages {
		if strings.TrimSpace(msg.Content) == "" {
			continue
		}
		if msg.Role == "system" {
			promptParts = append(promptParts, "[System]\n"+msg.Content)
		} else if msg.Role == "assistant" {
			promptParts = append(promptParts, "[Assistant]\n"+msg.Content)
		} else {
			promptParts = append(promptParts, msg.Content)
			lastUserPrompt = msg.Content
		}
	}
	combinedPrompt := strings.Join(promptParts, "\n\n")
	if combinedPrompt == "" {
		combinedPrompt = "Hello"
	}

	var payload map[string]any
	requestPath := "/conversation"
	conversationPath := "/backend-api/conversation"
	if req.ImageMode {
		imagePrompt := strings.TrimSpace(lastUserPrompt)
		if imagePrompt == "" {
			imagePrompt = combinedPrompt
		}
		conduitToken, prepErr := c.prepareImageConversation(ctx, cli, headers, imagePrompt, req.Model)
		if prepErr != nil {
			return ConversationResult{}, prepErr
		}
		headers["Accept"] = "text/event-stream"
		headers["Content-Type"] = "application/json"
		if conduitToken != "" {
			headers["X-Conduit-Token"] = conduitToken
		}
		headers["X-Oai-Turn-Trace-Id"] = uuid.NewString()
		payload = buildImageConversationPayload(imagePrompt, req.Model, req.References)
		requestPath = "/f/conversation"
		conversationPath = "/backend-api/f/conversation"
	} else {
		conversationMessages := make([]map[string]any, 0, max(1, len(req.Messages)))
		if len(req.References) == 0 {
			for _, msg := range req.Messages {
				if strings.TrimSpace(msg.Content) == "" {
					continue
				}
				role := strings.TrimSpace(msg.Role)
				if role == "" {
					role = "user"
				}
				conversationMessages = append(conversationMessages, map[string]any{
					"id":     uuid.NewString(),
					"author": map[string]string{"role": role},
					"content": map[string]any{
						"content_type": "text",
						"parts":        []any{msg.Content},
					},
				})
			}
		}
		if len(conversationMessages) == 0 {
			contentObj := map[string]any{
				"content_type": "text",
				"parts":        []any{combinedPrompt},
			}
			msgMeta := map[string]any{}
			if len(req.References) > 0 {
				parts := make([]any, 0, len(req.References)+1)
				attachments := make([]map[string]any, 0, len(req.References))
				for _, ref := range req.References {
					parts = append(parts, map[string]any{
						"content_type":  "image_asset_pointer",
						"asset_pointer": "file-service://" + ref.FileID,
						"width":         ref.Width,
						"height":        ref.Height,
						"size_bytes":    ref.FileSize,
					})
					attachments = append(attachments, map[string]any{
						"id":       ref.FileID,
						"mimeType": ref.MimeType,
						"name":     ref.FileName,
						"size":     ref.FileSize,
						"width":    ref.Width,
						"height":   ref.Height,
					})
				}
				parts = append(parts, combinedPrompt)
				contentObj = map[string]any{
					"content_type": "multimodal_text",
					"parts":        parts,
				}
				msgMeta["attachments"] = attachments
			}
			userMsg := map[string]any{
				"id":      uuid.NewString(),
				"author":  map[string]string{"role": "user"},
				"content": contentObj,
			}
			if len(msgMeta) > 0 {
				userMsg["metadata"] = msgMeta
			}
			conversationMessages = append(conversationMessages, userMsg)
		}

		systemHints := []string{}
		if req.WebSearch {
			systemHints = []string{"search"}
		}
		payload = map[string]any{
			"action":                        "next",
			"messages":                      conversationMessages,
			"parent_message_id":             uuid.NewString(),
			"model":                         mapUpstreamModelSlug(req.Model),
			"conversation_mode":             map[string]string{"kind": "primary_assistant"},
			"conversation_origin":           nil,
			"force_paragen":                 false,
			"force_paragen_model_slug":      "",
			"force_rate_limit":              false,
			"force_use_sse":                 true,
			"history_and_training_disabled": req.HistoryDisabled,
			"reset_rate_limits":             false,
			"suggestions":                   []any{},
			"supported_encodings":           []any{},
			"system_hints":                  systemHints,
			"timezone":                      "Asia/Shanghai",
			"timezone_offset_min":           -480,
			"variant_purpose":               "comparison_implicit",
			"websocket_request_id":          uuid.NewString(),
			"client_contextual_info": map[string]any{
				"is_dark_mode":      false,
				"time_since_loaded": 120,
				"page_height":       900,
				"page_width":        1400,
				"pixel_ratio":       2,
				"screen_height":     1440,
				"screen_width":      2560,
			},
		}
		if req.ConversationID != "" {
			payload["conversation_id"] = req.ConversationID
		}
		if req.ThinkingEffort != "" {
			payload["thinking_effort"] = req.ThinkingEffort
		}
	}

	headers["X-OpenAI-Target-Path"] = conversationPath
	headers["X-OpenAI-Target-Route"] = conversationPath
	resp, err := cli.R().SetContext(ctx).DisableAutoReadResponse().SetHeaders(headers).SetBody(payload).Post(c.baseURL + requestPath)
	if err != nil {
		return ConversationResult{}, err
	}
	if shouldResetSession(resp.StatusCode, cfg.ProxyRuntime.ResetSessionStatusCode) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		resp, err = cli.R().SetContext(ctx).DisableAutoReadResponse().SetHeaders(headers).SetBody(payload).Post(c.baseURL + requestPath)
		if err != nil {
			return ConversationResult{}, err
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return ConversationResult{}, newUpstreamErrorWithHeaders(resp.StatusCode, rawErr, resp.Header)
	}

	var (
		res      ConversationResult
		fullText string
		imgSeen  = map[string]struct{}{}
		citeSeen = map[string]struct{}{}
	)
	inputFileIDs := make(map[string]struct{}, len(req.References))
	for _, ref := range req.References {
		if id := strings.TrimSpace(ref.FileID); id != "" {
			inputFileIDs[id] = struct{}{}
		}
	}
	collectImageFileID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, input := inputFileIDs[id]; input {
			return
		}
		if _, ok := imgSeen[id]; ok {
			return
		}
		imgSeen[id] = struct{}{}
		res.ImageFileIDs = append(res.ImageFileIDs, id)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}

		for _, m := range fileServicePtrRe.FindAllStringSubmatch(data, -1) {
			if len(m) > 1 {
				collectImageFileID(m[1])
			}
		}
		for _, m := range realImageFileRe.FindAllString(data, -1) {
			collectImageFileID(m)
		}

		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		if cid, ok := ev["conversation_id"].(string); ok && cid != "" {
			res.ConversationID = cid
		}

		if vStr, ok := ev["v"].(string); ok && vStr != "" {
			clean := stripInternalTokens(vStr)
			if clean != "" {
				fullText += clean
				if onDelta != nil {
					if cbErr := onDelta(clean); cbErr != nil {
						return res, cbErr
					}
				}
			}
			continue
		}

		msgObj, ok := ev["message"].(map[string]any)
		if !ok {
			continue
		}
		if id, ok := msgObj["id"].(string); ok && id != "" {
			res.AssistantMessageID = id
		}
		author, _ := msgObj["author"].(map[string]any)
		role, _ := author["role"].(string)
		if role != "assistant" {
			continue
		}

		if meta, ok := msgObj["metadata"].(map[string]any); ok {
			if refs, ok := meta["content_references"].([]any); ok {
				for _, r := range refs {
					if rm, ok := r.(map[string]any); ok {
						if items, ok := rm["items"].([]any); ok {
							for _, it := range items {
								if im, ok := it.(map[string]any); ok {
									u, _ := im["url"].(string)
									title, _ := im["title"].(string)
									snip, _ := im["snippet"].(string)
									if u != "" {
										if _, dup := citeSeen[u]; !dup {
											citeSeen[u] = struct{}{}
											res.Citations = append(res.Citations, Citation{
												Title: title, URL: u, Snippet: snip, SourceType: "web",
											})
										}
									}
								}
							}
						}
					}
				}
			}
		}

		content, _ := msgObj["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		var assembled strings.Builder
		for _, p := range parts {
			if s, ok := p.(string); ok {
				assembled.WriteString(s)
			}
		}
		latest := stripInternalTokens(assembled.String())
		if len(latest) > len(fullText) && strings.HasPrefix(latest, fullText) {
			delta := latest[len(fullText):]
			fullText = latest
			if onDelta != nil && delta != "" {
				if cbErr := onDelta(delta); cbErr != nil {
					return res, cbErr
				}
			}
		} else if fullText == "" && latest != "" {
			fullText = latest
			if onDelta != nil {
				if cbErr := onDelta(latest); cbErr != nil {
					return res, cbErr
				}
			}
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return res, err
	}

	res.Text = fullText
	res.FinishReason = "stop"
	return res, nil
}

// GetConversation fetches /backend-api/conversation/{id} and parses generated image pointers and editable-file artifacts.
func (c *Client) GetConversation(ctx context.Context, acc database.UpstreamAccount, proxyURL, conversationID, editableKind string) (ConversationSnapshot, error) {
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 30*time.Second))
	headers := c.buildHeaders(acc, cfg)
	path := fmt.Sprintf("/backend-api/conversation/%s", conversationID)
	setTargetHeaders(headers, path)

	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).Get(fmt.Sprintf("%s/conversation/%s", c.baseURL, conversationID))
	if err != nil {
		return ConversationSnapshot{}, err
	}
	if resp.StatusCode >= 400 {
		return ConversationSnapshot{}, fmt.Errorf("fetch conversation HTTP %d", resp.StatusCode)
	}
	raw := resp.String()
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return ConversationSnapshot{}, err
	}

	snap := ConversationSnapshot{ConversationID: conversationID}
	imgSeen := map[string]struct{}{}
	for _, m := range fileServicePtrRe.FindAllStringSubmatch(raw, -1) {
		if len(m) > 1 {
			if _, ok := imgSeen[m[1]]; !ok {
				imgSeen[m[1]] = struct{}{}
				snap.ImageFileIDs = append(snap.ImageFileIDs, m[1])
			}
		}
	}
	for _, m := range realImageFileRe.FindAllString(raw, -1) {
		if _, ok := imgSeen[m]; !ok {
			imgSeen[m] = struct{}{}
			snap.ImageFileIDs = append(snap.ImageFileIDs, m)
		}
	}

	pathRe := editablePPTPathRe
	if editableKind == "psd" {
		pathRe = editablePSDPathRe
	}
	seenPaths := map[string]struct{}{}
	if mapping, ok := payload["mapping"].(map[string]any); ok {
		for _, node := range mapping {
			nm, ok := node.(map[string]any)
			if !ok {
				continue
			}
			msg, ok := nm["message"].(map[string]any)
			if !ok {
				continue
			}
			msgID, _ := msg["id"].(string)
			author, _ := msg["author"].(map[string]any)
			role, _ := author["role"].(string)
			status, _ := msg["status"].(string)
			if role == "assistant" && (status == "finished_successfully" || status == "finished_partial_completion") {
				snap.Terminal = true
			}
			msgRaw, _ := json.Marshal(msg)
			for _, m := range pathRe.FindAllStringSubmatch(string(msgRaw), -1) {
				if len(m) > 1 {
					sp := m[1]
					if _, dup := seenPaths[sp]; !dup {
						seenPaths[sp] = struct{}{}
						snap.Artifacts = append(snap.Artifacts, EditableArtifact{
							SandboxPath: sp,
							MessageID:   msgID,
							Name:        sp[strings.LastIndex(sp, "/")+1:],
						})
					}
				}
			}
			if role == "assistant" {
				if content, ok := msg["content"].(map[string]any); ok {
					if parts, ok := content["parts"].([]any); ok {
						var sb strings.Builder
						for _, p := range parts {
							if s, ok := p.(string); ok {
								sb.WriteString(s)
							}
						}
						if t := strings.TrimSpace(stripInternalTokens(sb.String())); t != "" {
							snap.AssistantText = t
						}
					}
				}
			}
		}
	}
	return snap, nil
}

// PollImageConversation polls /backend-api/conversation/{id} until image pointers settle or timeout expires.
func (c *Client) PollImageConversation(
	ctx context.Context,
	acc database.UpstreamAccount,
	proxyURL, conversationID string,
	initialWait, interval, timeout, settle time.Duration,
) (ConversationSnapshot, error) {
	if initialWait > 0 {
		select {
		case <-ctx.Done():
			return ConversationSnapshot{}, ctx.Err()
		case <-time.After(initialWait):
		}
	}
	if interval < 500*time.Millisecond {
		interval = 2 * time.Second
	}
	if timeout < 5*time.Second {
		timeout = 60 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastSnap ConversationSnapshot
	for time.Now().Before(deadline) {
		snap, err := c.GetConversation(ctx, acc, proxyURL, conversationID, "")
		if err == nil {
			lastSnap = snap
			if len(snap.ImageFileIDs) > 0 {
				if settle > 0 {
					select {
					case <-ctx.Done():
					case <-time.After(settle):
						if settled, sErr := c.GetConversation(ctx, acc, proxyURL, conversationID, ""); sErr == nil && len(settled.ImageFileIDs) >= len(snap.ImageFileIDs) {
							return settled, nil
						}
					}
				}
				return snap, nil
			}
			if snap.Terminal && snap.AssistantText != "" {
				return snap, nil
			}
		}
		select {
		case <-ctx.Done():
			return lastSnap, ctx.Err()
		case <-time.After(interval):
		}
	}
	return lastSnap, errors.New("image poll timeout")
}

// DownloadInterpreterFile downloads a /mnt/data/* file produced by ChatGPT Code Interpreter.
func (c *Client) DownloadInterpreterFile(ctx context.Context, acc database.UpstreamAccount, proxyURL, conversationID, messageID, sandboxPath string) ([]byte, error) {
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 60*time.Second))
	headers := c.buildHeaders(acc, cfg)

	q := url.Values{}
	if messageID != "" {
		q.Set("message_id", messageID)
	}
	q.Set("sandbox_path", sandboxPath)
	var dlInfo struct {
		DownloadURL string `json:"download_url"`
	}
	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).SetSuccessResult(&dlInfo).
		Get(fmt.Sprintf("%s/conversation/%s/interpreter/download?%s", c.baseURL, conversationID, q.Encode()))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 || dlInfo.DownloadURL == "" {
		return nil, fmt.Errorf("interpreter download resolve HTTP %d", resp.StatusCode)
	}
	dlCli := tlsclient.NewReqClient(c.newReqOpts(resolveResourceProxy(cfg, proxyURL), 90*time.Second))
	dlResp, err := dlCli.R().SetContext(ctx).Get(dlInfo.DownloadURL)
	if err != nil {
		return nil, err
	}
	if shouldResetSession(dlResp.StatusCode, cfg.ProxyRuntime.ResetSessionStatusCode) {
		retryCli := tlsclient.NewReqClient(c.newReqOpts(resolveResourceProxy(cfg, proxyURL), 90*time.Second))
		dlResp, err = retryCli.R().SetContext(ctx).Get(dlInfo.DownloadURL)
		if err != nil {
			return nil, err
		}
	}
	if dlResp.StatusCode >= 400 {
		return nil, fmt.Errorf("interpreter file download HTTP %d", dlResp.StatusCode)
	}
	return dlResp.Bytes(), nil
}

func assetProxyLabel(proxyURL string) string {
	if strings.TrimSpace(proxyURL) == "" {
		return "直连"
	}
	return "代理"
}

func (c *Client) DownloadAsset(ctx context.Context, acc database.UpstreamAccount, proxyURL, fileID string) ([]byte, string, error) {
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 60*time.Second))
	headers := c.buildHeaders(acc, cfg)

	var dlInfo struct {
		DownloadURL string `json:"download_url"`
	}
	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).SetSuccessResult(&dlInfo).
		Get(fmt.Sprintf("%s/files/%s/download", c.baseURL, fileID))
	if err != nil {
		return nil, "", fmt.Errorf("请求上游图像下载地址失败：%w", err)
	}
	if shouldResetSession(resp.StatusCode, cfg.ProxyRuntime.ResetSessionStatusCode) {
		retryCli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 60*time.Second))
		retryHeaders := copyMap(headers)
		retryHeaders["OAI-Device-Id"] = uuid.NewString()
		resp, err = retryCli.R().SetContext(ctx).SetHeaders(retryHeaders).SetSuccessResult(&dlInfo).
			Get(fmt.Sprintf("%s/files/%s/download", c.baseURL, fileID))
		if err != nil {
			return nil, "", fmt.Errorf("请求上游图像下载地址失败：%w", err)
		}
	}
	if resp.StatusCode >= 400 || dlInfo.DownloadURL == "" {
		detail := parseUpstreamErrorMessage(resp.Bytes())
		if detail == "" {
			if resp.StatusCode >= 400 {
				detail = http.StatusText(resp.StatusCode)
			} else {
				detail = "响应缺少 download_url"
			}
		}
		return nil, "", fmt.Errorf("解析上游图像下载地址失败：HTTP %d: %s", resp.StatusCode, detail)
	}

	resProxy := strings.TrimSpace(resolveResourceProxy(cfg, proxyURL))
	proxyCandidates := []string{resProxy}
	if accountProxy := strings.TrimSpace(proxyURL); accountProxy != "" && accountProxy != resProxy {
		proxyCandidates = append(proxyCandidates, accountProxy)
	}
	downloadHeaders := map[string]string{}
	if parsedURL, parseErr := url.Parse(strings.TrimSpace(dlInfo.DownloadURL)); parseErr == nil {
		baseURL, baseErr := url.Parse(c.baseURL)
		sameOrigin := parsedURL.Host == "" || (baseErr == nil && strings.EqualFold(parsedURL.Host, baseURL.Host))
		if sameOrigin {
			downloadHeaders = copyMap(headers)
			setTargetHeaders(downloadHeaders, parsedURL.Path)
		} else {
			for _, key := range []string{
				"User-Agent", "Origin", "Referer", "OAI-Device-Id", "OAI-Language",
				"OAI-Client-Version", "OAI-Client-Build-Number", "Cookie",
			} {
				if value := strings.TrimSpace(headers[key]); value != "" {
					downloadHeaders[key] = value
				}
			}
		}
	}
	var lastErr error
	for _, proxy := range proxyCandidates {
		for attempt := 1; attempt <= 2; attempt++ {
			dlCli := tlsclient.NewReqClient(c.newReqOpts(proxy, 180*time.Second))
			dlResp, requestErr := dlCli.R().SetContext(ctx).SetHeaders(downloadHeaders).Get(dlInfo.DownloadURL)
			if requestErr != nil {
				lastErr = fmt.Errorf("下载上游图像失败（%s，第 %d 次）：%w", assetProxyLabel(proxy), attempt, requestErr)
				continue
			}
			if dlResp.StatusCode >= 400 {
				detail := parseUpstreamErrorMessage(dlResp.Bytes())
				if detail == "" {
					detail = http.StatusText(dlResp.StatusCode)
				}
				lastErr = fmt.Errorf("下载上游图像失败（%s，第 %d 次）：HTTP %d: %s", assetProxyLabel(proxy), attempt, dlResp.StatusCode, detail)
				if dlResp.StatusCode < 500 && dlResp.StatusCode != http.StatusForbidden && dlResp.StatusCode != http.StatusTooManyRequests && dlResp.StatusCode != http.StatusRequestTimeout {
					break
				}
				select {
				case <-ctx.Done():
					return nil, "", ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
				continue
			}
			return dlResp.Bytes(), dlResp.GetContentType(), nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("下载上游图像失败：未知错误")
	}
	return nil, "", lastErr
}

func (c *Client) DeleteConversation(ctx context.Context, acc database.UpstreamAccount, proxyURL, conversationID string) error {
	if strings.TrimSpace(conversationID) == "" {
		return nil
	}
	cfg := c.settingsSvc.Get()
	cli := tlsclient.NewReqClient(c.newReqOpts(proxyURL, 15*time.Second))
	headers := c.buildHeaders(acc, cfg)
	_, err := cli.R().SetContext(ctx).SetHeaders(headers).
		SetBody(map[string]any{"is_visible": false}).
		Patch(fmt.Sprintf("%s/conversation/%s", c.baseURL, conversationID))
	return err
}

func stripInternalTokens(s string) string {
	s = citationBlockRe.ReplaceAllString(s, "")
	s = internalBlockRe.ReplaceAllString(s, "")
	return s
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
