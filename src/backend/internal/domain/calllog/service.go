package calllog

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

var ErrNotFound = errors.New("call record not found")

type Service struct {
	db          *gorm.DB
	settingsSvc *settings.Service
}

func NewService(db *gorm.DB, settingsSvc *settings.Service) *Service {
	return &Service{db: db, settingsSvc: settingsSvc}
}

type RecordInput struct {
	CallID           string
	Endpoint         string
	Method           string
	Model            string
	CallType         string // chat|image|image_chat|search|responses|messages|editable_file
	Status           string // success|failed|rate_limited|text_review
	HTTPStatus       int
	DurationMs       int64
	CallerName       string
	CallerKeyID      string
	AccountID        uint64
	AccountEmail     string
	AccountSwitched  bool
	AttemptCount     int
	PromptTokens     int
	CompletionTokens int
	ErrorCode        string
	ErrorMessage     string
	RequestSummary   string
	ResponseSummary  string
	// RawRequest/RawResponse hold the original chat request body and the
	// exact response bytes returned to the caller (SSE text for streams),
	// each capped at MaxRawBytes.
	RawRequest     string
	RawResponse    string
	ConversationID string
	ImageURLs      []string
	Attempts       any
	TimingsMs      map[string]int
}

func (s *Service) Record(in RecordInput) string {
	id := strings.TrimSpace(in.CallID)
	if id == "" {
		id = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	}
	now := time.Now().UTC()
	timings := in.TimingsMs
	if timings == nil {
		timings = map[string]int{}
	}
	timings["total_ms"] = int(in.DurationMs)

	rawReq, rawReqTrunc := capRaw(in.RawRequest)
	rawResp, rawRespTrunc := capRaw(in.RawResponse)
	detail := map[string]any{
		"conversation_id":        in.ConversationID,
		"image_urls":             in.ImageURLs,
		"attempts":               in.Attempts,
		"timings_ms":             timings,
		"raw_request":            rawReq,
		"raw_response":           rawResp,
		"raw_request_truncated":  rawReqTrunc,
		"raw_response_truncated": rawRespTrunc,
	}
	detailRaw, _ := json.Marshal(detail)
	attempts := in.AttemptCount
	if attempts < 1 {
		attempts = 1
	}
	rec := database.CallRecord{
		CallID:           id,
		Timestamp:        now,
		Endpoint:         in.Endpoint,
		Method:           in.Method,
		Model:            in.Model,
		CallType:         in.CallType,
		Status:           in.Status,
		HTTPStatus:       in.HTTPStatus,
		DurationMs:       in.DurationMs,
		CallerName:       in.CallerName,
		CallerKeyID:      in.CallerKeyID,
		AccountID:        in.AccountID,
		AccountEmail:     in.AccountEmail,
		AccountSwitched:  in.AccountSwitched,
		AttemptCount:     attempts,
		PromptTokens:     in.PromptTokens,
		CompletionTokens: in.CompletionTokens,
		TotalTokens:      in.PromptTokens + in.CompletionTokens,
		ErrorCode:        in.ErrorCode,
		ErrorMessage:     in.ErrorMessage,
		RequestSummary:   truncate(in.RequestSummary, 4000),
		ResponseSummary:  truncate(in.ResponseSummary, 4000),
		DetailJSON:       string(detailRaw),
		CreatedAt:        now,
	}
	_ = s.db.Create(&rec).Error
	return id
}

// MaxRawBytes caps stored raw chat request/response bodies.
const MaxRawBytes = 1 << 20

func capRaw(s string) (string, bool) {
	if len(s) <= MaxRawBytes {
		return s, false
	}
	return strings.ToValidUTF8(s[:MaxRawBytes], ""), true
}

