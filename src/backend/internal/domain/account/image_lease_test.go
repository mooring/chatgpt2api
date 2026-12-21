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

type leaseFixture struct {
	svc         *Service
	settingsSvc *settings.Service
	db          *database.Database
}

func newLeaseFixture(t *testing.T, inputs []ImportInput) *leaseFixture {
	t.Helper()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "lease.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	if len(inputs) > 0 {
		if _, err := svc.ImportAccounts(context.Background(), inputs, nil, false, false); err != nil {
			t.Fatal(err)
		}
	}
	return &leaseFixture{svc: svc, settingsSvc: settingsSvc, db: db}
}

func (f *leaseFixture) byEmail(t *testing.T, email string) database.UpstreamAccount {
	t.Helper()
	var acc database.UpstreamAccount
	if err := f.db.GORM.Where("email = ?", email).First(&acc).Error; err != nil {
		t.Fatal(err)
	}
	return acc
}

func (f *leaseFixture) patchSettings(t *testing.T, body string) {
	t.Helper()
	rev := f.settingsSvc.GetView().Revision
	payload := `{"revision":"` + rev + `",` + body[1:]
	if _, err := f.settingsSvc.Patch([]byte(payload)); err != nil {
		t.Fatal(err)
	}
}

func (f *leaseFixture) patch(t *testing.T, email string, updates map[string]any) {
	t.Helper()
	if err := f.db.GORM.Model(&database.UpstreamAccount{}).Where("email = ?", email).Updates(updates).Error; err != nil {
		t.Fatal(err)
	}
}

func TestImageLeaseAcquireFinishSuccessDailyCount(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "l1@example.com"}})
	lease, err := f.svc.AcquireImageAccount(ImageSelectFilter{NeedUpload: true})
	if err != nil {
		t.Fatal(err)
	}
	acc := f.byEmail(t, "l1@example.com")
	if acc.ImageInflight != 1 || acc.UploadInflight != 1 {
		t.Fatalf("inflight must persist, got image=%d upload=%d", acc.ImageInflight, acc.UploadInflight)
	}
	// Default concurrency 1: second acquire has no account.
	if _, err := f.svc.AcquireImageAccount(ImageSelectFilter{}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("expected ErrNoAccount at capacity, got %v", err)
	}
	f.svc.FinishImageLease(lease, LeaseSuccess, LeaseFinishOptions{})
	// Finish is idempotent: a second finish must not double-decrement/count.
	f.svc.FinishImageLease(lease, LeaseSuccess, LeaseFinishOptions{})
	acc = f.byEmail(t, "l1@example.com")
	if acc.ImageInflight != 0 || acc.UploadInflight != 0 || acc.SuccessCount != 1 {
		t.Fatalf("after finish inflight=0 success=1 expected, got %+v", acc)
	}
	if acc.DailyImageDate != ShanghaiDate(time.Now()) || acc.DailyImageCount != 1 {
		t.Fatalf("daily count must use Shanghai date, got %q %d", acc.DailyImageDate, acc.DailyImageCount)
	}
}

func TestImageLeaseCooldownExclusionCapacityRecovery(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "l2@example.com"}})
	until := time.Now().Add(10 * time.Minute).Unix()
	f.patch(t, "l2@example.com", map[string]any{
		"image_cooldown_until": until, "cooldown_reason": "image_quota",
	})
	_, err := f.svc.AcquireImageAccount(ImageSelectFilter{})
	var noAcc *NoImageAccountError
	if !errors.As(err, &noAcc) || !errors.Is(err, ErrNoAccount) {
		t.Fatalf("expected NoImageAccountError wrapping ErrNoAccount, got %v", err)
	}
	if noAcc.RetryAfterSecs < 540 || noAcc.RetryAfterSecs > 620 {
		t.Fatalf("RetryAfterSecs must reflect recovery, got %d", noAcc.RetryAfterSecs)
	}
	if cap, err := f.svc.ImageCapacity(ImageSelectFilter{}); err != nil || cap != 0 {
		t.Fatalf("capacity while cooling must be 0, got %d err=%v", cap, err)
	}
	rec, ok, err := f.svc.EarliestImageRecovery(ImageSelectFilter{})
	if err != nil || !ok || rec != until {
		t.Fatalf("earliest recovery must be cooldown until, got %d ok=%v err=%v", rec, ok, err)
	}
	// Upload cooldown only blocks uploads.
	f.patch(t, "l2@example.com", map[string]any{
		"image_cooldown_until": 0, "upload_cooldown_until": until, "cooldown_reason": "upload_limit",
	})
	lease, err := f.svc.AcquireImageAccount(ImageSelectFilter{NeedUpload: false})
	if err != nil {
		t.Fatalf("upload cooldown must not block non-upload generation: %v", err)
	}
	f.svc.FinishImageLease(lease, LeaseReleaseOnly, LeaseFinishOptions{})
	if _, err := f.svc.AcquireImageAccount(ImageSelectFilter{NeedUpload: true}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("upload cooldown must block uploads, got %v", err)
	}
}

