package account

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/upstream/oauth"
)

type Service struct {
	db          *gorm.DB
	settingsSvc *settings.Service
	proxySvc    *proxy.Service
	oauthMgr    *oauth.Manager

	opsMu       sync.RWMutex
	upstreamOps UpstreamOps

	progMu   sync.RWMutex
	progress map[string]*OperationProgress

	poolMu   sync.Mutex
	rrCursor int
	// legacyLeases holds leases acquired through SelectAccount(true) so
	// ReleaseImageSlot can settle them; new callers use AcquireImageAccount.
	legacyLeases map[uint64][]*ImageLease

	accLocksMu sync.Mutex
	accLocks   map[string]*sync.Mutex

	refreshTokenFn RefreshTokenFunc
}

// RefreshTokenFunc exchanges a Refresh Token for a fresh Access Token,
// reporting terminal=true when upstream definitively invalidates the refresh
// token. It matches oauth.RefreshAccessToken and is a seam for tests.
type RefreshTokenFunc func(ctx context.Context, refreshToken, proxyURL string, skipSSL bool) (oauth.TokenResult, bool, error)

func NewService(db *gorm.DB, settingsSvc *settings.Service, proxySvc *proxy.Service) *Service {
	return &Service{
		db:             db,
		settingsSvc:    settingsSvc,
		proxySvc:       proxySvc,
		oauthMgr:       oauth.NewManager(),
		progress:       make(map[string]*OperationProgress),
		legacyLeases:   make(map[uint64][]*ImageLease),
		accLocks:       make(map[string]*sync.Mutex),
		refreshTokenFn: oauth.RefreshAccessToken,
	}
}

// SetRefreshTokenFunc overrides the OAuth refresh implementation (tests).
// Passing nil restores oauth.RefreshAccessToken.
func (s *Service) SetRefreshTokenFunc(fn RefreshTokenFunc) {
	if fn == nil {
		fn = oauth.RefreshAccessToken
	}
	s.refreshTokenFn = fn
}

func (s *Service) refreshToken() RefreshTokenFunc {
	if s.refreshTokenFn != nil {
		return s.refreshTokenFn
	}
	return oauth.RefreshAccessToken
}

func (s *Service) SetUpstreamOps(ops UpstreamOps) {
	s.opsMu.Lock()
	s.upstreamOps = ops
	s.opsMu.Unlock()
}

// adoptSiblingToken implements the same-email double-check: if another row
// for this email was refreshed after the caller's snapshot was taken, copy
// its credential fields onto this row instead of spending another OAuth
// refresh (which would rotate the shared refresh token again). Caller
// must hold the identity lock. snapshotAT is the caller's pre-lock token.
func (s *Service) adoptSiblingToken(current database.UpstreamAccount, snapshotAT string) (database.UpstreamAccount, bool) {
	email := strings.TrimSpace(current.Email)
	if email == "" {
		return current, false
	}
	var siblings []database.UpstreamAccount
	if err := s.db.Where("LOWER(email) = ? AND id <> ?", strings.ToLower(email), current.ID).
		Order("last_refreshed_at DESC").Find(&siblings).Error; err != nil {
		return current, false
	}
	for _, sib := range siblings {
		if sib.AccessToken == "" || sib.AccessToken == snapshotAT || sib.AccessToken == current.AccessToken {
			continue
		}
		if sib.LastRefreshedAt == nil {
			continue
		}
		if current.LastRefreshedAt != nil && !sib.LastRefreshedAt.After(*current.LastRefreshedAt) {
			continue
		}
		current.AccessToken = sib.AccessToken
		current.AccessTokenHash = sib.AccessTokenHash
		if sib.RefreshToken != "" {
			current.RefreshToken = sib.RefreshToken
		}
		if sib.IDToken != "" {
			current.IDToken = sib.IDToken
		}
		current.RefreshTokenInvalid = false
		current.RefreshTokenInvalidMsg = ""
		current.TokenExpiresAt = sib.TokenExpiresAt
		current.LastRefreshedAt = sib.LastRefreshedAt
		current.UpdatedAt = time.Now().UTC()
		if err := s.persistTokenFields(current); err != nil {
			return current, false
		}
		return current, true
	}
	return current, false
}

// BackfillDeviceIDs assigns a persistent device ID to accounts imported before
// device IDs were stored. Existing non-empty values are preserved.
func (s *Service) BackfillDeviceIDs() error {
	var accounts []database.UpstreamAccount
	if err := s.db.Select("id").Where("device_id = '' OR device_id IS NULL").Find(&accounts).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, acc := range accounts {
		if err := s.db.Model(&database.UpstreamAccount{}).
			Where("id = ? AND (device_id = '' OR device_id IS NULL)", acc.ID).
			Updates(map[string]any{
				"device_id":  uuid.NewString(),
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) getUpstreamOps() UpstreamOps {
	s.opsMu.RLock()
	defer s.opsMu.RUnlock()
	return s.upstreamOps
}

func (s *Service) OAuthManager() *oauth.Manager {
	return s.oauthMgr
}

// identityLock serializes OAuth refresh (and other per-account mutation)
// by account identity: email when known, so duplicate rows for the same
// upstream account cannot race a refresh-token rotation; account ID
// otherwise. Callers must double-check stored state inside the lock.
func (s *Service) identityLock(email string, id uint64) *sync.Mutex {
	key := "id:" + formatAccountID(id)
	if e := strings.ToLower(strings.TrimSpace(email)); e != "" {
		key = "email:" + e
	}
	s.accLocksMu.Lock()
	defer s.accLocksMu.Unlock()
	l, ok := s.accLocks[key]
	if !ok {
		l = &sync.Mutex{}
		s.accLocks[key] = l
	}
	return l
}

// savePreservingCooldown persists acc without clobbering the dual-track
// cooldown/inflight/daily columns, which are owned by image leases and
// may have changed since acc was loaded.
func (s *Service) savePreservingCooldown(acc *database.UpstreamAccount) error {
	var cur database.UpstreamAccount
	if err := s.db.Select("image_inflight", "upload_inflight", "image_cooldown_until",
		"upload_cooldown_until", "cooldown_reason", "image_cooldown_streak",
		"upload_cooldown_streak", "daily_image_date", "daily_image_count").
		First(&cur, acc.ID).Error; err == nil {
		acc.ImageInflight = cur.ImageInflight
		acc.UploadInflight = cur.UploadInflight
		acc.ImageCooldownUntil = cur.ImageCooldownUntil
		acc.UploadCooldownUntil = cur.UploadCooldownUntil
		acc.CooldownReason = cur.CooldownReason
		acc.ImageCooldownStreak = cur.ImageCooldownStreak
		acc.UploadCooldownStreak = cur.UploadCooldownStreak
		acc.DailyImageDate = cur.DailyImageDate
		acc.DailyImageCount = cur.DailyImageCount
	}
	return s.db.Save(acc).Error
}

// persistTokenFields writes only credential columns after an OAuth
// refresh, leaving cooldown/inflight columns to their lease owner.
func (s *Service) persistTokenFields(acc database.UpstreamAccount) error {
	return s.db.Model(&database.UpstreamAccount{}).Where("id = ?", acc.ID).
		Updates(map[string]any{
			"access_token":              acc.AccessToken,
			"access_token_hash":         acc.AccessTokenHash,
			"refresh_token":             acc.RefreshToken,
			"id_token":                  acc.IDToken,
			"refresh_token_invalid":     acc.RefreshTokenInvalid,
			"refresh_token_invalid_msg": acc.RefreshTokenInvalidMsg,
			"token_expires_at":          acc.TokenExpiresAt,
			"last_refreshed_at":         acc.LastRefreshedAt,
			"updated_at":                acc.UpdatedAt,
			"version":                   gorm.Expr("version + 1"),
		}).Error
}

func AccessTokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func parseMeta(raw string) AccountMetadata {
	meta := AccountMetadata{SourceType: "web", QuotaUnknown: true}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &meta)
	}
	if meta.SourceType == "" {
		meta.SourceType = "web"
	}
	return meta
}

func marshalMeta(meta AccountMetadata) string {
	b, _ := json.Marshal(meta)
	return string(b)
}

func parseAccountID(idStr string) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(idStr), 10, 64)
}

func formatAccountID(id uint64) string {
	return strconv.FormatUint(id, 10)
}

func (s *Service) groupNameMap() map[string]database.AccountGroup {
	var rows []database.AccountGroup
	_ = s.db.Find(&rows).Error
	m := make(map[string]database.AccountGroup, len(rows))
	for _, r := range rows {
		m[r.ID] = r
	}
	return m
}

func (s *Service) proxyGroupNameMap() map[string]string {
	m := map[string]string{}
	if s.proxySvc == nil {
		return m
	}
	groups, err := s.proxySvc.ListGroups()
	if err != nil {
		return m
	}
	for _, g := range groups {
		m[g.ID] = g.Name
	}
	return m
}

func cleanErrorDisplay(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	prefix := ""
	candidate := text
	if index := strings.Index(text, "{"); index > 0 {
		prefix = strings.TrimSpace(text[:index])
		candidate = text[index:]
	}
	if !strings.HasPrefix(candidate, "{") {
		return text
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(candidate), &payload); err != nil {
		return text
	}
	message := ""
	for _, key := range []string{"detail", "message", "error"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			message = strings.TrimSpace(value)
			break
		}
		if nested, ok := payload[key].(map[string]any); ok {
			for _, nestedKey := range []string{"message", "error", "detail"} {
				if value, ok := nested[nestedKey].(string); ok && strings.TrimSpace(value) != "" {
					message = strings.TrimSpace(value)
					break
				}
			}
		}
		if message != "" {
			break
		}
	}
	if message == "" {
		return text
	}
	if prefix != "" {
		return prefix + " " + message
	}
	return message
}

