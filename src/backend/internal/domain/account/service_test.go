package account

import (
	"context"
	"path/filepath"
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
	abnCount, removed, events := svc.CleanupImportedAbnormal(targets, false)
	if abnCount != 1 || len(removed) != 0 || len(events) != 0 {
		t.Fatalf("preview expected abn=1 removed=0 events=0, got abn=%d removed=%v events=%v", abnCount, removed, events)
	}
	// Remove mode
	abnCount, removed, events = svc.CleanupImportedAbnormal(targets, true)
	if abnCount != 1 || len(removed) != 1 || len(events) != 1 {
		t.Fatalf("remove expected abn=1 removed=1 events=1, got abn=%d removed=%v events=%v", abnCount, removed, events)
	}
	_, totalLeft, _, _ := svc.List(1, 50, "", "all", "all", "all")
	if totalLeft != 1 {
		t.Fatalf("expected 1 healthy account remaining, got %d", totalLeft)
	}
}
