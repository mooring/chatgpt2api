package account

import (
	"context"
	"errors"
	"strings"
	"time"

	"chatgpt2api/internal/database"
)

var (
	ErrNotFound      = errors.New("account not found")
	ErrGroupNotFound = errors.New("account group not found")
	ErrValidation    = errors.New("account validation error")
	ErrNoAccount     = errors.New("no available upstream account")
)

type MemoryAction struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

type AccountRow struct {
	ID                         string         `json:"id"`
	Email                      string         `json:"email"`
	UserID                     string         `json:"user_id"`
	DisplayName                string         `json:"display_name"`
	Plan                       string         `json:"plan"`
	PlanLabel                  string         `json:"plan_label"`
	Source                     string         `json:"source"`
	SourceLabel                string         `json:"source_label"`
	SourcePlanLabel            string         `json:"source_plan_label"`
	BackendStatus              string         `json:"backend_status"`
	StatusCategory             string         `json:"status_category"`
	StatusLabel                string         `json:"status_label"`
	StatusTone                 string         `json:"status_tone"`
	StatusReasonCode           string         `json:"status_reason_code"`
	StatusReason               string         `json:"status_reason"`
	StatusRawError             string         `json:"status_raw_error"`
	Enabled                    bool           `json:"enabled"`
	EnabledAction              string         `json:"enabled_action"`
	EnabledActionLabel         string         `json:"enabled_action_label"`
	Available                  bool           `json:"available"`
	AccessTokenStatus          string         `json:"access_token_status"`
	AccessTokenLabel           string         `json:"access_token_label"`
	AccessTokenTone            string         `json:"access_token_tone"`
	AccessTokenIssuedAt        *int64         `json:"access_token_issued_at"`
	AccessTokenExpiresAt       *int64         `json:"access_token_expires_at"`
	RefreshTokenStatus         string         `json:"refresh_token_status"`
	RefreshTokenLabel          string         `json:"refresh_token_label"`
	RefreshTokenTone           string         `json:"refresh_token_tone"`
	CanRefreshAccessToken      bool           `json:"can_refresh_access_token"`
	CredentialAvailability     string         `json:"credential_availability"`
	CredentialAvailabilityLbl  string         `json:"credential_availability_label"`
	CredentialAvailabilityTone string         `json:"credential_availability_tone"`
	RefreshTokenInvalidAt      *int64         `json:"refresh_token_invalid_at"`
	LastTokenRefreshAt         *int64         `json:"last_token_refresh_at"`
	LastTokenRefreshError      *string        `json:"last_token_refresh_error"`
	LastTokenRefreshErrorAt    *int64         `json:"last_token_refresh_error_at"`
	MemoryState                string         `json:"memory_state"`
	MemoryLabel                string         `json:"memory_label"`
	MemoryTone                 string         `json:"memory_tone"`
	MemoryCheckedAt            *int64         `json:"memory_checked_at"`
	MemoryOperationStatus      string         `json:"memory_operation_status"`
	MemoryOperationLabel       string         `json:"memory_operation_label"`
	MemoryOperationTone        string         `json:"memory_operation_tone"`
	MemoryOperationError       string         `json:"memory_operation_error"`
	MemoryOperationAt          *int64         `json:"memory_operation_at"`
	MemoryClearStatus          string         `json:"memory_clear_status"`
	MemoryClearLabel           string         `json:"memory_clear_label"`
	MemoryClearTone            string         `json:"memory_clear_tone"`
	MemoryClearAt              *int64         `json:"memory_clear_at"`
	MemoryClearedAt            *int64         `json:"memory_cleared_at"`
	MemoryClearError           string         `json:"memory_clear_error"`
	MemoryActions              []MemoryAction `json:"memory_actions"`
	QuotaRemaining             int            `json:"quota_remaining"`
	QuotaUnknown               bool           `json:"quota_unknown"`
	QuotaUnlimited             bool           `json:"quota_unlimited"`
	QuotaState                 string         `json:"quota_state"`
	QuotaLabel                 string         `json:"quota_label"`
	QuotaResetAt               *int64         `json:"quota_reset_at"`
	GroupID                    string         `json:"group_id"`
	GroupName                  string         `json:"group_name"`
	Proxy                      string         `json:"proxy"`
	ProxyMode                  string         `json:"proxy_mode"`
	ProxyGroupID               string         `json:"proxy_group_id"`
	ProxyLabel                 string         `json:"proxy_label"`
	SuccessCount               int64          `json:"success_count"`
	FailureCount               int64          `json:"failure_count"`
	ImageInflight              int            `json:"image_inflight"`
	UploadInflight             int            `json:"upload_inflight"`
	CooldownKind               string         `json:"cooldown_kind"` // "" | "image" | "upload"
	CooldownUntil              *int64         `json:"cooldown_until"`
	CooldownReason             string         `json:"cooldown_reason"`
	ImageCooldownUntil         int64          `json:"image_cooldown_until"`
	UploadCooldownUntil        int64          `json:"upload_cooldown_until"`
	DailyImageDate             string         `json:"daily_image_date"`
	DailyImageCount            int            `json:"daily_image_count"`
	LastRemoteCheckResult      string         `json:"last_remote_check_result"`
	LastRemoteCheckAttemptAt   *int64         `json:"last_remote_check_attempt_at"`
	LastRemoteCheckedAt        *int64         `json:"last_remote_checked_at"`
	CreatedAt                  *int64         `json:"created_at"`
	LastUsedAt                 *int64         `json:"last_used_at"`
}