func (s *Service) ProjectRow(acc database.UpstreamAccount, groups map[string]database.AccountGroup, proxyGroups map[string]string) AccountRow {
	meta := parseMeta(acc.MetadataJSON)
	now := time.Now().UTC()

	// Access token state projection
	atStatus, atLabel, atTone := "valid", "AT 有效", "success"
	var atExp *int64
	if acc.TokenExpiresAt != nil {
		ts := acc.TokenExpiresAt.Unix()
		atExp = &ts
		if acc.TokenExpiresAt.Before(now) {
			atStatus, atLabel, atTone = "invalid", "AT 失效", "error"
		} else if acc.TokenExpiresAt.Before(now.Add(24 * time.Hour)) {
			atStatus, atLabel, atTone = "expiring", "AT 临期", "warning"
		}
	}
	if strings.TrimSpace(acc.AccessToken) == "" {
		atStatus, atLabel, atTone = "invalid", "AT 失效", "error"
	}

	// Refresh token state projection
	rtStatus, rtLabel, rtTone := "missing", "RT 缺失", "neutral"
	if strings.TrimSpace(acc.RefreshToken) != "" {
		if acc.RefreshTokenInvalid {
			rtStatus, rtLabel, rtTone = "invalid", "RT 失效", "error"
		} else {
			rtStatus, rtLabel, rtTone = "valid", "RT 有效", "success"
		}
	}
	canRefreshAT := rtStatus == "valid"

	credAvail, credLabel, credTone := "usable", "可用", "success"
	if atStatus == "invalid" {
		if canRefreshAT {
			credAvail, credLabel, credTone = "recoverable", "可恢复", "warning"
		} else {
			credAvail, credLabel, credTone = "unavailable", "不可用", "error"
		}
	}

	// Dual-track cooldown projection: the later active track wins.
	nowUnix := now.Unix()
	cooldownKind := ""
	var cooldownUntil *int64
	imageCooling := acc.ImageCooldownUntil > nowUnix ||
		(acc.RateLimitedUntil != nil && acc.RateLimitedUntil.After(now))
	uploadCooling := acc.UploadCooldownUntil > nowUnix
	if imageCooling || uploadCooling {
		until := acc.ImageCooldownUntil
		if acc.RateLimitedUntil != nil && acc.RateLimitedUntil.Unix() > until {
			until = acc.RateLimitedUntil.Unix()
		}
		cooldownKind = "image"
		if uploadCooling && acc.UploadCooldownUntil >= until {
			cooldownKind = "upload"
			until = acc.UploadCooldownUntil
		}
		cooldownUntil = &until
	}
	cooldownReason := acc.CooldownReason
	if cooldownKind != "" && cooldownReason == "" {
		cooldownReason = cleanErrorDisplay(acc.StatusReason)
	}
	dailyCount := 0
	if acc.DailyImageDate == ShanghaiDate(now) {
		dailyCount = acc.DailyImageCount
	}

	// Backend status precedence: disabled -> cooling -> abnormal -> active.
	// A bare legacy status="limited" no longer projects as limited: startup
	// migration folds it into the image cooldown, and sync/RecordOutcome
	// now write cooldown columns instead.
	backendStatus, statusCat, statusLabel, statusTone := "正常", "normal", "正常", "success"
	reasonCode := ""
	reason := cleanErrorDisplay(acc.StatusReason)
	rawError := cleanErrorDisplay(acc.LastError)
	if !acc.Enabled || acc.Status == "disabled" || acc.Status == "禁用" {
		backendStatus, statusCat, statusLabel, statusTone = "禁用", "disabled", "禁用", "neutral"
		reasonCode = "disabled"
	} else if cooldownKind != "" {
		backendStatus, statusCat, statusLabel, statusTone = "限流", "limited", "限流", "warning"
		reasonCode = "image_quota_exhausted"
		if cooldownKind == "upload" {
			reasonCode = "upload_limit"
		}
	} else if acc.Status == "abnormal" || acc.Status == "异常" || acc.Status == "auth_invalid" || credAvail == "unavailable" {
		backendStatus, statusCat, statusLabel, statusTone = "异常", "abnormal", "异常", "error"
		if credAvail == "unavailable" {
			reasonCode = "credentials_unavailable"
		} else {
			reasonCode = "auth_invalid"
		}
	} else if credAvail == "recoverable" {
		reasonCode = "access_token_refresh_required"
	}

	enabledAction, enabledActionLabel := "disable", "停用账号"
	if !acc.Enabled {
		enabledAction, enabledActionLabel = "enable", "恢复启用"
	}

	// Memory projection
	memState := acc.MemoryState
	if memState != "enabled" && memState != "disabled" {
		memState = "unknown"
	}
	memLabel, memTone := "未确认", "neutral"
	if memState == "enabled" {
		memLabel, memTone = "开启", "success"
	} else if memState == "disabled" {
		memLabel, memTone = "关闭", "neutral"
	}
	var memCheckedAt *int64
	if acc.MemoryConfirmedAt != nil {
		ts := acc.MemoryConfirmedAt.Unix()
		memCheckedAt = &ts
	}
	memOpStatus := acc.MemoryLastOpStatus
	memOpLabel, memOpTone := "", "neutral"
	switch memOpStatus {
	case "verified":
		memOpTone = "success"
	case "pending":
		memOpLabel, memOpTone = "待验证", "warning"
	case "failed":
		memOpLabel, memOpTone = "操作失败", "error"
	}
	var memOpAt *int64
	if acc.MemoryLastOpAt != nil {
		ts := acc.MemoryLastOpAt.Unix()
		memOpAt = &ts
	}

	clearStatus := acc.MemoryClearStatus
	if clearStatus == "" {
		clearStatus = "never"
	}
	clearLabel, clearTone := "未操作", "neutral"
	switch clearStatus {
	case "verified":
		clearLabel, clearTone = "清空成功", "success"
	case "pending":
		clearLabel, clearTone = "待验证", "warning"
	case "failed":
		clearLabel, clearTone = "清空失败", "error"
	}
	var clearAt, clearedAt *int64
	if acc.MemoryClearAttemptedAt != nil {
		ts := acc.MemoryClearAttemptedAt.Unix()
		clearAt = &ts
	}
	if acc.MemoryClearSucceededAt != nil {
		ts := acc.MemoryClearSucceededAt.Unix()
		clearedAt = &ts
	}
	memActions := []MemoryAction{
		{Key: "refresh_memory", Label: "刷新记忆状态"},
		{Key: "enable_memory", Label: "开启记忆"},
		{Key: "disable_memory", Label: "关闭记忆"},
		{Key: "clear_memory", Label: "清空已保存记忆"},
	}

	// Quota projection
	quotaState, quotaLabel := "unknown", "未知"
	if meta.QuotaUnlimited {
		quotaState, quotaLabel = "unlimited", "无限"
	} else if !meta.QuotaUnknown {
		if meta.QuotaRemaining <= 0 {
			quotaState, quotaLabel = "exhausted", "0"
		} else {
			quotaState, quotaLabel = "available", strconv.Itoa(meta.QuotaRemaining)
		}
	}

	// Proxy projection
	proxyMode, proxyStr, proxyLabel := "inherit", "", "继承默认"
	switch acc.ProxyMode {
	case "direct":
		proxyMode, proxyStr, proxyLabel = "direct", "direct", "直连"
	case "group":
		proxyMode = "group"
		proxyStr = "group:" + acc.ProxyGroupID
		if name, ok := proxyGroups[acc.ProxyGroupID]; ok {
			proxyLabel = name
		} else {
			proxyLabel = acc.ProxyGroupID
		}
	case "custom":
		proxyMode, proxyStr, proxyLabel = "custom", "custom", "自定义代理"
	}

	groupName := ""
	if g, ok := groups[acc.GroupID]; ok {
		groupName = g.Name
	}

	plan := strings.ToLower(strings.TrimSpace(acc.PlanType))
	if plan == "" {
		plan = "free"
	}
	planLabel := strings.ToUpper(plan[:1]) + plan[1:]
	source := meta.SourceType
	sourceLabel := "Web"
	if source == "codex" {
		sourceLabel = "Codex"
	}

	displayName := acc.Email
	if displayName == "" {
		displayName = "Account #" + formatAccountID(acc.ID)
	}

	inflight := acc.ImageInflight

	createdTs := acc.CreatedAt.Unix()
	var lastUsedTs, lastSyncedTs, lastRefTs *int64
	if acc.LastUsedAt != nil {
		ts := acc.LastUsedAt.Unix()
		lastUsedTs = &ts
	}
	if acc.LastSyncedAt != nil {
		ts := acc.LastSyncedAt.Unix()
		lastSyncedTs = &ts
	}
	if acc.LastRefreshedAt != nil {
		ts := acc.LastRefreshedAt.Unix()
		lastRefTs = &ts
	}
	var lastTokenErrPtr *string
	if acc.RefreshTokenInvalidMsg != "" {
		msg := cleanErrorDisplay(acc.RefreshTokenInvalidMsg)
		lastTokenErrPtr = &msg
	}

	return AccountRow{
		ID:                         formatAccountID(acc.ID),
		Email:                      acc.Email,
		UserID:                     acc.AccountUID,
		DisplayName:                displayName,
		Plan:                       plan,
		PlanLabel:                  planLabel,
		Source:                     source,
		SourceLabel:                sourceLabel,
		SourcePlanLabel:            fmt.Sprintf("%s · %s", sourceLabel, planLabel),
		BackendStatus:              backendStatus,
		StatusCategory:             statusCat,
		StatusLabel:                statusLabel,
		StatusTone:                 statusTone,
		StatusReasonCode:           reasonCode,
		StatusReason:               reason,
		StatusRawError:             rawError,
		Enabled:                    acc.Enabled,
		EnabledAction:              enabledAction,
		EnabledActionLabel:         enabledActionLabel,
		Available:                  acc.Enabled && statusCat == "normal" && credAvail == "usable",
		AccessTokenStatus:          atStatus,
		AccessTokenLabel:           atLabel,
		AccessTokenTone:            atTone,
		AccessTokenIssuedAt:        meta.AccessTokenIssuedAt,
		AccessTokenExpiresAt:       atExp,
		RefreshTokenStatus:         rtStatus,
		RefreshTokenLabel:          rtLabel,
		RefreshTokenTone:           rtTone,
		CanRefreshAccessToken:      canRefreshAT,
		CredentialAvailability:     credAvail,
		CredentialAvailabilityLbl:  credLabel,
		CredentialAvailabilityTone: credTone,
		RefreshTokenInvalidAt:      meta.RefreshTokenInvalidAt,
		LastTokenRefreshAt:         lastRefTs,
		LastTokenRefreshError:      lastTokenErrPtr,
		LastTokenRefreshErrorAt:    meta.LastRefreshErrAt,
		MemoryState:                memState,
		MemoryLabel:                memLabel,
		MemoryTone:                 memTone,
		MemoryCheckedAt:            memCheckedAt,
		MemoryOperationStatus:      memOpStatus,
		MemoryOperationLabel:       memOpLabel,
		MemoryOperationTone:        memOpTone,
		MemoryOperationError:       cleanErrorDisplay(acc.MemoryLastOpMessage),
		MemoryOperationAt:          memOpAt,
		MemoryClearStatus:          clearStatus,
		MemoryClearLabel:           clearLabel,
		MemoryClearTone:            clearTone,
		MemoryClearAt:              clearAt,
		MemoryClearedAt:            clearedAt,
		MemoryClearError:           cleanErrorDisplay(acc.MemoryClearMessage),
		MemoryActions:              memActions,
		QuotaRemaining:             meta.QuotaRemaining,
		QuotaUnknown:               meta.QuotaUnknown,
		QuotaUnlimited:             meta.QuotaUnlimited,
		QuotaState:                 quotaState,
		QuotaLabel:                 quotaLabel,
		QuotaResetAt:               meta.QuotaResetAt,
		GroupID:                    acc.GroupID,
		GroupName:                  groupName,
		Proxy:                      proxyStr,
		ProxyMode:                  proxyMode,
		ProxyGroupID:               acc.ProxyGroupID,
		ProxyLabel:                 proxyLabel,
		SuccessCount:               acc.SuccessCount,
		FailureCount:               acc.ErrorCount,
		ImageInflight:              inflight,
		UploadInflight:             acc.UploadInflight,
		CooldownKind:               cooldownKind,
		CooldownUntil:              cooldownUntil,
		CooldownReason:             cooldownReason,
		ImageCooldownUntil:         acc.ImageCooldownUntil,
		UploadCooldownUntil:        acc.UploadCooldownUntil,
		DailyImageDate:             acc.DailyImageDate,
		DailyImageCount:            dailyCount,
		LastRemoteCheckResult:      meta.LastRemoteCheckRes,
		LastRemoteCheckAttemptAt:   meta.LastRemoteAttemptAt,
		LastRemoteCheckedAt:        lastSyncedTs,
		CreatedAt:                  &createdTs,
		LastUsedAt:                 lastUsedTs,
	}
}

