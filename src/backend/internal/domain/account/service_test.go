package account

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
)

func TestAccountImportSelectionGroupAndExport(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "acc.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	svc := NewService(db.GORM, settingsSvc, proxySvc)

	grp, err := svc.UpsertGroup("g1", "Main Group", "direct", "", "notes", true)
	if err != nil || grp.ID != "g1" {
		t.Fatalf("UpsertGroup failed: %+v err=%v", grp, err)
	}

	q := 50
	imp, err := svc.ImportAccounts(context.Background(), []ImportInput{
		{AccessToken: "at-token-1", RefreshToken: "rt-1", Email: "u1@example.com", PlanType: "plus", Quota: &q},
		{AccessToken: "at-token-2", Email: "u2@example.com", PlanType: "free"},
		{AccessToken: "at-token-1", Email: "u1@example.com"}, // duplicate
	}, &grp.ID, false, true)
	if err != nil {
		t.Fatalf("ImportAccounts failed: %v", err)
	}
	if imp.Added != 2 || imp.Skipped != 1 {
		t.Fatalf("expected added=2 skipped=1, got %+v", imp)
	}

	items, total, allTotal, err := svc.List(1, 50, "", "all", "g1", "all")
	if err != nil || total != 2 || allTotal != 2 || len(items) != 2 {
		t.Fatalf("List failed: total=%d all=%d len=%d err=%v", total, allTotal, len(items), err)
	}

	// Pool selection & image concurrency
	sel1, err := svc.SelectAccount(true, nil)
	if err != nil {
		t.Fatalf("SelectAccount failed: %v", err)
	}
	sel2, err := svc.SelectAccount(true, nil)
	if err != nil || sel2.ID == sel1.ID {
		t.Fatalf("expected second distinct account for image slot, got %v err=%v", sel2.ID, err)
	}
	svc.ReleaseImageSlot(sel1.ID)
	svc.ReleaseImageSlot(sel2.ID)

	// Export zip & txt
	targets, _ := svc.ResolveSelection(nil, nil, nil, true)
	zipData, ct, _, err := svc.ExportAccounts(targets, "zip")
	if err != nil || ct != "application/zip" || len(zipData) == 0 {
		t.Fatalf("ExportAccounts zip failed: ct=%q len=%d err=%v", ct, len(zipData), err)
	}

	// Async batch delete
	pid, _ := svc.DeleteAsync(targets[:1])
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if prog, ok := svc.GetProgress(pid); ok && prog.Done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, totalAfter, _, _ := svc.List(1, 50, "", "all", "all", "all")
	if totalAfter != 1 {
		t.Fatalf("expected 1 account after delete, got %d", totalAfter)
	}
}

