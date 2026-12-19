package metrics

import (
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/monitor"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
)

func TestDashboardSwitchRecoveryAndImageStorageStats(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "metrics.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	monSvc := monitor.NewService(dir)
	logSvc := calllog.NewService(db.GORM, settingsSvc)

	logSvc.Record(calllog.RecordInput{
		Endpoint: "/v1/images/generations", Method: "POST", Model: "gpt-image-2",
		CallType: "image", Status: "success", HTTPStatus: 200, DurationMs: 500,
		AccountSwitched: true, AttemptCount: 2,
	})
	logSvc.Record(calllog.RecordInput{
		Endpoint: "/v1/images/generations", Method: "POST", Model: "gpt-image-2",
		CallType: "image", Status: "failed", HTTPStatus: 502, DurationMs: 400,
		AccountSwitched: true, AttemptCount: 2,
	})

	svc := NewService(db, settingsSvc, accSvc, monSvc)
	svc.SetImageStorageStatsProvider(func() map[string]any {
		return map[string]any{"image_count": 7, "image_size_bytes": int64(2048)}
	})

	dash := svc.BuildDashboard()
	storage := dash["storage"].(map[string]any)
	imgSt := storage["image_storage"].(map[string]any)
	if imgSt["status"] != "ok" || imgSt["available"] != true || imgSt["image_count"] != 7 {
		t.Fatalf("unexpected image_storage stats: %+v", imgSt)
	}

	ranges := dash["ranges"].(map[string]any)
	r24 := ranges["24h"].(map[string]any)
	switching := r24["switching"].(map[string]any)
	if switching["requests"] != int64(2) || switching["recovered"] != int64(1) {
		t.Fatalf("unexpected switching stats: %+v", switching)
	}
	ratePtr, ok := switching["recovery_rate"].(*float64)
	if !ok || ratePtr == nil || *ratePtr != 50.0 {
		t.Fatalf("expected recovery_rate=50.0, got %+v", switching["recovery_rate"])
	}
}