func (s *Service) ProjectDetail(acc database.UpstreamAccount) AccountDetail {
	row := s.ProjectRow(acc, s.groupNameMap(), s.proxyGroupNameMap())
	meta := parseMeta(acc.MetadataJSON)
	proxyVal := row.Proxy
	if acc.ProxyMode == "custom" {
		proxyVal = acc.ProxyURL
	}
	return AccountDetail{
		AccountRow: row,
		Configuration: map[string]any{
			"type":        row.Plan,
			"source_type": row.Source,
			"quota":       row.QuotaRemaining,
			"proxy":       proxyVal,
			"group_id":    row.GroupID,
		},
		Diagnostics: map[string]any{
			"remote_check_error":    cleanErrorDisplay(acc.LastError),
			"refresh_error":         cleanErrorDisplay(meta.LastRefreshErr),
			"token_refresh_error":   cleanErrorDisplay(acc.RefreshTokenInvalidMsg),
			"last_invalid_at":       meta.LastInvalidAt,
			"last_refresh_error_at": meta.LastRefreshErrAt,
			"last_token_refresh_at": row.LastTokenRefreshAt,
		},
	}
}

func (s *Service) List(page, pageSize int, keyword, status, groupID, memoryState string) (items []AccountRow, total int, allTotal int, err error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 500
	}
	if pageSize > 500 {
		pageSize = 500
	}
	var all []database.UpstreamAccount
	if err = s.db.Order("id desc").Find(&all).Error; err != nil {
		return nil, 0, 0, err
	}
	allTotal = len(all)
	groups := s.groupNameMap()
	proxyGroups := s.proxyGroupNameMap()

	filtered := make([]AccountRow, 0, len(all))
	for _, acc := range all {
		row := s.ProjectRow(acc, groups, proxyGroups)
		if matchesFilters(row, keyword, status, groupID, memoryState) {
			filtered = append(filtered, row)
		}
	}
	total = len(filtered)
	start := (page - 1) * pageSize
	if start >= total {
		return []AccountRow{}, total, allTotal, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return filtered[start:end], total, allTotal, nil
}

func matchesFilters(row AccountRow, keyword, status, groupID, memoryState string) bool {
	if kw := strings.ToLower(strings.TrimSpace(keyword)); kw != "" {
		if !strings.Contains(strings.ToLower(row.Email), kw) &&
			!strings.Contains(strings.ToLower(row.ID), kw) &&
			!strings.Contains(strings.ToLower(row.UserID), kw) &&
			!strings.Contains(strings.ToLower(row.Plan), kw) {
			return false
		}
	}
	if st := strings.TrimSpace(status); st != "" && st != "all" {
		if row.StatusCategory != st && row.BackendStatus != st {
			return false
		}
	}
	if gid := strings.TrimSpace(groupID); gid != "" && gid != "all" {
		if gid == "__ungrouped__" {
			if row.GroupID != "" {
				return false
			}
		} else if row.GroupID != gid {
			return false
		}
	}
	if ms := strings.TrimSpace(memoryState); ms != "" && ms != "all" {
		if row.MemoryState != ms {
			return false
		}
	}
	return true
}

func (s *Service) GetByID(idStr string) (database.UpstreamAccount, error) {
	id, err := parseAccountID(idStr)
	if err != nil {
		return database.UpstreamAccount{}, ErrNotFound
	}
	var acc database.UpstreamAccount
	if err := s.db.First(&acc, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return database.UpstreamAccount{}, ErrNotFound
		}
		return database.UpstreamAccount{}, err
	}
	return acc, nil
}

func (s *Service) FindByAccessToken(at string) (*database.UpstreamAccount, error) {
	trimmed := strings.TrimSpace(at)
	if trimmed == "" {
		return nil, nil
	}
	var candidates []database.UpstreamAccount
	if err := s.db.Where("access_token_hash = ?", AccessTokenDigest(trimmed)).Find(&candidates).Error; err != nil {
		return nil, err
	}
	for i := range candidates {
		if candidates[i].AccessToken == trimmed {
			return &candidates[i], nil
		}
	}
	return nil, nil
}

type ImportInput struct {
	AccessToken  string
	RefreshToken string
	IDToken      string
	Email        string
	UserID       string
	PlanType     string
	SourceType   string
	Status       string
	Quota        *int
	Proxy        string
	GroupID      string
}

type ImportResult struct {
	Added        int                    `json:"added"`
	Skipped      int                    `json:"skipped"`
	Synced       int                    `json:"synced"`
	UpdatedIDs   []string               `json:"updated_ids"`
	RemovedIDs   []string               `json:"removed_ids"`
	Errors       []MutationError        `json:"errors"`
	Events       []OperationEvent       `json:"events"`
	Items        []AccountRow           `json:"items"`
	StatusLabel  string                 `json:"status_label"`
	Tone         string                 `json:"tone"`
	Message      string                 `json:"message"`
	SummaryItems []OperationSummaryItem `json:"summary_items"`
}

func (s *Service) ImportAccounts(ctx context.Context, inputs []ImportInput, targetGroupID *string, syncAfter bool, returnItems bool) (ImportResult, error) {
	if targetGroupID != nil && strings.TrimSpace(*targetGroupID) != "" {
		var grp database.AccountGroup
		if err := s.db.Where("id = ?", strings.TrimSpace(*targetGroupID)).First(&grp).Error; err != nil {
			return ImportResult{}, fmt.Errorf("%w: target group not found", ErrValidation)
		}
	}

	res := ImportResult{
		UpdatedIDs: []string{},
		RemovedIDs: []string{},
		Errors:     []MutationError{},
		Events:     []OperationEvent{},
		Items:      []AccountRow{},
	}
	var touched []database.UpstreamAccount
	seq := 0
	now := time.Now().UTC()
	appendFailure := func(action, accountID, label, code, message string) {
		cleanMessage := strings.TrimSpace(message)
		if cleanMessage == "" {
			cleanMessage = "操作失败"
		}
		res.Errors = append(res.Errors, MutationError{ID: accountID, Code: code, Message: cleanMessage})
		seq++
		res.Events = append(res.Events, OperationEvent{
			Sequence:     seq,
			Timestamp:    time.Now().UTC().Format(time.RFC3339),
			AccountID:    accountID,
			AccountLabel: label,
			Action:       action,
			Status:       "failed",
			Tone:         "danger",
			Message:      cleanMessage,
		})
	}

	for _, in := range inputs {
		at := strings.TrimSpace(in.AccessToken)
		if at == "" {
			res.Skipped++
			continue
		}
		claims := oauth.ParseJWTClaims(at)
		email := strings.TrimSpace(in.Email)
		if email == "" {
			email = claims.Email
		}
		uid := strings.TrimSpace(in.UserID)
		if uid == "" {
			uid = claims.UserID
		}
		plan := strings.TrimSpace(in.PlanType)
		if plan == "" {
			plan = claims.PlanType
		}
		if plan == "" {
			plan = "free"
		}
		gid := strings.TrimSpace(in.GroupID)
		if targetGroupID != nil {
			gid = strings.TrimSpace(*targetGroupID)
		}
		pmode, pgid, purl := parseProxySpec(in.Proxy)

		existing, err := s.FindByAccessToken(at)
		if err != nil {
			appendFailure("import_account", "", email, "db_error", err.Error())
			continue
		}
		if existing != nil {
			changed := false
			if strings.TrimSpace(existing.DeviceID) == "" {
				existing.DeviceID = uuid.NewString()
				changed = true
			}
			if in.RefreshToken != "" && existing.RefreshToken != in.RefreshToken {
				existing.RefreshToken = in.RefreshToken
				existing.RefreshTokenInvalid = false
				changed = true
			}
			if in.IDToken != "" && existing.IDToken != in.IDToken {
				existing.IDToken = in.IDToken
				changed = true
			}
			if gid != "" && existing.GroupID != gid {
				existing.GroupID = gid
				changed = true
			}
			if changed {
				existing.UpdatedAt = now
				if err := s.savePreservingCooldown(existing); err != nil {
					appendFailure("import_account", formatAccountID(existing.ID), email, "update_failed", err.Error())
				} else {
					res.UpdatedIDs = append(res.UpdatedIDs, formatAccountID(existing.ID))
					touched = append(touched, *existing)
				}
			} else {
				res.Skipped++
			}
			continue
		}

		meta := AccountMetadata{
			SourceType:   in.SourceType,
			QuotaUnknown: in.Quota == nil,
		}
		if meta.SourceType == "" {
			meta.SourceType = "web"
		}
		if in.Quota != nil {
			meta.QuotaRemaining = *in.Quota
			meta.QuotaUnknown = false
		}
		if claims.IssuedAt != nil {
			ts := claims.IssuedAt.Unix()
			meta.AccessTokenIssuedAt = &ts
		}
		status := normalizeStatusToInternal(in.Status)
		enabled := status != "disabled"
		acc := database.UpstreamAccount{
			AccountUID:      uid,
			Email:           email,
			PlanType:        plan,
			GroupID:         gid,
			AccessToken:     at,
			AccessTokenHash: AccessTokenDigest(at),
			RefreshToken:    strings.TrimSpace(in.RefreshToken),
			IDToken:         strings.TrimSpace(in.IDToken),
			DeviceID:        uuid.NewString(),
			Enabled:         enabled,
			Status:          status,
			TokenExpiresAt:  claims.ExpiresAt,
			ProxyMode:       pmode,
			ProxyGroupID:    pgid,
			ProxyURL:        purl,
			MemoryState:     "unknown",
			MetadataJSON:    marshalMeta(meta),
			Version:         1,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := s.db.Create(&acc).Error; err != nil {
			appendFailure("import_account", "", email, "create_failed", err.Error())
			continue
		}
		res.Added++
		res.UpdatedIDs = append(res.UpdatedIDs, formatAccountID(acc.ID))
		touched = append(touched, acc)
		seq++
		res.Events = append(res.Events, OperationEvent{
			Sequence:     seq,
			Timestamp:    now.Format(time.RFC3339),
			AccountID:    formatAccountID(acc.ID),
			AccountLabel: email,
			Action:       "import_account",
			Status:       "success",
			Tone:         "success",
			Message:      "账号已保存",
		})
	}

	if syncAfter && len(touched) > 0 && s.getUpstreamOps() != nil {
		for i := range touched {
			if err := s.syncOne(ctx, &touched[i]); err == nil {
				res.Synced++
			} else {
				appendFailure(
					"sync_account",
					formatAccountID(touched[i].ID),
					touched[i].Email,
					"sync_failed",
					err.Error(),
				)
			}
		}
	}

	if returnItems {
		groups := s.groupNameMap()
		proxyGroups := s.proxyGroupNameMap()
		for _, a := range touched {
			res.Items = append(res.Items, s.ProjectRow(a, groups, proxyGroups))
		}
	}

	res.StatusLabel = "已完成"
	res.Tone = "success"
	res.Message = fmt.Sprintf("新增 %d，跳过 %d，同步 %d", res.Added, res.Skipped, res.Synced)
	res.SummaryItems = []OperationSummaryItem{
		{Key: "added", Label: "新增", Value: res.Added},
		{Key: "skipped", Label: "跳过", Value: res.Skipped},
		{Key: "synced", Label: "已同步", Value: res.Synced},
	}
	if len(res.Errors) > 0 {
		res.StatusLabel = "部分完成"
		res.Tone = "warning"
		if res.Added+res.Skipped+res.Synced == 0 {
			res.StatusLabel = "失败"
			res.Tone = "danger"
		}
		res.Message = fmt.Sprintf("新增 %d，跳过 %d，同步 %d，失败 %d", res.Added, res.Skipped, res.Synced, len(res.Errors))
		res.SummaryItems = append(res.SummaryItems, OperationSummaryItem{
			Key: "failed", Label: "失败", Value: len(res.Errors), Tone: "danger",
		})
	}
	return res, nil
}

func normalizeStatusToInternal(s string) string {
	switch strings.TrimSpace(s) {
	case "禁用", "disabled":
		return "disabled"
	case "限流", "limited":
		return "limited"
	case "异常", "abnormal":
		return "abnormal"
	default:
		return "active"
	}
}

func parseProxySpec(raw string) (mode, groupID, customURL string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", ""
	}
	if strings.EqualFold(trimmed, "direct") {
		return "direct", "", ""
	}
	if strings.HasPrefix(trimmed, "group:") {
		return "group", strings.TrimPrefix(trimmed, "group:"), ""
	}
	return "custom", "", trimmed
}