func TestAccountDeviceIDPersistedAndBackfilled(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "device.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	svc := NewService(db.GORM, settingsSvc, proxySvc)

	_, err = svc.ImportAccounts(context.Background(), []ImportInput{
		{AccessToken: "at-device-1", Email: "d1@example.com"},
		{AccessToken: "at-device-2", Email: "d2@example.com"},
	}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}

	first, err := svc.FindByAccessToken("at-device-1")
	if err != nil || first == nil {
		t.Fatalf("find first account failed: %v", err)
	}
	second, err := svc.FindByAccessToken("at-device-2")
	if err != nil || second == nil {
		t.Fatalf("find second account failed: %v", err)
	}
	if first.DeviceID == "" || second.DeviceID == "" || first.DeviceID == second.DeviceID {
		t.Fatalf("expected distinct persisted device IDs, got %q and %q", first.DeviceID, second.DeviceID)
	}
	originalFirst := first.DeviceID

	// Clearing a legacy row backfills a new stable ID without changing other accounts.
	if err := db.GORM.Model(&database.UpstreamAccount{}).Where("id = ?", first.ID).Update("device_id", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.BackfillDeviceIDs(); err != nil {
		t.Fatal(err)
	}
	backfilled, err := svc.FindByAccessToken("at-device-1")
	if err != nil || backfilled == nil || backfilled.DeviceID == "" || backfilled.DeviceID == originalFirst {
		t.Fatalf("expected backfilled device ID, got %+v err=%v", backfilled, err)
	}
	if err := svc.BackfillDeviceIDs(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := svc.FindByAccessToken("at-device-1")
	if err != nil || reloaded == nil || reloaded.DeviceID != backfilled.DeviceID {
		t.Fatalf("expected backfill to preserve existing device ID, got %+v err=%v", reloaded, err)
	}

	// Re-importing keeps the existing device ID.
	_, err = svc.ImportAccounts(context.Background(), []ImportInput{{AccessToken: "at-device-2", Email: "d2@example.com"}}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	reimported, err := svc.FindByAccessToken("at-device-2")
	if err != nil || reimported == nil || reimported.DeviceID != second.DeviceID {
		t.Fatalf("expected reimport to keep device ID, got %+v err=%v", reimported, err)
	}
}

type failingAccountUpstream struct{}

func (failingAccountUpstream) SyncAccount(context.Context, database.UpstreamAccount, string) UpstreamSyncOutcome {
	return UpstreamSyncOutcome{Error: "上游同步失败：HTTP 502"}
}

func (failingAccountUpstream) ManageMemory(context.Context, database.UpstreamAccount, string, string) UpstreamMemoryOutcome {
	return UpstreamMemoryOutcome{Error: "上游记忆失败：HTTP 503"}
}

func (failingAccountUpstream) ClearConversations(context.Context, database.UpstreamAccount, string) UpstreamClearConversationsOutcome {
	return UpstreamClearConversationsOutcome{StatusCode: 503, Error: "清空官网聊天失败 HTTP 503"}
}

func TestAccountProjectionCleansJSONErrorDetail(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "clean-error.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	if _, err := svc.ImportAccounts(context.Background(), []ImportInput{{
		AccessToken: "at-json-error",
		Email:       "json-error@example.com",
	}}, nil, false, false); err != nil {
		t.Fatal(err)
	}
	acc, err := svc.FindByAccessToken("at-json-error")
	if err != nil || acc == nil {
		t.Fatalf("find account failed: %v", err)
	}
	raw := `{"detail":"Unusual activity has been detected from your device. Try again later. (uuid)"}`
	if err := db.GORM.Model(&database.UpstreamAccount{}).Where("id = ?", acc.ID).Updates(map[string]any{
		"status":        "limited",
		"status_reason": raw,
		"last_error":    raw,
	}).Error; err != nil {
		t.Fatal(err)
	}
	reloaded, err := svc.FindByAccessToken("at-json-error")
	if err != nil || reloaded == nil {
		t.Fatalf("reload account failed: %v", err)
	}
	row := svc.ProjectRow(*reloaded, nil, nil)
	expected := "Unusual activity has been detected from your device. Try again later. (uuid)"
	if row.StatusReason != expected || row.StatusRawError != expected {
		t.Fatalf("expected cleaned JSON detail, got reason=%q raw=%q", row.StatusReason, row.StatusRawError)
	}
	if cleaned := cleanErrorDisplay(`upstream HTTP 403 (http_403): ` + raw); cleaned != "upstream HTTP 403 (http_403): "+expected {
		t.Fatalf("expected prefixed JSON detail to be cleaned, got %q", cleaned)
	}
}