type AccountDetail struct {
	AccountRow
	Configuration map[string]any `json:"configuration"`
	Diagnostics   map[string]any `json:"diagnostics"`
}

type AccountGroupView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Proxy        string `json:"proxy"`
	ProxyGroupID string `json:"proxy_group_id"`
	ProxyMode    string `json:"proxy_mode"`
	ProxyLabel   string `json:"proxy_label"`
	Enabled      bool   `json:"enabled"`
	Notes        string `json:"notes"`
	AccountCount int64  `json:"account_count"`
}

type SelectionScope struct {
	Mode               string   `json:"mode"` // explicit | filter | all
	AccountIDs         []string `json:"account_ids"`
	ExcludedAccountIDs []string `json:"excluded_account_ids"`
	Keyword            string   `json:"keyword"`
	Status             string   `json:"status"`
	GroupID            string   `json:"group_id"`
	MemoryState        string   `json:"memory_state"`
}

type MutationError struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type OperationEvent struct {
	Sequence     int    `json:"sequence"`
	Timestamp    string `json:"timestamp"`
	AccountID    string `json:"account_id"`
	AccountLabel string `json:"account_label"`
	Action       string `json:"action"`
	Status       string `json:"status"` // info | success | failed | skipped
	Tone         string `json:"tone"`   // info | success | danger | warning
	Message      string `json:"message"`
}

// OperationErrorEvents projects selection or admission errors into the same
// timeline events consumed by the account operation drawer.
func OperationErrorEvents(action string, errs []MutationError, startSequence int, at time.Time) []OperationEvent {
	if len(errs) == 0 {
		return []OperationEvent{}
	}
	ts := at.UTC().Format(time.RFC3339)
	events := make([]OperationEvent, 0, len(errs))
	for index, item := range errs {
		id := strings.TrimSpace(item.ID)
		message := strings.TrimSpace(item.Message)
		if message == "" {
			message = strings.TrimSpace(item.Code)
		}
		if message == "" {
			message = "操作失败"
		}
		events = append(events, OperationEvent{
			Sequence:     startSequence + index + 1,
			Timestamp:    ts,
			AccountID:    id,
			AccountLabel: id,
			Action:       action,
			Status:       "failed",
			Tone:         "danger",
			Message:      message,
		})
	}
	return events
}

type OperationSummaryItem struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value int    `json:"value"`
	Tone  string `json:"tone,omitempty"`
}

type OperationProgress struct {
	Total        int                    `json:"total"`
	Processed    int                    `json:"processed"`
	Done         bool                   `json:"done"`
	Stage        string                 `json:"stage,omitempty"`
	StageLabel   string                 `json:"stage_label,omitempty"`
	StatusCounts map[string]int         `json:"status_counts,omitempty"`
	TotalQuota   int                    `json:"total_quota,omitempty"`
	Events       []OperationEvent       `json:"events"`
	Error        *string                `json:"error"`
	StatusLabel  string                 `json:"status_label"`
	Tone         string                 `json:"tone"`
	Message      string                 `json:"message"`
	SummaryItems []OperationSummaryItem `json:"summary_items"`
	Result       map[string]any         `json:"result"`
	UpdatedAt    time.Time              `json:"-"`
}

type AccountMetadata struct {
	SourceType            string `json:"source_type"` // web | codex
	QuotaRemaining        int    `json:"quota_remaining"`
	QuotaUnknown          bool   `json:"quota_unknown"`
	QuotaUnlimited        bool   `json:"quota_unlimited"`
	QuotaResetAt          *int64 `json:"quota_reset_at,omitempty"`
	AccessTokenIssuedAt   *int64 `json:"access_token_issued_at,omitempty"`
	RefreshTokenInvalidAt *int64 `json:"refresh_token_invalid_at,omitempty"`
	LastRefreshErr        string `json:"last_refresh_error,omitempty"`
	LastRefreshErrAt      *int64 `json:"last_refresh_error_at,omitempty"`
	LastRemoteCheckRes    string `json:"last_remote_check_result,omitempty"`
	LastRemoteAttemptAt   *int64 `json:"last_remote_check_attempt_at,omitempty"`
	LastInvalidAt         *int64 `json:"last_invalid_at,omitempty"`
}

// UpstreamSyncOutcome describes remote account/quota synchronization outcome.
type UpstreamSyncOutcome struct {
	Email          string
	UserID         string
	AccountID      string
	PlanType       string
	QuotaRemaining int
	QuotaUnknown   bool
	QuotaUnlimited bool
	QuotaResetAt   *int64
	Status         string // active | limited | abnormal
	Error          string
}

// UpstreamMemoryOutcome describes remote m3m or memory-clear outcome.
type UpstreamMemoryOutcome struct {
	State     string // enabled | disabled | unknown
	Confirmed bool
	Pending   bool
	Error     string
}

// UpstreamClearConversationsOutcome describes clearing the account's
// official-site conversations (PATCH /conversations {is_visible:false}).
// StatusCode carries the upstream HTTP status (401 drives the
// RefreshAfter401 retry); Error is empty on success.
type UpstreamClearConversationsOutcome struct {
	StatusCode int
	Error      string
}

// UpstreamOps is a seam implemented by the upstream ChatGPT client.
type UpstreamOps interface {
	SyncAccount(ctx context.Context, acc database.UpstreamAccount, proxyURL string) UpstreamSyncOutcome
	ManageMemory(ctx context.Context, acc database.UpstreamAccount, action string, proxyURL string) UpstreamMemoryOutcome
	ClearConversations(ctx context.Context, acc database.UpstreamAccount, proxyURL string) UpstreamClearConversationsOutcome
}