func (s *Service) ResolveSelection(scope *SelectionScope, explicitIDs []string, accessTokens []string, defaultAll bool) ([]database.UpstreamAccount, []MutationError) {
	var all []database.UpstreamAccount
	_ = s.db.Order("id desc").Find(&all).Error

	byID := make(map[string]database.UpstreamAccount, len(all))
	for _, a := range all {
		byID[formatAccountID(a.ID)] = a
	}

	var errs []MutationError
	if scope != nil {
		excluded := map[string]struct{}{}
		for _, ex := range scope.ExcludedAccountIDs {
			excluded[strings.TrimSpace(ex)] = struct{}{}
		}
		switch scope.Mode {
		case "all":
			out := make([]database.UpstreamAccount, 0, len(all))
			for _, a := range all {
				if _, ex := excluded[formatAccountID(a.ID)]; !ex {
					out = append(out, a)
				}
			}
			return out, errs
		case "filter":
			groups := s.groupNameMap()
			proxyGroups := s.proxyGroupNameMap()
			out := make([]database.UpstreamAccount, 0)
			for _, a := range all {
				if _, ex := excluded[formatAccountID(a.ID)]; ex {
					continue
				}
				row := s.ProjectRow(a, groups, proxyGroups)
				if matchesFilters(row, scope.Keyword, scope.Status, scope.GroupID, scope.MemoryState) {
					out = append(out, a)
				}
			}
			return out, errs
		default: // explicit
			out := make([]database.UpstreamAccount, 0, len(scope.AccountIDs))
			for _, id := range scope.AccountIDs {
				if _, ex := excluded[id]; ex {
					continue
				}
				if a, ok := byID[id]; ok {
					out = append(out, a)
				} else {
					errs = append(errs, MutationError{ID: id, Code: "not_found", Message: "账号不存在"})
				}
			}
			return out, errs
		}
	}

	if len(explicitIDs) > 0 || len(accessTokens) > 0 {
		seen := map[uint64]struct{}{}
		out := make([]database.UpstreamAccount, 0)
		for _, id := range explicitIDs {
			if a, ok := byID[id]; ok {
				if _, dup := seen[a.ID]; !dup {
					seen[a.ID] = struct{}{}
					out = append(out, a)
				}
			} else {
				errs = append(errs, MutationError{ID: id, Code: "not_found", Message: "账号不存在"})
			}
		}
		for _, at := range accessTokens {
			a, _ := s.FindByAccessToken(at)
			if a != nil {
				if _, dup := seen[a.ID]; !dup {
					seen[a.ID] = struct{}{}
					out = append(out, *a)
				}
			} else {
				errs = append(errs, MutationError{Code: "not_found", Message: "Access Token 对应账号不存在"})
			}
		}
		return out, errs
	}

	if defaultAll {
		return all, errs
	}
	return []database.UpstreamAccount{}, errs
}

func (s *Service) registerProgress(total int, stage, stageLabel string) (string, *OperationProgress) {
	pid := "op_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	p := &OperationProgress{
		Total:        total,
		Processed:    0,
		Done:         false,
		Stage:        stage,
		StageLabel:   stageLabel,
		Events:       []OperationEvent{},
		StatusLabel:  stageLabel,
		Tone:         "info",
		Message:      stageLabel,
		SummaryItems: []OperationSummaryItem{},
		UpdatedAt:    time.Now().UTC(),
	}
	s.progMu.Lock()
	// Prune old progress records (> 1 hour)
	cutoff := time.Now().UTC().Add(-time.Hour)
	for k, v := range s.progress {
		if v.Done && v.UpdatedAt.Before(cutoff) {
			delete(s.progress, k)
		}
	}
	s.progress[pid] = p
	s.progMu.Unlock()
	return pid, p
}

func (s *Service) GetProgress(progressID string) (*OperationProgress, bool) {
	s.progMu.RLock()
	defer s.progMu.RUnlock()
	p, ok := s.progress[progressID]
	if !ok {
		return nil, false
	}
	cp := *p
	cp.Events = make([]OperationEvent, len(p.Events))
	copy(cp.Events, p.Events)
	cp.SummaryItems = make([]OperationSummaryItem, len(p.SummaryItems))
	copy(cp.SummaryItems, p.SummaryItems)
	return &cp, true
}

func mutationErrorSummary(errs []MutationError) string {
	parts := make([]string, 0, len(errs))
	seen := map[string]struct{}{}
	for _, item := range errs {
		message := strings.TrimSpace(item.Message)
		if message == "" {
			message = strings.TrimSpace(item.Code)
		}
		if message == "" {
			continue
		}
		if _, ok := seen[message]; ok {
			continue
		}
		seen[message] = struct{}{}
		parts = append(parts, message)
	}
	return strings.Join(parts, "; ")
}

func (s *Service) DeleteAsync(targets []database.UpstreamAccount, admissionErrors ...MutationError) (string, []string) {
	ids := make([]string, 0, len(targets))
	uintIDs := make([]uint64, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
		uintIDs = append(uintIDs, t.ID)
	}
	total := len(targets) + len(admissionErrors)
	pid, p := s.registerProgress(total, "delete_accounts", "删除账号")
	p.Processed = len(admissionErrors)
	go func() {
		now := time.Now().UTC()
		removed := 0
		removedIDs := []string{}
		errs := append([]MutationError{}, admissionErrors...)
		events := OperationErrorEvents("delete_account", admissionErrors, 0, now)
		var operationErr error
		if len(uintIDs) > 0 {
			if err := s.db.Where("id IN ?", uintIDs).Delete(&database.UpstreamAccount{}).Error; err != nil {
				operationErr = err
				errs = append(errs, MutationError{Code: "delete_failed", Message: err.Error()})
				for _, t := range targets {
					events = append(events, OperationEvent{
						Sequence:     len(events) + 1,
						Timestamp:    now.Format(time.RFC3339),
						AccountID:    formatAccountID(t.ID),
						AccountLabel: t.Email,
						Action:       "delete_account",
						Status:       "failed",
						Tone:         "danger",
						Message:      err.Error(),
					})
				}
			} else {
				removed = len(uintIDs)
				removedIDs = ids
				for _, t := range targets {
					events = append(events, OperationEvent{
						Sequence:     len(events) + 1,
						Timestamp:    now.Format(time.RFC3339),
						AccountID:    formatAccountID(t.ID),
						AccountLabel: t.Email,
						Action:       "delete_account",
						Status:       "success",
						Tone:         "success",
						Message:      "已删除账号",
					})
				}
			}
		}
		statusLabel, tone := "已完成", "success"
		message := fmt.Sprintf("已删除 %d 个账号", removed)
		if operationErr != nil || (len(errs) > 0 && removed == 0) {
			statusLabel, tone = "失败", "danger"
		} else if len(errs) > 0 {
			statusLabel, tone = "部分完成", "warning"
		}
		if len(errs) > 0 {
			message = fmt.Sprintf("已删除 %d 个账号，失败 %d 个", removed, len(errs))
		}
		if operationErr != nil {
			message = fmt.Sprintf("删除账号失败：%s", operationErr.Error())
		}
		var errorText *string
		if operationErr != nil || (len(errs) > 0 && removed == 0) {
			summary := mutationErrorSummary(errs)
			if summary == "" && operationErr != nil {
				summary = operationErr.Error()
			}
			if summary != "" {
				errorText = &summary
			}
		}
		summaryItems := []OperationSummaryItem{{Key: "removed", Label: "已删除", Value: removed}}
		if len(errs) > 0 {
			summaryItems = append(summaryItems, OperationSummaryItem{Key: "failed", Label: "失败", Value: len(errs), Tone: "danger"})
		}
		s.progMu.Lock()
		p.Processed = total
		p.Done = true
		p.Stage = "completed"
		p.StageLabel = "完成"
		p.StatusLabel = statusLabel
		p.Tone = tone
		p.Error = errorText
		p.Message = message
		p.Events = events
		p.SummaryItems = summaryItems
		p.Result = map[string]any{
			"removed":     removed,
			"updated_ids": []string{},
			"removed_ids": removedIDs,
			"errors":      errs,
			"events":      events,
			"items":       []AccountRow{},
		}
		p.UpdatedAt = time.Now().UTC()
		s.progMu.Unlock()
	}()
	return pid, ids
}