// truncate limits s to max runes so multibyte text is never cut mid-rune.
func truncate(s string, max int) string {
	if max < 0 {
		max = 0
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

type QueryParams struct {
	Type           string
	StartDate      string
	EndDate        string
	Status         string
	Endpoint       string
	Model          string
	Account        string
	ConversationID string
	Search         string
	Limit          int
	Offset         int
}

func formatDurMs(ms int64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.2fs", float64(ms)/1000.0)
	}
	return fmt.Sprintf("%dms", ms)
}

func buildTimelinePresentation(timings map[string]int, ts string) map[string]any {
	type stageSpec struct {
		key      string
		label    string
		category string
	}
	specs := []stageSpec{
		{"entry_ms", "入口排队", "entry"},
		{"prepare_ms", "素材准备/上传", "prepare"},
		{"upstream_ms", "上游生成/响应", "upstream"},
		{"resolve_ms", "结果轮询解析", "resolve"},
		{"download_ms", "图片下载保存", "download"},
	}
	segments := []map[string]any{}
	legend := []map[string]any{}
	groups := []map[string]any{}
	for _, sp := range specs {
		v := timings[sp.key]
		if v <= 0 {
			continue
		}
		tone := "info"
		if v > 30000 {
			tone = "danger"
		} else if v > 10000 {
			tone = "warning"
		}
		txt := formatDurMs(int64(v))
		segments = append(segments, map[string]any{
			"key": sp.key, "label": sp.label, "category": sp.category,
			"value_ms": v, "value_text": txt, "tone": tone,
		})
		legend = append(legend, map[string]any{
			"key": sp.key, "label": sp.label, "category": sp.category, "tone": tone,
		})
		groups = append(groups, map[string]any{
			"key": sp.category, "label": sp.label,
			"steps": []map[string]any{{
				"key": sp.key, "label": sp.label, "category": sp.category,
				"value_ms": v, "value_text": txt, "tone": tone,
				"status_label": "完成", "time": ts, "description": sp.label + " " + txt,
			}},
		})
	}
	return map[string]any{
		"segments":     segments,
		"legend_items": legend,
		"groups":       groups,
	}
}

func projectSummary(r database.CallRecord) map[string]any {
	var detail map[string]any
	_ = json.Unmarshal([]byte(r.DetailJSON), &detail)
	convID, _ := detail["conversation_id"].(string)
	var imageURLs []string
	if arr, ok := detail["image_urls"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				imageURLs = append(imageURLs, s)
			}
		}
	}
	preview := ""
	if len(imageURLs) > 0 {
		preview = imageURLs[0]
	}

	outcome := r.Status
	if outcome == "error" {
		outcome = "failed"
	}
	statusLabel, tone, isFail := "成功", "success", false
	switch outcome {
	case "failed":
		statusLabel, tone, isFail = "失败", "danger", true
	case "rate_limited":
		statusLabel, tone, isFail = "限流", "warning", true
	case "text_review":
		statusLabel, tone = "说明文本", "warning"
	}

	business := r.CallType
	switch business {
	case "image":
		business = "image_generation"
	case "editable_file":
		business = "file"
	case "":
		business = "other"
	}

	switchCount := 0
	if r.AccountSwitched && r.AttemptCount > 1 {
		switchCount = r.AttemptCount - 1
	} else if r.AccountSwitched {
		switchCount = 1
	}

	ts := r.Timestamp.UTC().Format(time.RFC3339)
	durText := formatDurMs(r.DurationMs)
	summaryText := r.RequestSummary
	if summaryText == "" {
		summaryText = fmt.Sprintf("%s %s", r.Endpoint, r.Model)
	}

	return map[string]any{
		"id":                     r.CallID,
		"time":                   ts,
		"type":                   r.CallType,
		"summary":                summaryText,
		"business":               business,
		"outcome":                outcome,
		"display_status":         statusLabel,
		"endpoint":               r.Endpoint,
		"model":                  r.Model,
		"started_at":             ts,
		"ended_at":               ts,
		"duration_ms":            r.DurationMs,
		"key_id":                 r.CallerKeyID,
		"key_name":               r.CallerName,
		"role":                   "",
		"account_email":          r.AccountEmail,
		"conversation_id":        convID,
		"status_code":            r.HTTPStatus,
		"error_code":             r.ErrorCode,
		"public_error":           r.ErrorMessage,
		"image_requested_count":  len(imageURLs),
		"image_succeeded_count":  len(imageURLs),
		"image_failed_count":     0,
		"image_result_status":    "",
		"preview_image_url":      preview,
		"attempt_count":          r.AttemptCount,
		"switch_count":           switchCount,
		"recovered_after_switch": r.AccountSwitched && outcome == "success",
		"presentation": map[string]any{
			"request": map[string]any{
				"kind":       business,
				"primary":    r.Model,
				"secondary":  r.Endpoint,
				"parameters": "",
			},
			"execution": map[string]any{
				"primary":   r.AccountEmail,
				"secondary": r.CallerName,
			},
			"status": map[string]any{
				"label": statusLabel,
				"tone":  tone,
			},
			"result": map[string]any{
				"text":        r.ResponseSummary,
				"diagnostics": r.ErrorMessage,
				"resolution":  "",
			},
			"summary_text": summaryText,
			"duration": map[string]any{
				"text":      durText,
				"breakdown": "",
				"tone":      tone,
			},
			"is_failure": isFail,
		},
	}
}