func TestProgressSnapshotKeepsEmptyProjectionArrays(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "progress-snapshot.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	pid, _ := svc.registerProgress(1, "running", "刷新 AT")
	progress, ok := svc.GetProgress(pid)
	if !ok {
		t.Fatal("expected registered progress")
	}
	if progress.Events == nil || progress.SummaryItems == nil {
		t.Fatalf("expected non-nil projection slices, got events=%#v summary_items=%#v", progress.Events, progress.SummaryItems)
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"events":null`) || strings.Contains(string(raw), `"summary_items":null`) {
		t.Fatalf("expected empty JSON arrays instead of null, got %s", raw)
	}
}

func TestAccountOperationFailureDetailsProjected(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "operation-errors.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	svc.SetUpstreamOps(failingAccountUpstream{})

	imported, err := svc.ImportAccounts(context.Background(), []ImportInput{{
		AccessToken: "at-import-sync-failure",
		Email:       "sync-failure@example.com",
	}}, nil, true, false)
	if err != nil {
		t.Fatalf("ImportAccounts failed: %v", err)
	}
	if len(imported.Errors) != 1 || imported.Errors[0].Code != "sync_failed" || imported.StatusLabel != "部分完成" {
		t.Fatalf("expected sync failure projection, got %+v", imported)
	}
	foundSyncFailure := false
	for _, event := range imported.Events {
		if event.Action == "sync_account" && event.Status == "failed" && event.Tone == "danger" && strings.Contains(event.Message, "HTTP 502") {
			foundSyncFailure = true
		}
	}
	if !foundSyncFailure {
		t.Fatalf("expected sync failure event with concrete error, got %+v", imported.Events)
	}

	pid, _ := svc.DeleteAsync(nil, MutationError{ID: "missing-account", Code: "not_found", Message: "账号不存在"})
	var progress *OperationProgress
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if current, ok := svc.GetProgress(pid); ok && current.Done {
			progress = current
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if progress == nil {
		t.Fatal("delete progress did not finish")
	}
	if progress.StatusLabel != "失败" || progress.Tone != "danger" || progress.Error == nil || !strings.Contains(*progress.Error, "账号不存在") {
		t.Fatalf("expected admission error in progress, got %+v", progress)
	}
	if len(progress.Events) != 1 || progress.Events[0].Status != "failed" || progress.Events[0].Message != "账号不存在" {
		t.Fatalf("expected admission failure event, got %+v", progress.Events)
	}
}

func TestCleanupImportedAbnormal(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "cleanup.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	svc := NewService(db.GORM, settingsSvc, proxySvc)

	_, err = svc.ImportAccounts(context.Background(), []ImportInput{
		{AccessToken: "at-good", Email: "good@example.com"},
		{AccessToken: "at-bad", Email: "bad@example.com"},
	}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}

	// Mark second account as abnormal
	if err := db.GORM.Model(&database.UpstreamAccount{}).Where("email = ?", "bad@example.com").Updates(map[string]any{
		"status":                "abnormal",
		"last_error":            "401 unauthorized",
		"refresh_token_invalid": true,
	}).Error; err != nil {
		t.Fatal(err)
	}

	targets, _ := svc.ResolveSelection(nil, nil, nil, true)
	// Preview only (remove=false)
	abnCount, removed, events, err := svc.CleanupImportedAbnormal(targets, false)
	if err != nil {
		t.Fatalf("preview cleanup failed: %v", err)
	}
	if abnCount != 1 || len(removed) != 0 || len(events) != 0 {
		t.Fatalf("preview expected abn=1 removed=0 events=0, got abn=%d removed=%v events=%v", abnCount, removed, events)
	}
	// Remove mode
	abnCount, removed, events, err = svc.CleanupImportedAbnormal(targets, true)
	if err != nil {
		t.Fatalf("remove cleanup failed: %v", err)
	}
	if abnCount != 1 || len(removed) != 1 || len(events) != 1 {
		t.Fatalf("remove expected abn=1 removed=1 events=1, got abn=%d removed=%v events=%v", abnCount, removed, events)
	}
	_, totalLeft, _, _ := svc.List(1, 50, "", "all", "all", "all")
	if totalLeft != 1 {
		t.Fatalf("expected 1 healthy account remaining, got %d", totalLeft)
	}
}