func (s *Service) BatchUpdateAsync(targets []database.UpstreamAccount, statusStr string, admissionErrors ...MutationError) (string, []string) {
	ids := make([]string, 0, len(targets))
	uintIDs := make([]uint64, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
		uintIDs = append(uintIDs, t.ID)
	}
	internalStatus := normalizeStatusToInternal(statusStr)
	enabled := internalStatus != "disabled"
	total := len(targets) + len(admissionErrors)
	pid, p := s.registerProgress(total, "save_accounts", "更新账号状态")
	p.Processed = len(admissionErrors)

	go func() {
		now := time.Now().UTC()
		updates := map[string]any{
			"status":     internalStatus,
			"enabled":    enabled,
			"updated_at": now,
		}
		if internalStatus == "active" {
			updates["rate_limited_until"] = nil
			updates["status_reason"] = ""
			updates["last_error"] = ""
		}
		updated := 0
		errs := append([]MutationError{}, admissionErrors...)
		events := OperationErrorEvents("batch_update", admissionErrors, 0, now)
		var operationErr error
		if len(uintIDs) > 0 {
			if err := s.db.Model(&database.UpstreamAccount{}).Where("id IN ?", uintIDs).Updates(updates).Error; err != nil {
				operationErr = err
				errs = append(errs, MutationError{Code: "update_failed", Message: err.Error()})
				for _, t := range targets {
					events = append(events, OperationEvent{
						Sequence:     len(events) + 1,
						Timestamp:    now.Format(time.RFC3339),
						AccountID:    formatAccountID(t.ID),
						AccountLabel: t.Email,
						Action:       "batch_update",
						Status:       "failed",
						Tone:         "danger",
						Message:      err.Error(),
					})
				}
			} else {
				updated = len(uintIDs)
				for _, t := range targets {
					events = append(events, OperationEvent{
						Sequence:     len(events) + 1,
						Timestamp:    now.Format(time.RFC3339),
						AccountID:    formatAccountID(t.ID),
						AccountLabel: t.Email,
						Action:       "batch_update",
						Status:       "success",
						Tone:         "success",
						Message:      "状态已更新为 " + statusStr,
					})
				}
			}
		}
		statusLabel, tone := "已完成", "success"
		message := fmt.Sprintf("已更新 %d 个账号", updated)
		if operationErr != nil || (len(errs) > 0 && updated == 0) {
			statusLabel, tone = "失败", "danger"
		} else if len(errs) > 0 {
			statusLabel, tone = "部分完成", "warning"
		}
		if len(errs) > 0 {
			message = fmt.Sprintf("已更新 %d 个账号，失败 %d 个", updated, len(errs))
		}
		if operationErr != nil {
			message = fmt.Sprintf("更新账号状态失败：%s", operationErr.Error())
		}
		var errorText *string
		if operationErr != nil || (len(errs) > 0 && updated == 0) {
			summary := mutationErrorSummary(errs)
			if summary == "" && operationErr != nil {
				summary = operationErr.Error()
			}
			if summary != "" {
				errorText = &summary
			}
		}
		summaryItems := []OperationSummaryItem{{Key: "updated", Label: "已更新", Value: updated}}
		if len(errs) > 0 {
			summaryItems = append(summaryItems, OperationSummaryItem{Key: "failed", Label: "失败", Value: len(errs), Tone: "danger"})
		}
		s.progMu.Lock()
		p.Processed = total
		p.Done = true
		p.Stage = "completed"
		p.StageLabel = "完成"
		p.StatusLabel = statusLabel
		p.Tone = tone
		p.Error = errorText
		p.Message = message
		p.Events = events
		p.SummaryItems = summaryItems
		p.Result = map[string]any{
			"updated":     updated,
			"removed":     0,
			"updated_ids": ids,
			"removed_ids": []string{},
			"errors":      errs,
			"events":      events,
			"items":       []AccountRow{},
		}
		p.UpdatedAt = time.Now().UTC()
		s.progMu.Unlock()
	}()
	return pid, ids
}

func (s *Service) RefreshAccessTokenAsync(targets []database.UpstreamAccount, admissionErrors ...MutationError) (string, []string) {
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
	}
	total := len(targets) + len(admissionErrors)
	pid, p := s.registerProgress(total, "running", "刷新 Access Token")
	p.Processed = len(admissionErrors)
	conc := s.settingsSvc.Get().AccountProcessingConcurrency
	if conc < 1 {
		conc = 10
	}

	go func() {
		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup
		var mu sync.Mutex
		refreshed, skipped := 0, 0
		updatedIDs := []string{}
		errs := append([]MutationError{}, admissionErrors...)
		events := OperationErrorEvents("refresh_access_token", admissionErrors, 0, time.Now().UTC())
		updatedAccounts := []database.UpstreamAccount{}

		for _, acc := range targets {
			wg.Add(1)
			go func(a database.UpstreamAccount) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				lock := s.identityLock(a.Email, a.ID)
				lock.Lock()
				defer lock.Unlock()

				// Double-check inside the identity lock: a concurrent
				// refresh (401 inline, lifecycle, or a same-email sibling
				// row) may already have rotated the token.
				snapshotAT := a.AccessToken
				if current, err := s.GetByID(formatAccountID(a.ID)); err == nil {
					a = current
				}
				if a.AccessToken != "" && a.AccessToken != snapshotAT {
					mu.Lock()
					refreshed++
					updatedIDs = append(updatedIDs, formatAccountID(a.ID))
					updatedAccounts = append(updatedAccounts, a)
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: time.Now().UTC().Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "refresh_access_token", Status: "success", Tone: "success", Message: "Access Token 已由并发刷新更新",
					})
					mu.Unlock()
					s.bumpProgress(p)
					return
				}
				if adopted, ok := s.adoptSiblingToken(a, snapshotAT); ok {
					a = adopted
					mu.Lock()
					refreshed++
					updatedIDs = append(updatedIDs, formatAccountID(a.ID))
					updatedAccounts = append(updatedAccounts, a)
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: time.Now().UTC().Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "refresh_access_token", Status: "success", Tone: "success", Message: "Access Token 已由同邮箱账号刷新更新",
					})
					mu.Unlock()
					s.bumpProgress(p)
					return
				}

				if strings.TrimSpace(a.RefreshToken) == "" {
					mu.Lock()
					skipped++
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: time.Now().UTC().Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "refresh_access_token", Status: "skipped", Tone: "warning", Message: "缺少 Refresh Token",
					})
					mu.Unlock()
					s.bumpProgress(p)
					return
				}

				proxyURL := s.resolveAccountProxy(a)
				cfg := s.settingsSvc.Get()
				tok, terminal, err := s.refreshToken()(context.Background(), a.RefreshToken, proxyURL, cfg.ProxyRuntime.SkipSSLVerify)
				now := time.Now().UTC()
				if err != nil {
					if terminal {
						a.RefreshTokenInvalid = true
					}
					a.RefreshTokenInvalidMsg = err.Error()
					a.UpdatedAt = now
					_ = s.persistTokenFields(a)
					mu.Lock()
					errs = append(errs, MutationError{ID: formatAccountID(a.ID), Code: "refresh_failed", Message: err.Error()})
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "refresh_access_token", Status: "failed", Tone: "danger", Message: err.Error(),
					})
					mu.Unlock()
					s.bumpProgress(p)
					return
				}

				applyRefreshedToken(&a, tok)
				_ = s.persistTokenFields(a)

				mu.Lock()
				refreshed++
				updatedIDs = append(updatedIDs, formatAccountID(a.ID))
				updatedAccounts = append(updatedAccounts, a)
				events = append(events, OperationEvent{
					Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
					AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
					Action: "refresh_access_token", Status: "success", Tone: "success", Message: "Access Token 刷新成功",
				})
				mu.Unlock()
				s.bumpProgress(p)
			}(acc)
		}
		wg.Wait()

		groups := s.groupNameMap()
		pgs := s.proxyGroupNameMap()
		rows := make([]AccountRow, 0, len(updatedAccounts))
		for _, a := range updatedAccounts {
			rows = append(rows, s.ProjectRow(a, groups, pgs))
		}
		tone, label := "success", "已完成"
		if len(errs) > 0 {
			if refreshed+skipped == 0 {
				tone, label = "danger", "失败"
			} else {
				tone, label = "warning", "部分完成"
			}
		}
		var errorText *string
		if len(errs) > 0 && refreshed+skipped == 0 {
			if summary := mutationErrorSummary(errs); summary != "" {
				errorText = &summary
			}
		}
		s.progMu.Lock()
		p.Done = true
		p.Stage = "completed"
		p.StageLabel = "完成"
		p.StatusLabel = label
		p.Tone = tone
		p.Error = errorText
		p.Processed = total
		p.Message = fmt.Sprintf("成功刷新 %d，跳过 %d，失败 %d", refreshed, skipped, len(errs))
		p.Events = events
		p.SummaryItems = []OperationSummaryItem{
			{Key: "refreshed", Label: "已刷新", Value: refreshed},
			{Key: "skipped", Label: "跳过", Value: skipped},
			{Key: "failed", Label: "失败", Value: len(errs), Tone: "danger"},
		}
		p.Result = map[string]any{
			"refreshed":   refreshed,
			"skipped":     skipped,
			"updated_ids": updatedIDs,
			"removed_ids": []string{},
			"errors":      errs,
			"events":      events,
			"items":       rows,
		}
		p.UpdatedAt = time.Now().UTC()
		s.progMu.Unlock()
	}()
	return pid, ids
}