func TestImageLeaseProbeSingleConcurrencyAndSnapshotClear(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "l3@example.com"}})
	f.patchSettings(t, `{"image_account_concurrency":3}`)
	expired := time.Now().Add(-time.Minute).Unix()
	f.patch(t, "l3@example.com", map[string]any{
		"image_cooldown_until": expired, "image_cooldown_streak": 2, "cooldown_reason": "image_quota",
	})
	probe, err := f.svc.AcquireImageAccount(ImageSelectFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !probe.ProbeImage {
		t.Fatal("expired-cooldown acquire must be a probe lease")
	}
	if _, err := f.svc.AcquireImageAccount(ImageSelectFilter{}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("probe must be single-concurrency even at concurrency=3, got %v", err)
	}
	f.svc.FinishImageLease(probe, LeaseSuccess, LeaseFinishOptions{})
	acc := f.byEmail(t, "l3@example.com")
	if acc.ImageCooldownUntil != 0 || acc.ImageCooldownStreak != 0 {
		t.Fatalf("probe success with matching snapshot must clear cooldown+streak, got until=%d streak=%d",
			acc.ImageCooldownUntil, acc.ImageCooldownStreak)
	}
}

func TestImageLeaseOrdinarySuccessKeepsSiblingCooldown(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "l4@example.com"}})
	f.patchSettings(t, `{"image_account_concurrency":3}`)
	a, err := f.svc.AcquireImageAccount(ImageSelectFilter{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.svc.AcquireImageAccount(ImageSelectFilter{})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.FinishImageLease(a, LeaseImageCooldown, LeaseFinishOptions{
		Reason: "image_quota", LadderMins: []int{15, 30, 60, 120},
	})
	acc := f.byEmail(t, "l4@example.com")
	if acc.ImageCooldownUntil <= time.Now().Unix() || acc.ImageCooldownStreak != 1 {
		t.Fatalf("cooldown finish must set until+streak=1, got until=%d streak=%d", acc.ImageCooldownUntil, acc.ImageCooldownStreak)
	}
	until := acc.ImageCooldownUntil
	f.svc.FinishImageLease(b, LeaseSuccess, LeaseFinishOptions{})
	acc = f.byEmail(t, "l4@example.com")
	if acc.ImageCooldownUntil != until || acc.ImageCooldownStreak != 1 {
		t.Fatalf("ordinary success must not clear sibling cooldown, got until=%d streak=%d", acc.ImageCooldownUntil, acc.ImageCooldownStreak)
	}
	if acc.ImageInflight != 0 {
		t.Fatalf("inflight must return to 0, got %d", acc.ImageInflight)
	}
}

func TestImageLeaseStreakWindowDedupeAndLadder(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "l5@example.com"}})
	f.patchSettings(t, `{"image_account_concurrency":3}`)
	a, _ := f.svc.AcquireImageAccount(ImageSelectFilter{})
	b, _ := f.svc.AcquireImageAccount(ImageSelectFilter{})
	ladder := []int{15, 30, 60, 120}
	f.svc.FinishImageLease(a, LeaseImageCooldown, LeaseFinishOptions{Reason: "image_quota", LadderMins: ladder})
	first := f.byEmail(t, "l5@example.com")
	// Sibling failing in the same cooldown window: no streak increment,
	// until does not shrink.
	f.svc.FinishImageLease(b, LeaseImageCooldown, LeaseFinishOptions{Reason: "image_quota", LadderMins: ladder})
	acc := f.byEmail(t, "l5@example.com")
	if acc.ImageCooldownStreak != 1 || acc.ImageCooldownUntil < first.ImageCooldownUntil {
		t.Fatalf("same-window sibling must dedupe streak, got streak=%d until=%d first=%d",
			acc.ImageCooldownStreak, acc.ImageCooldownUntil, first.ImageCooldownUntil)
	}
	// Next incident after expiry (probe fails with limit): streak 2, 30m ladder.
	f.patch(t, "l5@example.com", map[string]any{"image_cooldown_until": time.Now().Add(-time.Second).Unix()})
	probe, err := f.svc.AcquireImageAccount(ImageSelectFilter{})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().Unix()
	f.svc.FinishImageLease(probe, LeaseImageCooldown, LeaseFinishOptions{Reason: "image_quota", LadderMins: ladder})
	acc = f.byEmail(t, "l5@example.com")
	if acc.ImageCooldownStreak != 2 {
		t.Fatalf("probe limit failure must increment streak to 2, got %d", acc.ImageCooldownStreak)
	}
	if d := acc.ImageCooldownUntil - before; d < 29*60 || d > 31*60 {
		t.Fatalf("second ladder step must be ~30m, got %ds", d)
	}
}

