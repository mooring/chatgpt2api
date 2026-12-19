package account

import (
	"context"
	"strings"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/upstream/oauth"
)

// CleanupImportedAbnormal checks target accounts for abnormal status and optionally removes them.
func (s *Service) CleanupImportedAbnormal(targets []database.UpstreamAccount, remove bool) (abnormalCount int, removedIDs []string, events []OperationEvent, err error) {
	groups := s.groupNameMap()
	pgs := s.proxyGroupNameMap()

	var abnormalIDs []uint64
	var abnormalAccounts []database.UpstreamAccount
	for _, a := range targets {
		row := s.ProjectRow(a, groups, pgs)
		if row.StatusCategory == "abnormal" {
			abnormalIDs = append(abnormalIDs, a.ID)
			abnormalAccounts = append(abnormalAccounts, a)
		}
	}
	abnormalCount = len(abnormalAccounts)
	removedIDs = []string{}
	events = []OperationEvent{}
	if !remove || len(abnormalIDs) == 0 {
		return abnormalCount, removedIDs, events, nil
	}

	if err := s.db.Where("id IN ?", abnormalIDs).Delete(&database.UpstreamAccount{}).Error; err != nil {
		return abnormalCount, removedIDs, events, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for idx, a := range abnormalAccounts {
		idStr := formatAccountID(a.ID)
		removedIDs = append(removedIDs, idStr)
		events = append(events, OperationEvent{
			Sequence:     idx + 1,
			Timestamp:    now,
			AccountID:    idStr,
			AccountLabel: a.Email,
			Action:       "delete_account",
			Status:       "success",
			Tone:         "success",
			Message:      "导入后异常账号已删除",
		})
	}
	return abnormalCount, removedIDs, events, nil
}

// RunBackgroundLifecycleMaintenance renews expiring Access Tokens and syncs stale accounts.
func (s *Service) RunBackgroundLifecycleMaintenance(ctx context.Context) {
	cfg := s.settingsSvc.Get()
	interval := time.Duration(cfg.RefreshAccountIntervalMinute) * time.Minute
	if interval < time.Minute {
		interval = 5 * time.Minute
	}

	var accounts []database.UpstreamAccount
	if err := s.db.Where("enabled = ?", true).Find(&accounts).Error; err != nil {
		return
	}
	now := time.Now().UTC()

	for i := range accounts {
		if ctx.Err() != nil {
			return
		}
		a := accounts[i]
		// 1. Renew AT if expiring within 24h (or expired) and RT is valid
		needsRenew := a.TokenExpiresAt != nil && a.TokenExpiresAt.Before(now.Add(24*time.Hour))
		if needsRenew && strings.TrimSpace(a.RefreshToken) != "" && !a.RefreshTokenInvalid {
			lock := s.accountLock(a.ID)
			lock.Lock()
			proxyURL := s.resolveAccountProxy(a)
			tok, terminal, err := oauth.RefreshAccessToken(ctx, a.RefreshToken, proxyURL, cfg.ProxyRuntime.SkipSSLVerify)
			if err != nil {
				if terminal {
					a.RefreshTokenInvalid = true
				}
				a.RefreshTokenInvalidMsg = err.Error()
				a.UpdatedAt = time.Now().UTC()
				_ = s.db.Save(&a).Error
			} else {
				claims := oauth.ParseJWTClaims(tok.AccessToken)
				a.AccessToken = tok.AccessToken
				a.AccessTokenHash = AccessTokenDigest(tok.AccessToken)
				if tok.RefreshToken != "" {
					a.RefreshToken = tok.RefreshToken
				}
				if tok.IDToken != "" {
					a.IDToken = tok.IDToken
				}
				a.RefreshTokenInvalid = false
				a.RefreshTokenInvalidMsg = ""
				a.TokenExpiresAt = claims.ExpiresAt
				t := time.Now().UTC()
				a.LastRefreshedAt = &t
				a.UpdatedAt = t
				a.Version++
				_ = s.db.Save(&a).Error
			}
			lock.Unlock()
		}

		// 2. Sync stale account quota/status if upstream ops configured
		if s.getUpstreamOps() != nil {
			stale := a.LastSyncedAt == nil || now.Sub(*a.LastSyncedAt) >= interval
			if stale {
				_ = s.syncOne(ctx, &a)
			}
		}
	}
}

// SyncSingleAccount synchronizes one account immediately and returns its latest projected row.
func (s *Service) SyncSingleAccount(ctx context.Context, accID string) (AccountRow, error) {
	acc, err := s.GetByID(accID)
	if err != nil {
		return AccountRow{}, err
	}
	_ = s.syncOne(ctx, &acc)
	return s.ProjectRow(acc, s.groupNameMap(), s.proxyGroupNameMap()), nil
}