func (s *Service) SyncAsync(targets []database.UpstreamAccount, legacyAlias bool, admissionErrors ...MutationError) (string, []string) {
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
	}
	total := len(targets) + len(admissionErrors)
	pid, p := s.registerProgress(total, "running", "同步账号与额度")
	p.Processed = len(admissionErrors)
	conc := s.settingsSvc.Get().AccountProcessingConcurrency
	if conc < 1 {
		conc = 10
	}

	go func() {
		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup
		var mu sync.Mutex
		synced, skipped := 0, 0
		updatedIDs := []string{}
		errs := append([]MutationError{}, admissionErrors...)
		events := OperationErrorEvents("sync_account", admissionErrors, 0, time.Now().UTC())
		updatedAccounts := []database.UpstreamAccount{}

		for _, acc := range targets {
			wg.Add(1)
			go func(a database.UpstreamAccount) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				err := s.syncOne(context.Background(), &a)
				now := time.Now().UTC()
				mu.Lock()
				if err != nil {
					errs = append(errs, MutationError{ID: formatAccountID(a.ID), Code: "sync_failed", Message: err.Error()})
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "sync_account", Status: "failed", Tone: "danger", Message: err.Error(),
					})
				} else {
					synced++
					updatedIDs = append(updatedIDs, formatAccountID(a.ID))
					updatedAccounts = append(updatedAccounts, a)
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "sync_account", Status: "success", Tone: "success", Message: "账号同步完成",
					})
				}
				mu.Unlock()
				s.bumpProgress(p)
			}(acc)
		}
		wg.Wait()

		groups := s.groupNameMap()
		pgs := s.proxyGroupNameMap()
		rows := make([]AccountRow, 0, len(updatedAccounts))
		for _, a := range updatedAccounts {
			rows = append(rows, s.ProjectRow(a, groups, pgs))
		}
		tone, label := "success", "已完成"
		if len(errs) > 0 {
			if synced == 0 {
				tone, label = "danger", "失败"
			} else {
				tone, label = "warning", "部分完成"
			}
		}
		var errorText *string
		if len(errs) > 0 && synced == 0 {
			if summary := mutationErrorSummary(errs); summary != "" {
				errorText = &summary
			}
		}
		result := map[string]any{
			"skipped":     skipped,
			"updated_ids": updatedIDs,
			"removed_ids": []string{},
			"errors":      errs,
			"events":      events,
			"items":       rows,
		}
		if legacyAlias {
			result["refreshed"] = synced
		} else {
			result["synced"] = synced
		}
		s.progMu.Lock()
		p.Done = true
		p.Stage = "completed"
		p.StageLabel = "完成"
		p.StatusLabel = label
		p.Tone = tone
		p.Error = errorText
		p.Processed = total
		p.Message = fmt.Sprintf("同步完成 %d，失败 %d", synced, len(errs))
		p.Events = events
		p.SummaryItems = []OperationSummaryItem{
			{Key: "synced", Label: "已同步", Value: synced},
			{Key: "failed", Label: "失败", Value: len(errs), Tone: "danger"},
		}
		p.Result = result
		p.UpdatedAt = time.Now().UTC()
		s.progMu.Unlock()
	}()
	return pid, ids
}

func (s *Service) syncOne(ctx context.Context, acc *database.UpstreamAccount) error {
	lock := s.identityLock(acc.Email, acc.ID)
	lock.Lock()
	defer lock.Unlock()

	ops := s.getUpstreamOps()
	now := time.Now().UTC()
	ts := now.Unix()
	meta := parseMeta(acc.MetadataJSON)
	meta.LastRemoteAttemptAt = &ts

	// Field-level updates only: cooldown/inflight/daily columns are owned
	// by image leases and must survive a sync from a stale snapshot.
	persist := func(updates map[string]any) error {
		updates["metadata_json"] = acc.MetadataJSON
		updates["updated_at"] = now
		return s.db.Model(&database.UpstreamAccount{}).Where("id = ?", acc.ID).Updates(updates).Error
	}
	// limited folds into the image cooldown track (quota reset when known,
	// else 15m), preserving any longer existing cooldown.
	limitedCooldown := func(updates map[string]any, resetAt *int64) {
		until := now.Add(15 * time.Minute).Unix()
		if resetAt != nil && *resetAt > until {
			until = *resetAt
		}
		var cur database.UpstreamAccount
		if err := s.db.Select("image_cooldown_until", "image_cooldown_streak").
			First(&cur, acc.ID).Error; err == nil {
			if cur.ImageCooldownUntil > until {
				until = cur.ImageCooldownUntil
			}
			if cur.ImageCooldownUntil <= now.Unix() {
				updates["image_cooldown_streak"] = cur.ImageCooldownStreak + 1
			}
		}
		updates["image_cooldown_until"] = until
		updates["cooldown_reason"] = "image_quota"
		updates["rate_limited_until"] = nil
	}

	if ops == nil {
		claims := oauth.ParseJWTClaims(acc.AccessToken)
		if claims.Email != "" {
			acc.Email = claims.Email
		}
		if claims.PlanType != "" {
			acc.PlanType = claims.PlanType
		}
		acc.TokenExpiresAt = claims.ExpiresAt
		acc.LastSyncedAt = &now
		acc.MetadataJSON = marshalMeta(meta)
		acc.UpdatedAt = now
		return persist(map[string]any{
			"email": acc.Email, "plan_type": acc.PlanType,
			"token_expires_at": acc.TokenExpiresAt, "last_synced_at": acc.LastSyncedAt,
		})
	}

	proxyURL := s.resolveAccountProxy(*acc)
	outcome := ops.SyncAccount(ctx, *acc, proxyURL)
	if outcome.Error != "" {
		cleanError := cleanErrorDisplay(outcome.Error)
		acc.LastError = cleanError
		acc.StatusReason = cleanError
		meta.LastRemoteCheckRes = "failed"
		acc.MetadataJSON = marshalMeta(meta)
		acc.UpdatedAt = now
		updates := map[string]any{
			"last_error": cleanError, "status_reason": cleanError,
		}
		switch outcome.Status {
		case "limited", "限流":
			acc.Status = "active"
			updates["status"] = "active"
			limitedCooldown(updates, outcome.QuotaResetAt)
		case "":
			// keep stored status
		default:
			acc.Status = outcome.Status
			updates["status"] = outcome.Status
		}
		_ = persist(updates)
		return errors.New(cleanError)
	}
	if outcome.Email != "" {
		acc.Email = outcome.Email
	}
	if outcome.UserID != "" {
		acc.AccountUID = outcome.UserID
	}
	if outcome.AccountID != "" {
		acc.WorkspaceID = outcome.AccountID
	}
	if outcome.PlanType != "" {
		acc.PlanType = outcome.PlanType
	}
	meta.QuotaRemaining = outcome.QuotaRemaining
	meta.QuotaUnknown = outcome.QuotaUnknown
	meta.QuotaUnlimited = outcome.QuotaUnlimited
	meta.QuotaResetAt = outcome.QuotaResetAt
	meta.LastRemoteCheckRes = "ok"
	acc.LastError = ""
	acc.StatusReason = ""
	acc.LastSyncedAt = &now
	acc.MetadataJSON = marshalMeta(meta)
	acc.UpdatedAt = now
	updates := map[string]any{
		"email": acc.Email, "account_uid": acc.AccountUID,
		"workspace_id": acc.WorkspaceID, "plan_type": acc.PlanType,
		"last_error": "", "status_reason": "", "last_synced_at": acc.LastSyncedAt,
	}
	switch outcome.Status {
	case "limited", "限流":
		acc.Status = "active"
		updates["status"] = "active"
		limitedCooldown(updates, outcome.QuotaResetAt)
	case "":
		acc.Status = "active"
		updates["status"] = "active"
	default:
		acc.Status = outcome.Status
		updates["status"] = outcome.Status
	}
	return persist(updates)
}

