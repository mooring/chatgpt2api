package account

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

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
			lock := s.identityLock(a.Email, a.ID)
			lock.Lock()
			// Double-check inside the identity lock: skip if a concurrent
			// refresh already rotated this (or a same-email sibling) token.
			snapshotAT := a.AccessToken
			if current, err := s.GetByID(formatAccountID(a.ID)); err == nil {
				a = current
			}
			alreadyFresh := a.AccessToken != "" && a.AccessToken != snapshotAT &&
				(a.TokenExpiresAt == nil || a.TokenExpiresAt.After(now.Add(24*time.Hour)))
			if !alreadyFresh {
				if adopted, ok := s.adoptSiblingToken(a, snapshotAT); ok {
					a = adopted
					alreadyFresh = a.TokenExpiresAt == nil || a.TokenExpiresAt.After(now.Add(24*time.Hour))
				}
			}
			if !alreadyFresh && strings.TrimSpace(a.RefreshToken) != "" && !a.RefreshTokenInvalid {
				proxyURL := s.resolveAccountProxy(a)
				tok, terminal, err := s.refreshToken()(ctx, a.RefreshToken, proxyURL, cfg.ProxyRuntime.SkipSSLVerify)
				if err != nil {
					if terminal {
						a.RefreshTokenInvalid = true
					}
					a.RefreshTokenInvalidMsg = err.Error()
					a.UpdatedAt = time.Now().UTC()
					_ = s.persistTokenFields(a)
				} else {
					applyRefreshedToken(&a, tok)
					_ = s.persistTokenFields(a)
				}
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

// applyRefreshedToken folds a successful OAuth refresh into the account row
// (caller persists). Shared by lifecycle renewal, batch refresh, and
// RefreshAfter401 so token bookkeeping cannot drift between paths.
func applyRefreshedToken(a *database.UpstreamAccount, tok oauth.TokenResult) {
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
	now := time.Now().UTC()
	a.LastRefreshedAt = &now
	a.UpdatedAt = now
	a.Version++
}

// RefreshAfter401 refreshes the account's Access Token inline after an
// upstream 401, so the caller can retry the same account once instead of
// immediately marking it abnormal.
//
// Refreshes for one account are serialized on the account lock; inside the
// lock the row is re-read and, if its Access Token already differs from the
// caller's copy (a concurrent request refreshed first), the stored account
// is returned without another OAuth call.
//
// authFailed=true means the credential is definitively dead (no Refresh
// Token, already-invalid Refresh Token, or a terminal OAuth error) and the
// caller should record an auth-invalid outcome. A transient refresh error
// returns authFailed=false and leaves the stored account untouched, so the
// caller should fail over without penalizing the account as abnormal.
func (s *Service) RefreshAfter401(ctx context.Context, acc database.UpstreamAccount) (refreshed database.UpstreamAccount, authFailed bool, err error) {
	lock := s.identityLock(acc.Email, acc.ID)
	lock.Lock()
	defer lock.Unlock()

	var current database.UpstreamAccount
	if dbErr := s.db.First(&current, acc.ID).Error; dbErr != nil {
		if errors.Is(dbErr, gorm.ErrRecordNotFound) {
			return acc, true, ErrNotFound
		}
		return acc, false, dbErr
	}
	if current.AccessToken != "" && current.AccessToken != acc.AccessToken {
		return current, false, nil
	}
	if adopted, ok := s.adoptSiblingToken(current, acc.AccessToken); ok {
		return adopted, false, nil
	}
	if strings.TrimSpace(current.RefreshToken) == "" {
		return current, true, errors.New("账号缺少 Refresh Token，无法刷新 Access Token")
	}
	if current.RefreshTokenInvalid {
		return current, true, errors.New("账号 Refresh Token 已失效，无法刷新 Access Token")
	}

	cfg := s.settingsSvc.Get()
	proxyURL := s.resolveAccountProxy(current)
	tok, terminal, refreshErr := s.refreshToken()(ctx, current.RefreshToken, proxyURL, cfg.ProxyRuntime.SkipSSLVerify)
	if refreshErr != nil {
		if terminal {
			current.RefreshTokenInvalid = true
			current.RefreshTokenInvalidMsg = refreshErr.Error()
			current.UpdatedAt = time.Now().UTC()
			_ = s.persistTokenFields(current)
			return current, true, refreshErr
		}
		return current, false, refreshErr
	}

	applyRefreshedToken(&current, tok)
	if saveErr := s.persistTokenFields(current); saveErr != nil {
		return acc, false, saveErr
	}
	return current, false, nil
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
