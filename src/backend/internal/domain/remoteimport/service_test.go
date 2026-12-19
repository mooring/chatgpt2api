package remoteimport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
)

func newRemoteImportTestService(t *testing.T) *Service {
	t.Helper()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "remote.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	accountSvc := account.NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	return NewService(db.GORM, accountSvc)
}

func waitImportJobTerminal(t *testing.T, svc *Service, sourceID string) *ImportJob {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		job := svc.GetJob(sourceID)
		if job != nil && job.Terminal {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("import job %s did not finish", sourceID)
	return nil
}

func TestCPAImportFailureProgressIncludesConcreteError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusInternalServerError)
	}))
	defer server.Close()

	svc := newRemoteImportTestService(t)
	pool, err := svc.CreateCPAPool("CPA", server.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	started, err := svc.StartCPAImport(pool.ID, []string{"bad.json"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if started == nil {
		t.Fatal("expected started job")
	}
	job := waitImportJobTerminal(t, svc, pool.ID)
	if job.Failed != 1 || len(job.Errors) != 1 || job.Errors[0].Stage != "fetch" {
		t.Fatalf("expected fetch failure details, got %+v", job)
	}
	if !strings.Contains(job.Errors[0].Error, "HTTP 500") {
		t.Fatalf("expected concrete HTTP error, got %+v", job.Errors[0])
	}
	if job.StatusLabel != "失败" || job.Tone != "danger" || !strings.Contains(job.Error, "HTTP 500") {
		t.Fatalf("expected failed status with concrete error, got %+v", job)
	}
	if len(job.Events) == 0 || job.Events[0].Status != "failed" || !strings.Contains(job.Events[0].Message, "HTTP 500") {
		t.Fatalf("expected failed event with concrete error, got %+v", job.Events)
	}
}

func TestSub2APIImportFailureProgressIncludesConcreteError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/v1/admin/accounts/") {
			http.Error(w, "account source unavailable", http.StatusBadGateway)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	svc := newRemoteImportTestService(t)
	serverView, err := svc.CreateSub2APIServer("Sub2API", server.URL, "", "", "api-key", "")
	if err != nil {
		t.Fatal(err)
	}
	started, err := svc.StartSub2APIImport(serverView.ID, []string{"acc-1"}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if started == nil {
		t.Fatal("expected started job")
	}
	job := waitImportJobTerminal(t, svc, serverView.ID)
	if job.Failed != 1 || len(job.Errors) != 1 || job.Errors[0].Stage != "fetch" {
		t.Fatalf("expected fetch failure details, got %+v", job)
	}
	if !strings.Contains(job.Errors[0].Error, "HTTP 502") {
		t.Fatalf("expected concrete HTTP error, got %+v", job.Errors[0])
	}
	if job.StatusLabel != "失败" || job.Tone != "danger" || !strings.Contains(job.Error, "HTTP 502") {
		t.Fatalf("expected failed status with concrete error, got %+v", job)
	}
	if len(job.Events) == 0 || job.Events[0].Status != "failed" || !strings.Contains(job.Events[0].Message, "HTTP 502") {
		t.Fatalf("expected failed event with concrete error, got %+v", job.Events)
	}

	// Settings connection tests consume the same concrete remote errors.
	groupsServerFailure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "group source unavailable", http.StatusServiceUnavailable)
	}))
	defer groupsServerFailure.Close()
	failingView, err := svc.CreateSub2APIServer("Sub2API failing", groupsServerFailure.URL, "", "", "api-key", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sub2APIGroups(context.Background(), failingView.ID); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected concrete Sub2API groups error, got %v", err)
	}
	if _, err := svc.Sub2APIAccounts(context.Background(), failingView.ID, nil); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected concrete Sub2API accounts error, got %v", err)
	}
}