func (s *Service) ManageMemoryAsync(targets []database.UpstreamAccount, action string, admissionErrors ...MutationError) (string, []string) {
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
	}
	total := len(targets) + len(admissionErrors)
	pid, p := s.registerProgress(total, "running", "执行账号记忆操作")
	p.Processed = len(admissionErrors)
	conc := s.settingsSvc.Get().AccountProcessingConcurrency
	if conc < 1 {
		conc = 10
	}

	go func() {
		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup
		var mu sync.Mutex
		confirmed, pending, skipped := 0, 0, 0
		updatedIDs := []string{}
		errs := append([]MutationError{}, admissionErrors...)
		events := OperationErrorEvents("memory_"+action, admissionErrors, 0, time.Now().UTC())
		updatedAccounts := []database.UpstreamAccount{}

		for _, acc := range targets {
			wg.Add(1)
			go func(a database.UpstreamAccount) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				lock := s.identityLock(a.Email, a.ID)
				lock.Lock()
				defer lock.Unlock()

				ops := s.getUpstreamOps()
				now := time.Now().UTC()
				var out UpstreamMemoryOutcome
				if ops == nil {
					out = UpstreamMemoryOutcome{Error: "上游记忆客户端未就绪"}
				} else {
					out = ops.ManageMemory(context.Background(), a, action, s.resolveAccountProxy(a))
				}

				if action == "clear" {
					a.MemoryClearAttemptedAt = &now
					if out.Error != "" {
						a.MemoryClearStatus = "failed"
						a.MemoryClearMessage = out.Error
					} else if out.Pending {
						a.MemoryClearStatus = "pending"
						a.MemoryClearMessage = ""
					} else {
						a.MemoryClearStatus = "verified"
						a.MemoryClearMessage = ""
						a.MemoryClearSucceededAt = &now
					}
				} else {
					a.MemoryLastOp = action
					a.MemoryLastOpAt = &now
					if out.Error != "" {
						a.MemoryLastOpStatus = "failed"
						a.MemoryLastOpMessage = out.Error
					} else if out.Pending {
						a.MemoryLastOpStatus = "pending"
						a.MemoryLastOpMessage = ""
					} else {
						a.MemoryLastOpStatus = "verified"
						a.MemoryLastOpMessage = ""
						if out.State == "enabled" || out.State == "disabled" {
							a.MemoryState = out.State
							a.MemoryConfirmedAt = &now
						}
					}
				}
				a.UpdatedAt = now
				a.Version++
				_ = s.savePreservingCooldown(&a)

				mu.Lock()
				if out.Error != "" {
					errs = append(errs, MutationError{ID: formatAccountID(a.ID), Code: "memory_failed", Message: out.Error})
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "memory_" + action, Status: "failed", Tone: "danger", Message: out.Error,
					})
				} else if out.Pending {
					pending++
					updatedIDs = append(updatedIDs, formatAccountID(a.ID))
					updatedAccounts = append(updatedAccounts, a)
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "memory_" + action, Status: "info", Tone: "warning", Message: "已提交，待验证",
					})
				} else {
					confirmed++
					updatedIDs = append(updatedIDs, formatAccountID(a.ID))
					updatedAccounts = append(updatedAccounts, a)
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "memory_" + action, Status: "success", Tone: "success", Message: "记忆操作已确认",
					})
				}
				mu.Unlock()
				s.bumpProgress(p)
			}(acc)
		}
		wg.Wait()

		groups := s.groupNameMap()
		pgs := s.proxyGroupNameMap()
		rows := make([]AccountRow, 0, len(updatedAccounts))
		for _, a := range updatedAccounts {
			rows = append(rows, s.ProjectRow(a, groups, pgs))
		}
		tone, label := "success", "已完成"
		if len(errs) > 0 {
			if confirmed+pending == 0 {
				tone, label = "danger", "失败"
			} else {
				tone, label = "warning", "部分完成"
			}
		}
		var errorText *string
		if len(errs) > 0 && confirmed+pending == 0 {
			if summary := mutationErrorSummary(errs); summary != "" {
				errorText = &summary
			}
		}
		s.progMu.Lock()
		p.Done = true
		p.Stage = "completed"
		p.StageLabel = "完成"
		p.StatusLabel = label
		p.Tone = tone
		p.Error = errorText
		p.Processed = total
		p.Message = fmt.Sprintf("确认 %d，待验证 %d，失败 %d", confirmed, pending, len(errs))
		p.Events = events
		p.SummaryItems = []OperationSummaryItem{
			{Key: "confirmed", Label: "已确认", Value: confirmed},
			{Key: "pending", Label: "待验证", Value: pending, Tone: "warning"},
			{Key: "failed", Label: "失败", Value: len(errs), Tone: "danger"},
		}
		p.Result = map[string]any{
			"confirmed":   confirmed,
			"pending":     pending,
			"skipped":     skipped,
			"updated_ids": updatedIDs,
			"removed_ids": []string{},
			"errors":      errs,
			"events":      events,
			"items":       rows,
		}
		p.UpdatedAt = time.Now().UTC()
		s.progMu.Unlock()
	}()
	return pid, ids
}

func (s *Service) bumpProgress(p *OperationProgress) {
	s.progMu.Lock()
	p.Processed++
	p.UpdatedAt = time.Now().UTC()
	s.progMu.Unlock()
}

func (s *Service) UpdateSingle(idStr, accessToken, refreshToken string, planType, sourceType *string, quota *int, proxySpec, groupID *string) (AccountRow, error) {
	var acc database.UpstreamAccount
	var err error
	if strings.TrimSpace(idStr) != "" {
		acc, err = s.GetByID(idStr)
		if err != nil {
			return AccountRow{}, err
		}
	} else if strings.TrimSpace(accessToken) != "" {
		found, fErr := s.FindByAccessToken(accessToken)
		if fErr != nil || found == nil {
			return AccountRow{}, ErrNotFound
		}
		acc = *found
	} else {
		return AccountRow{}, ErrValidation
	}

	meta := parseMeta(acc.MetadataJSON)
	if strings.TrimSpace(idStr) != "" && strings.TrimSpace(accessToken) != "" {
		acc.AccessToken = strings.TrimSpace(accessToken)
		acc.AccessTokenHash = AccessTokenDigest(acc.AccessToken)
		claims := oauth.ParseJWTClaims(acc.AccessToken)
		if claims.ExpiresAt != nil {
			acc.TokenExpiresAt = claims.ExpiresAt
		}
	}
	if strings.TrimSpace(refreshToken) != "" {
		acc.RefreshToken = strings.TrimSpace(refreshToken)
		acc.RefreshTokenInvalid = false
		acc.RefreshTokenInvalidMsg = ""
	}
	if planType != nil && strings.TrimSpace(*planType) != "" {
		acc.PlanType = strings.TrimSpace(*planType)
	}
	if sourceType != nil && strings.TrimSpace(*sourceType) != "" {
		meta.SourceType = strings.TrimSpace(*sourceType)
	}
	if quota != nil {
		meta.QuotaRemaining = *quota
		meta.QuotaUnknown = false
	}
	if proxySpec != nil {
		pmode, pgid, purl := parseProxySpec(*proxySpec)
		acc.ProxyMode, acc.ProxyGroupID, acc.ProxyURL = pmode, pgid, purl
	}
	if groupID != nil {
		gid := strings.TrimSpace(*groupID)
		if gid == "__ungrouped__" {
			gid = ""
		}
		acc.GroupID = gid
	}
	acc.MetadataJSON = marshalMeta(meta)
	acc.UpdatedAt = time.Now().UTC()
	acc.Version++
	if err := s.savePreservingCooldown(&acc); err != nil {
		return AccountRow{}, err
	}
	return s.ProjectRow(acc, s.groupNameMap(), s.proxyGroupNameMap()), nil
}

func (s *Service) BindGroup(targets []database.UpstreamAccount, groupID string) ([]string, error) {
	gid := strings.TrimSpace(groupID)
	if gid == "__ungrouped__" {
		gid = ""
	}
	if gid != "" {
		var grp database.AccountGroup
		if err := s.db.Where("id = ?", gid).First(&grp).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrGroupNotFound
			}
			return nil, err
		}
	}
	ids := make([]string, 0, len(targets))
	uintIDs := make([]uint64, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
		uintIDs = append(uintIDs, t.ID)
	}
	if len(uintIDs) > 0 {
		if err := s.db.Model(&database.UpstreamAccount{}).Where("id IN ?", uintIDs).Updates(map[string]any{
			"group_id":   gid,
			"updated_at": time.Now().UTC(),
		}).Error; err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func (s *Service) ListGroups() ([]AccountGroupView, error) {
	var rows []database.AccountGroup
	if err := s.db.Order("sort_order asc, created_at asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	type countRow struct {
		GroupID string
		Cnt     int64
	}
	var counts []countRow
	_ = s.db.Model(&database.UpstreamAccount{}).Select("group_id, count(*) as cnt").Group("group_id").Scan(&counts).Error
	cntMap := map[string]int64{}
	for _, c := range counts {
		cntMap[c.GroupID] = c.Cnt
	}
	pgNames := s.proxyGroupNameMap()

	out := make([]AccountGroupView, 0, len(rows))
	for _, r := range rows {
		pmode, pstr, plabel := "inherit", "", "继承默认"
		switch r.ProxyMode {
		case "direct":
			pmode, pstr, plabel = "direct", "direct", "直连"
		case "group":
			pmode, pstr = "group", "group:"+r.ProxyGroup
			if n, ok := pgNames[r.ProxyGroup]; ok {
				plabel = n
			} else {
				plabel = r.ProxyGroup
			}
		case "custom":
			pmode, pstr, plabel = "custom", r.ProxyURL, "自定义代理"
		}
		out = append(out, AccountGroupView{
			ID:           r.ID,
			Name:         r.Name,
			Proxy:        pstr,
			ProxyGroupID: r.ProxyGroup,
			ProxyMode:    pmode,
			ProxyLabel:   plabel,
			Enabled:      true,
			Notes:        r.Description,
			AccountCount: cntMap[r.ID],
		})
	}
	return out, nil
}

func (s *Service) UpsertGroup(id, name, proxySpec, proxyGroupID, notes string, createOnly bool) (AccountGroupView, error) {
	gid := strings.TrimSpace(id)
	if gid == "" {
		gid = "ag_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	}
	var row database.AccountGroup
	err := s.db.Where("id = ?", gid).First(&row).Error
	exists := err == nil
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return AccountGroupView{}, err
	}
	if createOnly && exists {
		return AccountGroupView{}, fmt.Errorf("%w: account group %q already exists", ErrValidation, gid)
	}
	n := strings.TrimSpace(name)
	if n == "" {
		n = gid
	}
	pmode, pgid, purl := parseProxySpec(proxySpec)
	if strings.TrimSpace(proxyGroupID) != "" {
		pmode = "group"
		pgid = strings.TrimSpace(proxyGroupID)
		purl = ""
	}
	now := time.Now().UTC()
	if !exists {
		row = database.AccountGroup{
			ID:        gid,
			CreatedAt: now,
		}
	}
	row.Name = n
	row.Description = strings.TrimSpace(notes)
	row.ProxyMode = pmode
	row.ProxyGroup = pgid
	row.ProxyURL = purl
	row.UpdatedAt = now
	if exists {
		if err := s.db.Save(&row).Error; err != nil {
			return AccountGroupView{}, err
		}
	} else {
		if err := s.db.Create(&row).Error; err != nil {
			return AccountGroupView{}, err
		}
	}
	list, err := s.ListGroups()
	if err != nil {
		return AccountGroupView{}, err
	}
	for _, g := range list {
		if g.ID == row.ID {
			return g, nil
		}
	}
	return AccountGroupView{}, ErrGroupNotFound
}

func (s *Service) DeleteGroup(groupID string) ([]string, error) {
	var affected []database.UpstreamAccount
	_ = s.db.Where("group_id = ?", groupID).Find(&affected).Error
	updatedIDs := make([]string, 0, len(affected))
	for _, a := range affected {
		updatedIDs = append(updatedIDs, formatAccountID(a.ID))
	}
	res := s.db.Where("id = ?", groupID).Delete(&database.AccountGroup{})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, ErrGroupNotFound
	}
	if len(affected) > 0 {
		_ = s.db.Model(&database.UpstreamAccount{}).Where("group_id = ?", groupID).Update("group_id", "").Error
	}
	return updatedIDs, nil
}