func (s *Service) Query(p QueryParams) map[string]any {
	if p.Limit < 1 {
		p.Limit = 200
	}
	if p.Limit > 20000 {
		p.Limit = 20000
	}
	if p.Offset < 0 {
		p.Offset = 0
	}

	q := s.db.Model(&database.CallRecord{})
	switch p.Type {
	case "", "all", "call":
		// All Go Call Records are API call logs; "call" is the UI default filter.
	case "account":
		q = q.Where("endpoint LIKE ?", "/api/accounts/%")
	default:
		q = q.Where("call_type = ?", p.Type)
	}
	if p.Status != "" {
		switch p.Status {
		case "limited":
			q = q.Where("status = ?", "rate_limited")
		case "failed":
			q = q.Where("status IN ?", []string{"failed", "error"})
		default:
			q = q.Where("status = ?", p.Status)
		}
	}
	if p.Endpoint != "" {
		q = q.Where("endpoint = ?", p.Endpoint)
	}
	if p.Model != "" {
		q = q.Where("model = ?", p.Model)
	}
	if p.Account != "" {
		q = q.Where("account_email = ?", p.Account)
	}
	if p.StartDate != "" {
		if t, err := time.Parse("2006-01-02", p.StartDate); err == nil {
			q = q.Where("timestamp >= ?", t.UTC())
		}
	}
	if p.EndDate != "" {
		if t, err := time.Parse("2006-01-02", p.EndDate); err == nil {
			q = q.Where("timestamp < ?", t.UTC().Add(24*time.Hour))
		}
	}
	if p.Search != "" {
		like := "%" + p.Search + "%"
		q = q.Where("call_id LIKE ? OR model LIKE ? OR account_email LIKE ? OR error_message LIKE ? OR request_summary LIKE ?", like, like, like, like, like)
	}

	var total int64
	_ = q.Count(&total).Error

	var rows []database.CallRecord
	_ = q.Order("seq desc").Limit(p.Limit).Offset(p.Offset).Find(&rows).Error

	items := make([]map[string]any, 0, len(rows))
	facetStatuses := map[string]int{}
	facetEndpoints := map[string]int{}
	facetModels := map[string]int{}
	facetAccounts := map[string]int{}
	var successCnt, reviewCnt, failedCnt, limitedCnt, imageCnt int

	for _, r := range rows {
		items = append(items, projectSummary(r))
		facetStatuses[r.Status]++
		if r.Endpoint != "" {
			facetEndpoints[r.Endpoint]++
		}
		if r.Model != "" {
			facetModels[r.Model]++
		}
		if r.AccountEmail != "" {
			facetAccounts[r.AccountEmail]++
		}
		switch r.Status {
		case "success":
			successCnt++
		case "text_review":
			reviewCnt++
		case "rate_limited":
			limitedCnt++
		default:
			failedCnt++
		}
		if r.CallType == "image" || r.CallType == "image_chat" {
			imageCnt++
		}
	}

	return map[string]any{
		"items":        items,
		"total":        total,
		"limit":        p.Limit,
		"offset":       p.Offset,
		"has_more":     int64(p.Offset+len(rows)) < total,
		"facets_scope": "page",
		"stats_scope":  "page",
		"total_scope":  "filtered",
		"facets": map[string]any{
			"statuses":  facetStatuses,
			"endpoints": facetEndpoints,
			"models":    facetModels,
			"accounts":  facetAccounts,
		},
		"stats": map[string]any{
			"total":       len(rows),
			"success":     successCnt,
			"text_review": reviewCnt,
			"failed":      failedCnt,
			"limited":     limitedCnt,
			"image":       imageCnt,
		},
	}
}

