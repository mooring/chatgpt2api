package account

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/upstream/oauth"
)

func newRefresh401TestService(t *testing.T) (*Service, *database.Database) {
	t.Helper()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "refresh401.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	return NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc)), db
}

func importRefresh401Account(t *testing.T, svc *Service, at, rt, email string) database.UpstreamAccount {
	t.Helper()
	if _, err := svc.ImportAccounts(context.Background(), []ImportInput{
		{AccessToken: at, RefreshToken: rt, Email: email},
	}, nil, false, false); err != nil {
		t.Fatal(err)
	}
	acc, err := svc.FindByAccessToken(at)
	if err != nil || acc == nil {
		t.Fatalf("find imported account: %v", err)
	}
	return *acc
}

func TestRefreshAfter401SuccessPersistsNewToken(t *testing.T) {
	svc, _ := newRefresh401TestService(t)
	acc := importRefresh401Account(t, svc, "at-old", "rt-old", "r1@example.com")
	var calls atomic.Int32
	svc.SetRefreshTokenFunc(func(_ context.Context, rt, _ string, _ bool) (oauth.TokenResult, bool, error) {
		calls.Add(1)
		if rt != "rt-old" {
			t.Errorf("expected stored refresh token, got %q", rt)
		}
		return oauth.TokenResult{AccessToken: "at-new", RefreshToken: "rt-new"}, false, nil
	})

	refreshed, authFailed, err := svc.RefreshAfter401(context.Background(), acc)
	if err != nil || authFailed {
		t.Fatalf("expected success, authFailed=%v err=%v", authFailed, err)
	}
	if refreshed.AccessToken != "at-new" || refreshed.RefreshToken != "rt-new" {
		t.Fatalf("expected new tokens, got at=%q rt=%q", refreshed.AccessToken, refreshed.RefreshToken)
	}
	stored, err := svc.GetByID(formatAccountID(acc.ID))
	if err != nil || stored.AccessToken != "at-new" || stored.RefreshToken != "rt-new" || stored.LastRefreshedAt == nil {
		t.Fatalf("expected persisted new tokens, got %+v err=%v", stored, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one refresh call, got %d", calls.Load())
	}
}

func TestRefreshAfter401ReusesTokenRotatedInDatabase(t *testing.T) {
	svc, db := newRefresh401TestService(t)
	acc := importRefresh401Account(t, svc, "at-stale", "rt-1", "r2@example.com")
	// Another goroutine already refreshed: DB token differs from caller's copy.
	if err := db.GORM.Model(&database.UpstreamAccount{}).Where("id = ?", acc.ID).
		Updates(map[string]any{"access_token": "at-rotated", "access_token_hash": AccessTokenDigest("at-rotated")}).Error; err != nil {
		t.Fatal(err)
	}
	svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		t.Error("refresh must not be called when DB token already rotated")
		return oauth.TokenResult{}, false, errors.New("unexpected")
	})

	refreshed, authFailed, err := svc.RefreshAfter401(context.Background(), acc)
	if err != nil || authFailed || refreshed.AccessToken != "at-rotated" {
		t.Fatalf("expected rotated token reuse, got at=%q authFailed=%v err=%v", refreshed.AccessToken, authFailed, err)
	}
}

func TestRefreshAfter401TerminalAndMissingRefreshToken(t *testing.T) {
	svc, _ := newRefresh401TestService(t)
	acc := importRefresh401Account(t, svc, "at-term", "rt-term", "r3@example.com")
	svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{}, true, errors.New("invalid_grant")
	})
	_, authFailed, err := svc.RefreshAfter401(context.Background(), acc)
	if err == nil || !authFailed {
		t.Fatalf("terminal refresh must report authFailed, got authFailed=%v err=%v", authFailed, err)
	}
	stored, _ := svc.GetByID(formatAccountID(acc.ID))
	if !stored.RefreshTokenInvalid {
		t.Fatalf("expected refresh token marked invalid, got %+v", stored)
	}

	noRT := importRefresh401Account(t, svc, "at-nort", "", "r4@example.com")
	svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		t.Error("refresh must not be called without a refresh token")
		return oauth.TokenResult{}, false, errors.New("unexpected")
	})
	_, authFailed, err = svc.RefreshAfter401(context.Background(), noRT)
	if err == nil || !authFailed {
		t.Fatalf("missing refresh token must report authFailed, got authFailed=%v err=%v", authFailed, err)
	}
}

func TestRefreshAfter401TransientErrorKeepsAccountState(t *testing.T) {
	svc, _ := newRefresh401TestService(t)
	acc := importRefresh401Account(t, svc, "at-transient", "rt-transient", "r5@example.com")
	svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{}, false, errors.New("HTTP 502")
	})
	_, authFailed, err := svc.RefreshAfter401(context.Background(), acc)
	if err == nil || authFailed {
		t.Fatalf("transient refresh error must not report authFailed, got authFailed=%v err=%v", authFailed, err)
	}
	stored, _ := svc.GetByID(formatAccountID(acc.ID))
	if stored.AccessToken != "at-transient" || stored.RefreshTokenInvalid || stored.RefreshTokenInvalidMsg != "" || stored.Status == "abnormal" {
		t.Fatalf("transient error must not change account state, got %+v", stored)
	}
}

func TestRefreshAfter401SerializesConcurrentRefresh(t *testing.T) {
	svc, _ := newRefresh401TestService(t)
	acc := importRefresh401Account(t, svc, "at-conc", "rt-conc", "r6@example.com")
	var calls atomic.Int32
	svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return oauth.TokenResult{AccessToken: "at-conc-new"}, false, nil
	})
	var wg sync.WaitGroup
	results := make([]string, 2)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			refreshed, authFailed, err := svc.RefreshAfter401(context.Background(), acc)
			if err != nil || authFailed {
				t.Errorf("concurrent refresh failed: authFailed=%v err=%v", authFailed, err)
				return
			}
			results[idx] = refreshed.AccessToken
		}(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected exactly one upstream refresh, got %d", calls.Load())
	}
	if results[0] != "at-conc-new" || results[1] != "at-conc-new" {
		t.Fatalf("expected both callers to get the new token, got %v", results)
	}
}
