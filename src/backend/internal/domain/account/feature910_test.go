package account

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/upstream/oauth"
)

type fakeClearOps struct {
	calls   atomic.Int32
	outcome func(call int32, acc database.UpstreamAccount) UpstreamClearConversationsOutcome
}

func (o *fakeClearOps) SyncAccount(context.Context, database.UpstreamAccount, string) UpstreamSyncOutcome {
	return UpstreamSyncOutcome{}
}
func (o *fakeClearOps) ManageMemory(context.Context, database.UpstreamAccount, string, string) UpstreamMemoryOutcome {
	return UpstreamMemoryOutcome{}
}
func (o *fakeClearOps) ClearConversations(_ context.Context, acc database.UpstreamAccount, _ string) UpstreamClearConversationsOutcome {
	return o.outcome(o.calls.Add(1), acc)
}

func waitProgress(t *testing.T, svc *Service, pid string) *OperationProgress {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p, ok := svc.GetProgress(pid)
		if ok && p.Done {
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("progress did not finish")
	return nil
}

func TestClearConversationsAsyncSuccessAndFailure(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{
		{AccessToken: "at-ok", Email: "ok@example.com"},
		{AccessToken: "at-bad", Email: "bad@example.com"},
	})
	ops := &fakeClearOps{outcome: func(_ int32, acc database.UpstreamAccount) UpstreamClearConversationsOutcome {
		if acc.Email == "bad@example.com" {
			return UpstreamClearConversationsOutcome{StatusCode: 500, Error: "清空官网聊天失败 HTTP 500"}
		}
		return UpstreamClearConversationsOutcome{StatusCode: 200}
	}}
	f.svc.SetUpstreamOps(ops)
	targets := []database.UpstreamAccount{f.byEmail(t, "ok@example.com"), f.byEmail(t, "bad@example.com")}
	pid, ids := f.svc.ClearConversationsAsync(targets)
	if len(ids) != 2 {
		t.Fatalf("ids=%v", ids)
	}
	p := waitProgress(t, f.svc, pid)
	if p.Tone != "warning" || len(p.Events) != 2 {
		t.Fatalf("progress=%+v events=%+v", p, p.Events)
	}
	var sawOK, sawFail bool
	for _, e := range p.Events {
		if e.Action != "clear_conversations" {
			t.Fatalf("event action=%q", e.Action)
		}
		sawOK = sawOK || e.Status == "success"
		sawFail = sawFail || e.Status == "failed"
	}
	if !sawOK || !sawFail {
		t.Fatalf("events=%+v", p.Events)
	}
}

func TestClearConversationsAsync401RefreshRetry(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{
		{AccessToken: "at-old", RefreshToken: "rt-1", Email: "r@example.com"},
	})
	f.svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{AccessToken: "at-fresh", RefreshToken: "rt-2"}, false, nil
	})
	ops := &fakeClearOps{outcome: func(call int32, acc database.UpstreamAccount) UpstreamClearConversationsOutcome {
		if call == 1 {
			if acc.AccessToken != "at-old" {
				t.Errorf("first call token=%q", acc.AccessToken)
			}
			return UpstreamClearConversationsOutcome{StatusCode: 401, Error: "清空官网聊天失败 HTTP 401"}
		}
		if acc.AccessToken != "at-fresh" {
			t.Errorf("retry must use refreshed token, got %q", acc.AccessToken)
		}
		return UpstreamClearConversationsOutcome{StatusCode: 200}
	}}
	f.svc.SetUpstreamOps(ops)
	pid, _ := f.svc.ClearConversationsAsync([]database.UpstreamAccount{f.byEmail(t, "r@example.com")})
	p := waitProgress(t, f.svc, pid)
	if p.Tone != "success" || ops.calls.Load() != 2 {
		t.Fatalf("progress=%+v calls=%d", p, ops.calls.Load())
	}
	if acc := f.byEmail(t, "r@example.com"); acc.AccessToken != "at-fresh" {
		t.Fatalf("refreshed token not persisted: %q", acc.AccessToken)
	}
}

func TestAvailablePlansDynamic(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{
		{AccessToken: "at-1", Email: "a@example.com"},
		{AccessToken: "at-2", Email: "b@example.com"},
	})
	f.patch(t, "a@example.com", map[string]any{"plan_type": "Plus"})
	f.patch(t, "b@example.com", map[string]any{"plan_type": "enterprise_x"})
	plansJSON, _ := json.Marshal([]string{"stored_only_plan", "plus"})
	now := time.Now().UTC()
	if err := f.db.GORM.Create(&database.UserKey{
		ID: "uk_test", Name: "k", KeyValue: "sk-test", KeyHash: "hash-test",
		Enabled: true, CapabilitiesJSON: `["studio"]`,
		AllowedPlansJSON: string(plansJSON), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	plans, err := f.svc.AvailablePlans()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"free", "plus", "team", "pro", "self_serve_business_prolite", "enterprise_x", "stored_only_plan"}
	if !reflect.DeepEqual(plans, want) {
		t.Fatalf("AvailablePlans=%v want %v", plans, want)
	}
}

func TestAcquireNoAuthorizedVsCooling(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "a@example.com"}})
	f.patch(t, "a@example.com", map[string]any{"plan_type": "free", "group_id": "g1"})

	// No account matches the authorized plan: distinct code, no Retry-After.
	_, err := f.svc.AcquireImageAccount(ImageSelectFilter{Plans: []string{"plus"}})
	var noAcc *NoImageAccountError
	if !errors.As(err, &noAcc) || noAcc.Code != "no_authorized_image_account" || noAcc.RetryAfterSecs != 0 {
		t.Fatalf("no-authorized err=%v noAcc=%+v", err, noAcc)
	}
	// Group filter is wired the same way.
	_, err = f.svc.AcquireImageAccount(ImageSelectFilter{GroupIDs: []string{"other"}})
	if !errors.As(err, &noAcc) || noAcc.Code != "no_authorized_image_account" {
		t.Fatalf("group no-authorized err=%v noAcc=%+v", err, noAcc)
	}
	// Route filter: account source defaults to web.
	_, err = f.svc.AcquireImageAccount(ImageSelectFilter{Routes: []string{"codex"}})
	if !errors.As(err, &noAcc) || noAcc.Code != "no_authorized_image_account" {
		t.Fatalf("route no-authorized err=%v noAcc=%+v", err, noAcc)
	}

	// Matching account exists but is cooling: quota/cooling code + Retry-After.
	until := time.Now().Add(30 * time.Minute).Unix()
	f.patch(t, "a@example.com", map[string]any{"image_cooldown_until": until, "cooldown_reason": "image_quota"})
	_, err = f.svc.AcquireImageAccount(ImageSelectFilter{Plans: []string{"free"}})
	if !errors.As(err, &noAcc) || noAcc.Code == "no_authorized_image_account" || noAcc.RetryAfterSecs <= 0 {
		t.Fatalf("cooling err=%v noAcc=%+v", err, noAcc)
	}
	if noAcc.Code != "image_account_cooling" {
		t.Fatalf("cooling code=%q", noAcc.Code)
	}
}
