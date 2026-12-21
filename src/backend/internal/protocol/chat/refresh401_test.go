package chat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
	"chatgpt2api/internal/upstream/oauth"
)

func newChat401Service(t *testing.T, handler http.HandlerFunc, accounts []account.ImportInput) (*Service, *account.Service, *database.Database) {
	t.Helper()
	mockUp := httptest.NewServer(handler)
	t.Cleanup(mockUp.Close)
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "chat401.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	settingsSvc, _ := settings.NewService(db.GORM)
	accSvc := account.NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)
	if _, err := accSvc.ImportAccounts(context.Background(), accounts, nil, false, false); err != nil {
		t.Fatal(err)
	}
	return NewService(settingsSvc, accSvc, catalog.NewService(settingsSvc), filter.NewService(settingsSvc), upClient), accSvc, db
}

func chat401Handler(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		calls.Add(1)
		if auth := r.Header.Get("Authorization"); auth == "Bearer at-old" || auth == "Bearer at-1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"token expired"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"conversation_id":"conv-401","message":{"id":"m1","author":{"role":"assistant"},"content":{"parts":["recovered"]}}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}
}

func TestExecuteConversation401RefreshesAndRetriesSameAccount(t *testing.T) {
	var calls atomic.Int32
	svc, accSvc, db := newChat401Service(t, chat401Handler(&calls), []account.ImportInput{
		{AccessToken: "at-old", RefreshToken: "rt-1", Email: "chat1@example.com"},
	})
	accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{AccessToken: "at-new"}, false, nil
	})

	res, meta, err := svc.ExecuteConversation(context.Background(), "gpt-5.6",
		[]chatgpt.ConversationMessage{{Role: "user", Content: "hi"}}, nil, false, "", nil)
	if err != nil || res.Text != "recovered" {
		t.Fatalf("expected recovery after inline refresh, text=%q err=%v", res.Text, err)
	}
	if calls.Load() != 2 || meta.Attempts != 1 || meta.Switched {
		t.Fatalf("expected same-account retry, calls=%d attempts=%d switched=%v", calls.Load(), meta.Attempts, meta.Switched)
	}
	var acc database.UpstreamAccount
	if err := db.GORM.Where("email = ?", "chat1@example.com").First(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if acc.AccessToken != "at-new" || acc.Status == "abnormal" {
		t.Fatalf("expected refreshed non-abnormal account, got at=%q status=%q", acc.AccessToken, acc.Status)
	}
}

func TestExecuteConversation401TransientRefreshSwitchesWithoutAbnormal(t *testing.T) {
	var calls atomic.Int32
	svc, accSvc, db := newChat401Service(t, chat401Handler(&calls), []account.ImportInput{
		{AccessToken: "at-1", RefreshToken: "rt-1", Email: "chat2a@example.com"},
		{AccessToken: "at-2", RefreshToken: "rt-2", Email: "chat2b@example.com"},
	})
	accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{}, false, errors.New("HTTP 502")
	})

	res, meta, err := svc.ExecuteConversation(context.Background(), "gpt-5.6",
		[]chatgpt.ConversationMessage{{Role: "user", Content: "hi"}}, nil, false, "", nil)
	if err != nil || res.Text != "recovered" || !meta.Switched {
		t.Fatalf("expected failover recovery, text=%q switched=%v err=%v", res.Text, meta.Switched, err)
	}
	var acc database.UpstreamAccount
	if err := db.GORM.Where("email = ?", "chat2a@example.com").First(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if acc.Status == "abnormal" {
		t.Fatalf("transient refresh error must not mark abnormal, got status=%q", acc.Status)
	}
}

func TestExecuteConversation401TerminalRefreshMarksAbnormalAndSwitches(t *testing.T) {
	var calls atomic.Int32
	svc, accSvc, db := newChat401Service(t, chat401Handler(&calls), []account.ImportInput{
		{AccessToken: "at-1", RefreshToken: "rt-1", Email: "chat3a@example.com"},
		{AccessToken: "at-2", RefreshToken: "rt-2", Email: "chat3b@example.com"},
	})
	accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{}, true, errors.New("invalid_grant")
	})

	res, meta, err := svc.ExecuteConversation(context.Background(), "gpt-5.6",
		[]chatgpt.ConversationMessage{{Role: "user", Content: "hi"}}, nil, false, "", nil)
	if err != nil || res.Text != "recovered" || !meta.Switched {
		t.Fatalf("expected failover recovery, text=%q switched=%v err=%v", res.Text, meta.Switched, err)
	}
	var acc database.UpstreamAccount
	if err := db.GORM.Where("email = ?", "chat3a@example.com").First(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if acc.Status != "abnormal" {
		t.Fatalf("terminal refresh must mark abnormal, got status=%q", acc.Status)
	}
}

func TestHTTPStatusFromErrPrepareRejectedMaps422(t *testing.T) {
	err := &chatgpt.UpstreamError{StatusCode: http.StatusBadRequest, Message: "Invalid conversation body", PrepareRejected: true}
	if got := httpStatusFromErr(err); got != http.StatusUnprocessableEntity {
		t.Fatalf("prepare-rejected must map to 422, got %d", got)
	}
	plain := &chatgpt.UpstreamError{StatusCode: http.StatusBadRequest, Message: "other"}
	if got := httpStatusFromErr(plain); got != http.StatusBadRequest {
		t.Fatalf("plain 400 must stay 400, got %d", got)
	}
}