func (s *Service) ExportAccounts(targets []database.UpstreamAccount, format string) (data []byte, contentType, filename string, err error) {
	stamp := time.Now().UTC().Format("20060102-150405")
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "txt":
		var lines []string
		for _, a := range targets {
			if strings.TrimSpace(a.AccessToken) != "" {
				lines = append(lines, a.AccessToken)
			}
		}
		return []byte(strings.Join(lines, "\n")), "text/plain; charset=utf-8", fmt.Sprintf("codex-access-tokens-%s.txt", stamp), nil
	case "zip":
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for i, a := range targets {
			fname := a.Email
			if fname == "" {
				fname = fmt.Sprintf("account-%d", a.ID)
			}
			fname = strings.ReplaceAll(fname, "/", "_")
			w, wErr := zw.Create(fmt.Sprintf("%d-%s.json", i+1, fname))
			if wErr != nil {
				return nil, "", "", wErr
			}
			rec := map[string]any{
				"type":          a.PlanType,
				"email":         a.Email,
				"account_id":    a.AccountUID,
				"access_token":  a.AccessToken,
				"refresh_token": a.RefreshToken,
				"id_token":      a.IDToken,
				"expired":       a.TokenExpiresAt,
				"last_refresh":  a.LastRefreshedAt,
			}
			raw, _ := json.MarshalIndent(rec, "", "  ")
			_, _ = w.Write(raw)
		}
		if err := zw.Close(); err != nil {
			return nil, "", "", err
		}
		return buf.Bytes(), "application/zip", fmt.Sprintf("codex-accounts-%s.zip", stamp), nil
	default: // json
		list := make([]map[string]any, 0, len(targets))
		for _, a := range targets {
			list = append(list, map[string]any{
				"id":            formatAccountID(a.ID),
				"type":          a.PlanType,
				"email":         a.Email,
				"account_id":    a.AccountUID,
				"access_token":  a.AccessToken,
				"refresh_token": a.RefreshToken,
				"id_token":      a.IDToken,
				"group_id":      a.GroupID,
			})
		}
		var raw []byte
		if len(list) == 1 {
			raw, _ = json.MarshalIndent(list[0], "", "  ")
		} else {
			raw, _ = json.MarshalIndent(list, "", "  ")
		}
		return raw, "application/json; charset=utf-8", fmt.Sprintf("codex-accounts-%s.json", stamp), nil
	}
}

func (s *Service) resolveAccountProxy(acc database.UpstreamAccount) string {
	if s.proxySvc == nil {
		return ""
	}
	var grp database.AccountGroup
	if acc.GroupID != "" {
		_ = s.db.Where("id = ?", acc.GroupID).First(&grp).Error
	}
	u, _ := s.proxySvc.ResolveEgress(acc.ProxyMode, acc.ProxyGroupID, acc.ProxyURL, grp.ProxyMode, grp.ProxyGroup, grp.ProxyURL)
	return u
}

// ResolveProxyForAccount exposes the effective proxy URL for an upstream account.
func (s *Service) ResolveProxyForAccount(acc database.UpstreamAccount) string {
	return s.resolveAccountProxy(acc)
}

// SelectAccount selects an eligible upstream account from the pool,
// optionally excluding failed IDs. Image selection goes through the
// dual-track lease (AcquireImageAccount) and must be settled with
// ReleaseImageSlot; new image callers should use the lease directly so
// they can report cooldown outcomes. Non-image (chat) selection is not
// blocked by image/upload cooldowns.
func (s *Service) SelectAccount(forImage bool, excludeIDs map[uint64]struct{}) (database.UpstreamAccount, error) {
	if forImage {
		lease, err := s.AcquireImageAccount(ImageSelectFilter{Excluded: excludeIDs})
		if err != nil {
			return database.UpstreamAccount{}, err
		}
		s.poolMu.Lock()
		s.legacyLeases[lease.Account.ID] = append(s.legacyLeases[lease.Account.ID], lease)
		s.poolMu.Unlock()
		return lease.Account, nil
	}
	var all []database.UpstreamAccount
	if err := s.db.Where("enabled = ?", true).Order("id asc").Find(&all).Error; err != nil {
		return database.UpstreamAccount{}, err
	}
	now := time.Now().UTC()

	s.poolMu.Lock()
	defer s.poolMu.Unlock()

	eligible := make([]database.UpstreamAccount, 0, len(all))
	for _, a := range all {
		if excludeIDs != nil {
			if _, skip := excludeIDs[a.ID]; skip {
				continue
			}
		}
		if strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if a.Status == "abnormal" || a.Status == "disabled" {
			continue
		}
		if a.RateLimitedUntil != nil && a.RateLimitedUntil.After(now) {
			continue
		}
		if a.TokenExpiresAt != nil && a.TokenExpiresAt.Before(now) {
			continue
		}
		eligible = append(eligible, a)
	}
	if len(eligible) == 0 {
		return database.UpstreamAccount{}, ErrNoAccount
	}
	idx := s.rrCursor % len(eligible)
	s.rrCursor++
	return eligible[idx], nil
}

// ReleaseImageSlot settles a lease taken via SelectAccount(true) as
// release-only. Leases taken via AcquireImageAccount must use
// FinishImageLease; unknown slots are ignored rather than corrupting
// another caller's inflight count.
func (s *Service) ReleaseImageSlot(accountID uint64) {
	s.poolMu.Lock()
	leases := s.legacyLeases[accountID]
	var lease *ImageLease
	if len(leases) > 0 {
		lease = leases[0]
		s.legacyLeases[accountID] = leases[1:]
	}
	s.poolMu.Unlock()
	if lease != nil {
		s.FinishImageLease(lease, LeaseReleaseOnly, LeaseFinishOptions{})
	}
}

// RecordOutcome records a non-lease outcome (chat/editable paths).
// rateLimited now benches the image track for 15m instead of marking the
// account limited; success never clears an active cooldown (only a probe
// lease may).
func (s *Service) RecordOutcome(accountID uint64, success bool, rateLimited bool, authInvalid bool, errMsg string) {
	now := time.Now().UTC()
	cleanError := cleanErrorDisplay(errMsg)
	updates := map[string]any{
		"last_used_at": now,
		"updated_at":   now,
	}
	if success {
		updates["success_count"] = gorm.Expr("success_count + 1")
		var cur database.UpstreamAccount
		if err := s.db.Select("status").First(&cur, accountID).Error; err == nil &&
			cur.Status != "abnormal" && cur.Status != "disabled" {
			updates["status"] = "active"
			updates["last_error"] = ""
			updates["status_reason"] = ""
			updates["rate_limited_until"] = nil
		}
	} else {
		updates["error_count"] = gorm.Expr("error_count + 1")
		updates["last_error"] = cleanError
		if rateLimited {
			var cur database.UpstreamAccount
			_ = s.db.Select("image_cooldown_until", "image_cooldown_streak", "status").
				First(&cur, accountID).Error
			until := now.Add(15 * time.Minute).Unix()
			if cur.ImageCooldownUntil > until {
				until = cur.ImageCooldownUntil
			}
			if cur.ImageCooldownUntil <= now.Unix() {
				updates["image_cooldown_streak"] = cur.ImageCooldownStreak + 1
			}
			updates["image_cooldown_until"] = until
			updates["cooldown_reason"] = firstNonEmpty(cleanError, "image_frequency")
			updates["rate_limited_until"] = nil
			updates["status_reason"] = cleanError
			if cur.Status == "limited" || cur.Status == "限流" {
				updates["status"] = "active"
			}
		} else if authInvalid {
			updates["status"] = "abnormal"
			updates["status_reason"] = cleanError
		}
	}
	_ = s.db.Model(&database.UpstreamAccount{}).Where("id = ?", accountID).Updates(updates).Error
}

func (s *Service) DashboardSummary() map[string]any {
	var all []database.UpstreamAccount
	_ = s.db.Find(&all).Error
	groups := s.groupNameMap()
	pgs := s.proxyGroupNameMap()

	var active, limited, abnormal, disabled int
	var totalQuota, unlimitedCnt, unknownCnt int
	var totalSuccess, totalFail int64
	byType := map[string]int{}
	for _, a := range all {
		row := s.ProjectRow(a, groups, pgs)
		switch row.StatusCategory {
		case "normal":
			active++
		case "limited":
			limited++
		case "abnormal":
			abnormal++
		case "disabled":
			disabled++
		}
		if row.QuotaUnlimited {
			unlimitedCnt++
		} else if row.QuotaUnknown {
			unknownCnt++
		} else {
			totalQuota += row.QuotaRemaining
		}
		totalSuccess += row.SuccessCount
		totalFail += row.FailureCount
		byType[row.Plan]++
	}
	return map[string]any{
		"total":                 len(all),
		"cumulative_total":      len(all),
		"active":                active,
		"limited":               limited,
		"abnormal":              abnormal,
		"disabled":              disabled,
		"total_quota":           totalQuota,
		"unlimited_quota_count": unlimitedCnt,
		"unknown_quota_count":   unknownCnt,
		"total_success":         totalSuccess,
		"total_fail":            totalFail,
		"by_type":               byType,
		"healthy":               active > 0,
	}
}

func (s *Service) CleanupAccounts(dryRun bool, removeInvalid, removeRateLimited *bool) (map[string]any, error) {
	cfg := s.settingsSvc.Get()
	rmInvalid := cfg.AutoRemoveInvalidAccounts
	if removeInvalid != nil {
		rmInvalid = *removeInvalid
	}
	rmLimited := cfg.AutoRemoveRateLimitedAccounts
	if removeRateLimited != nil {
		rmLimited = *removeRateLimited
	}

	var all []database.UpstreamAccount
	if err := s.db.Find(&all).Error; err != nil {
		return nil, err
	}
	groups := s.groupNameMap()
	pgs := s.proxyGroupNameMap()

	var invalidIDs, limitedIDs []uint64
	nowUnix := time.Now().Unix()
	for _, a := range all {
		row := s.ProjectRow(a, groups, pgs)
		if rmInvalid && row.StatusCategory == "abnormal" {
			invalidIDs = append(invalidIDs, a.ID)
		} else if rmLimited && row.StatusCategory == "limited" {
			// Dual-track cooldown accounts recover on their own and are
			// never auto-removed for being limited. Only a legacy
			// rate-limited marker without cooldown columns (pre-migration
			// rows) remains removable under the old semantics.
			if a.ImageCooldownUntil > nowUnix || a.UploadCooldownUntil > nowUnix {
				continue
			}
			limitedIDs = append(limitedIDs, a.ID)
		}
	}
	toRemove := append(append([]uint64{}, invalidIDs...), limitedIDs...)
	sort.Slice(toRemove, func(i, j int) bool { return toRemove[i] < toRemove[j] })
	if !dryRun && len(toRemove) > 0 {
		if err := s.db.Where("id IN ?", toRemove).Delete(&database.UpstreamAccount{}).Error; err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"dry_run":                           dryRun,
		"invalid":                           len(invalidIDs),
		"rate_limited":                      len(limitedIDs),
		"total_removed":                     len(toRemove),
		"auto_remove_invalid_accounts":      rmInvalid,
		"auto_remove_rate_limited_accounts": rmLimited,
	}, nil
}