func TestImageLeaseProbeTransientFailureShortCooldown(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "l6@example.com"}})
	expired := time.Now().Add(-time.Minute).Unix()
	f.patch(t, "l6@example.com", map[string]any{
		"image_cooldown_until": expired, "image_cooldown_streak": 1, "cooldown_reason": "image_quota",
	})
	probe, err := f.svc.AcquireImageAccount(ImageSelectFilter{})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().Unix()
	f.svc.FinishImageLease(probe, LeaseFail, LeaseFinishOptions{Error: "boom", Transient: true})
	acc := f.byEmail(t, "l6@example.com")
	if d := acc.ImageCooldownUntil - before; d < 10 || d > 30 {
		t.Fatalf("probe transient failure must cool ~15s+jitter, got %ds", d)
	}
	if acc.ImageCooldownStreak != 1 {
		t.Fatalf("transient probe failure must not change streak, got %d", acc.ImageCooldownStreak)
	}
}

func TestImageLeaseFiltersPlansRoutesGroupsDailyLimit(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{
		{AccessToken: "at-1", Email: "f1@example.com", PlanType: "free", SourceType: "web", GroupID: "g1"},
		{AccessToken: "at-2", Email: "f2@example.com", PlanType: "plus", SourceType: "codex", GroupID: "g2"},
	})
	lease, err := f.svc.AcquireImageAccount(ImageSelectFilter{
		Plans: []string{"plus"}, Routes: []string{"codex"}, GroupIDs: []string{"g2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Account.Email != "f2@example.com" {
		t.Fatalf("plan/route/group filter must select f2, got %s", lease.Account.Email)
	}
	f.svc.FinishImageLease(lease, LeaseReleaseOnly, LeaseFinishOptions{})

	// Daily limit reached today (Shanghai) excludes the account.
	f.patch(t, "f2@example.com", map[string]any{
		"daily_image_date": ShanghaiDate(time.Now()), "daily_image_count": 5,
	})
	lease, err = f.svc.AcquireImageAccount(ImageSelectFilter{DailyLimit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Account.Email != "f1@example.com" {
		t.Fatalf("daily-limited account must be skipped, got %s", lease.Account.Email)
	}
	f.svc.FinishImageLease(lease, LeaseReleaseOnly, LeaseFinishOptions{})
	// Stale daily date does not count against today.
	f.patch(t, "f1@example.com", map[string]any{
		"daily_image_date": "2000-01-01", "daily_image_count": 99,
	})
	if _, err := f.svc.AcquireImageAccount(ImageSelectFilter{
		DailyLimit: 5, Excluded: map[uint64]struct{}{f.byEmail(t, "f2@example.com").ID: {}},
	}); err != nil {
		t.Fatalf("stale daily date must not block: %v", err)
	}
}

func TestResetImageLeasesOnStartupMigratesLimitedOnce(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{
		{AccessToken: "at-1", Email: "m1@example.com"},
		{AccessToken: "at-2", Email: "m2@example.com"},
	})
	rlu := time.Now().Add(20 * time.Minute).UTC()
	f.patch(t, "m1@example.com", map[string]any{
		"status": "limited", "rate_limited_until": &rlu, "status_reason": "quota",
		"image_inflight": 2, "upload_inflight": 1,
	})
	f.patch(t, "m2@example.com", map[string]any{"image_inflight": 3})
	if err := f.svc.ResetImageLeasesOnStartup(); err != nil {
		t.Fatal(err)
	}
	acc := f.byEmail(t, "m1@example.com")
	if acc.ImageInflight != 0 || acc.UploadInflight != 0 {
		t.Fatalf("startup must clear inflight, got %d/%d", acc.ImageInflight, acc.UploadInflight)
	}
	if acc.ImageCooldownUntil != rlu.Unix() || acc.Status == "limited" || acc.RateLimitedUntil != nil {
		t.Fatalf("limited must migrate to image cooldown, got until=%d status=%q rlu=%v",
			acc.ImageCooldownUntil, acc.Status, acc.RateLimitedUntil)
	}
	if got := f.byEmail(t, "m2@example.com"); got.ImageInflight != 0 {
		t.Fatalf("startup must clear all inflight, got %d", got.ImageInflight)
	}
	// Idempotent: second run does not move the cooldown.
	if err := f.svc.ResetImageLeasesOnStartup(); err != nil {
		t.Fatal(err)
	}
	if acc2 := f.byEmail(t, "m1@example.com"); acc2.ImageCooldownUntil != rlu.Unix() {
		t.Fatalf("migration must be idempotent, got %d want %d", acc2.ImageCooldownUntil, rlu.Unix())
	}
	// Cooling account is not auto-removed as rate-limited.
	f.patchSettings(t, `{"auto_remove_rate_limited_accounts":true}`)
	res, err := f.svc.CleanupAccounts(false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res["total_removed"] != 0 {
		t.Fatalf("cooling account must not be auto-removed, got %+v", res)
	}
	if _, err := f.svc.GetByID(formatAccountID(acc.ID)); err != nil {
		t.Fatalf("cooling account must still exist: %v", err)
	}
}

type fakeSyncOps struct{ outcome UpstreamSyncOutcome }

func (o fakeSyncOps) SyncAccount(context.Context, database.UpstreamAccount, string) UpstreamSyncOutcome {
	return o.outcome
}
func (o fakeSyncOps) ManageMemory(context.Context, database.UpstreamAccount, string, string) UpstreamMemoryOutcome {
	return UpstreamMemoryOutcome{}
}
func (o fakeSyncOps) ClearConversations(context.Context, database.UpstreamAccount, string) UpstreamClearConversationsOutcome {
	return UpstreamClearConversationsOutcome{StatusCode: 200}
}

func TestSyncOneDoesNotOverwriteCooldownColumns(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{{AccessToken: "at-1", Email: "s1@example.com"}})
	until := time.Now().Add(30 * time.Minute).Unix()
	f.patch(t, "s1@example.com", map[string]any{
		"image_cooldown_until": until, "image_cooldown_streak": 2,
		"cooldown_reason": "image_quota", "image_inflight": 1,
	})
	// Stale in-memory copy (as SyncAsync targets are) must not clobber.
	stale := f.byEmail(t, "s1@example.com")
	stale.ImageCooldownUntil = 0
	stale.ImageCooldownStreak = 0
	stale.CooldownReason = ""
	stale.ImageInflight = 0
	f.svc.SetUpstreamOps(fakeSyncOps{outcome: UpstreamSyncOutcome{
		Email: "s1@example.com", PlanType: "plus", Status: "active", QuotaUnknown: true,
	}})
	if err := f.svc.syncOne(context.Background(), &stale); err != nil {
		t.Fatal(err)
	}
	acc := f.byEmail(t, "s1@example.com")
	if acc.ImageCooldownUntil != until || acc.ImageCooldownStreak != 2 ||
		acc.CooldownReason != "image_quota" || acc.ImageInflight != 1 {
		t.Fatalf("syncOne must not overwrite cooldown/inflight columns, got %+v", acc)
	}
	if acc.PlanType != "plus" {
		t.Fatalf("syncOne must still apply synced fields, plan=%q", acc.PlanType)
	}
}

func TestRefreshAfter401EmailLockSerializesAndAdoptsSibling(t *testing.T) {
	f := newLeaseFixture(t, []ImportInput{
		{AccessToken: "at-a", RefreshToken: "rt-shared", Email: "dup@example.com"},
		{AccessToken: "at-b", RefreshToken: "rt-shared", Email: "dup@example.com"},
	})
	var calls atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	f.svc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		calls.Add(1)
		cur := inFlight.Add(1)
		for {
			old := maxInFlight.Load()
			if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		inFlight.Add(-1)
		return oauth.TokenResult{AccessToken: "at-fresh", RefreshToken: "rt-fresh"}, false, nil
	})
	var rows []database.UpstreamAccount
	if err := f.db.GORM.Where("email = ?", "dup@example.com").Order("id asc").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(rows))
	for i, row := range rows {
		wg.Add(1)
		go func(i int, row database.UpstreamAccount) {
			defer wg.Done()
			_, _, errs[i] = f.svc.RefreshAfter401(context.Background(), row)
		}(i, row)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("same-email refreshes must serialize, max concurrent=%d", maxInFlight.Load())
	}
	if calls.Load() != 1 {
		t.Fatalf("second same-email refresh must double-check and adopt sibling token, oauth calls=%d", calls.Load())
	}
}