func (s *Service) GetDetail(callID string) (map[string]any, error) {
	var r database.CallRecord
	if err := s.db.Where("call_id = ?", callID).First(&r).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	out := projectSummary(r)
	var detail map[string]any
	_ = json.Unmarshal([]byte(r.DetailJSON), &detail)
	imageURLs := []string{}
	if arr, ok := detail["image_urls"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				imageURLs = append(imageURLs, s)
			}
		}
	}

	timings := map[string]int{"total_ms": int(r.DurationMs)}
	if rawT, ok := detail["timings_ms"].(map[string]any); ok {
		for k, v := range rawT {
			if f, ok := v.(float64); ok {
				timings[k] = int(f)
			}
		}
	}

	ts := r.Timestamp.UTC().Format(time.RFC3339)
	timeline := buildTimelinePresentation(timings, ts)

	formattedAttempts := []map[string]any{}
	if rawAttempts, ok := detail["attempts"].([]any); ok {
		for idx, item := range rawAttempts {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			aTimings := map[string]int{}
			if at, ok := m["timings_ms"].(map[string]any); ok {
				for k, v := range at {
					if f, ok := v.(float64); ok {
						aTimings[k] = int(f)
					}
				}
			}
			statusStr, _ := m["status"].(string)
			outcomeStr, _ := m["outcome"].(string)
			errCode, _ := m["error_code"].(string)
			sc, _ := m["status_code"].(float64)
			switched, _ := m["switched_account"].(bool)
			lbl, tone, marker := "成功", "success", "success"
			showFail := false
			if statusStr != "success" && statusStr != "text_review" {
				lbl, tone, marker, showFail = "失败", "danger", "danger", true
			}
			swLabel := ""
			if switched {
				swLabel = "已切换账号"
			}
			formattedAttempts = append(formattedAttempts, map[string]any{
				"slot":             1,
				"attempt":          idx + 1,
				"account_email":    m["account_email"],
				"conversation_id":  m["conversation_id"],
				"status":           statusStr,
				"outcome":          outcomeStr,
				"result_status":    m["result_status"],
				"duration_ms":      m["duration_ms"],
				"status_code":      int(sc),
				"error_code":       errCode,
				"error_label":      errCode,
				"public_error":     m["public_error"],
				"upstream_error":   m["upstream_error"],
				"upstream_text":    "",
				"switched_account": switched,
				"timings_ms":       aTimings,
				"monitor":          map[string]any{},
				"presentation": map[string]any{
					"status":             map[string]any{"label": lbl, "tone": tone},
					"failure_label":      errCode,
					"marker_tone":        marker,
					"switch_label":       swLabel,
					"error_code_text":    errCode,
					"status_code_text":   fmt.Sprintf("%d", int(sc)),
					"show_failure":       showFail,
					"show_error_details": showFail,
					"timeline":           buildTimelinePresentation(aTimings, ts),
				},
			})
		}
	}

	convID, _ := detail["conversation_id"].(string)
	primaryFields := []map[string]any{
		{"label": "调用 ID", "value": r.CallID, "copyable": true, "wide": false},
		{"label": "模型", "value": r.Model, "copyable": true, "wide": false},
		{"label": "接口", "value": r.Endpoint, "copyable": true, "wide": false},
		{"label": "上游账号", "value": r.AccountEmail, "copyable": true, "wide": false},
		{"label": "调用方", "value": r.CallerName, "copyable": false, "wide": false},
		{"label": "总耗时", "value": formatDurMs(r.DurationMs), "copyable": false, "wide": false},
	}
	diagnosticFields := []map[string]any{}
	if convID != "" {
		diagnosticFields = append(diagnosticFields, map[string]any{"label": "会话 ID", "value": convID, "copyable": true, "wide": true})
	}
	if r.ErrorCode != "" {
		diagnosticFields = append(diagnosticFields, map[string]any{"label": "错误码", "value": r.ErrorCode, "copyable": true, "wide": false})
	}
	if r.ErrorMessage != "" {
		diagnosticFields = append(diagnosticFields, map[string]any{"label": "错误详情", "value": r.ErrorMessage, "copyable": true, "wide": true})
	}
	if r.TotalTokens > 0 {
		diagnosticFields = append(diagnosticFields, map[string]any{
			"label":    "Token 用量",
			"value":    fmt.Sprintf("in=%d / out=%d / total=%d", r.PromptTokens, r.CompletionTokens, r.TotalTokens),
			"copyable": false,
			"wide":     false,
		})
	}

	attemptGroups := []map[string]any{}
	if len(formattedAttempts) > 0 {
		swCnt := 0
		if len(formattedAttempts) > 1 {
			swCnt = len(formattedAttempts) - 1
		}
		attemptGroups = append(attemptGroups, map[string]any{
			"slot":          1,
			"slot_label":    "任务槽 #1",
			"attempt_count": len(formattedAttempts),
			"attempt_text":  fmt.Sprintf("%d 次尝试", len(formattedAttempts)),
			"switch_count":  swCnt,
			"switch_text":   fmt.Sprintf("%d 次切号", swCnt),
			"status":        out["presentation"].(map[string]any)["status"],
		})
	}

	rawReq, _ := detail["raw_request"].(string)
	rawResp, _ := detail["raw_response"].(string)
	out["raw_request"] = rawReq
	out["raw_response"] = rawResp
	out["raw_request_truncated"] = detail["raw_request_truncated"] == true
	out["raw_response_truncated"] = detail["raw_response_truncated"] == true
	out["request_text"] = r.RequestSummary
	out["request_text_full"] = r.RequestSummary
	out["request_text_truncated"] = false
	out["request_shape"] = map[string]any{}
	out["request_meta"] = map[string]any{}
	out["upstream_error"] = r.ErrorMessage
	out["upstream_text"] = r.ResponseSummary
	out["image_urls"] = imageURLs
	out["attempts"] = formattedAttempts
	out["timings_ms"] = timings
	out["perf"] = map[string]any{}
	out["metrics"] = map[string]any{}
	out["monitor"] = map[string]any{}
	out["detail_presentation"] = map[string]any{
		"primary_fields":        primaryFields,
		"diagnostic_fields":     diagnosticFields,
		"auto_expand_timeline":  len(timings) > 1,
		"timeline":              timeline,
		"has_attempt_breakdown": len(formattedAttempts) > 0,
		"attempt_groups":        attemptGroups,
	}
	out["raw_detail"] = detail
	return out, nil
}

func (s *Service) Delete(ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	res := s.db.Where("call_id IN ?", ids).Delete(&database.CallRecord{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

func (s *Service) RetentionCleanup(overrideHours *int, dryRun bool) map[string]any {
	hours := s.settingsSvc.Get().LogRetentionHours
	if overrideHours != nil && *overrideHours > 0 {
		hours = *overrideHours
	}
	if hours < 1 {
		hours = 24
	}
	cutoff := time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
	var expiredCount, totalCount int64
	_ = s.db.Model(&database.CallRecord{}).Count(&totalCount).Error
	_ = s.db.Model(&database.CallRecord{}).Where("timestamp < ?", cutoff).Count(&expiredCount).Error
	if !dryRun && expiredCount > 0 {
		_ = s.db.Where("timestamp < ?", cutoff).Delete(&database.CallRecord{}).Error
	}
	kept := totalCount - expiredCount
	if kept < 0 {
		kept = 0
	}
	return map[string]any{
		"enabled":            true,
		"removed":            expiredCount,
		"kept":               kept,
		"removed_size_bytes": expiredCount * 512,
		"retention_hours":    hours,
		"dry_run":            dryRun,
	}
}
