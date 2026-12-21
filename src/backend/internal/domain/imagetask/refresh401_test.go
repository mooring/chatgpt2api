package imagetask

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/imagestorage"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/imagedb"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
	"chatgpt2api/internal/upstream/oauth"
)

type image401Fixture struct {
	svc         *Service
	accSvc      *account.Service
	settingsSvc *settings.Service
	db          *database.Database
	baseURL     string
	pngB64      string
	pngRaw      []byte
}

func newImage401Fixture(t *testing.T, handler http.HandlerFunc, accounts []account.ImportInput) *image401Fixture {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{G: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	mockUp := httptest.NewServer(handler)
	t.Cleanup(mockUp.Close)

	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "img401.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	catSvc := catalog.NewService(settingsSvc)
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = imageDB.Close() })
	imgStoreSvc, err := imagestorage.NewService(dir, imageDB, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)
	if _, err := accSvc.ImportAccounts(context.Background(), accounts, nil, false, false); err != nil {
		t.Fatal(err)
	}
	svc := NewService(imageDB, settingsSvc, accSvc, catSvc, imgStoreSvc, filter.NewService(settingsSvc), upClient)
	return &image401Fixture{svc: svc, accSvc: accSvc, settingsSvc: settingsSvc, db: db, baseURL: mockUp.URL, pngB64: base64.StdEncoding.EncodeToString(buf.Bytes()), pngRaw: buf.Bytes()}
}

func (f *image401Fixture) accountByEmail(t *testing.T, email string) database.UpstreamAccount {
	t.Helper()
	var acc database.UpstreamAccount
	if err := f.db.GORM.Where("email = ?", email).First(&acc).Error; err != nil {
		t.Fatal(err)
	}
	return acc
}

func codex401Handler(f *image401Fixture, calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer at-old" || r.Header.Get("Authorization") == "Bearer at-1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"token expired"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"image_generation_call\",\"result\":\"%s\"}\n\n", f.pngB64)
		fmt.Fprintln(w, "data: [DONE]")
	}
}

func TestGenerateCodex401RefreshesAndRetriesSameAccount(t *testing.T) {
	var calls atomic.Int32
	var f *image401Fixture
	f = newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		codex401Handler(f, &calls)(w, r)
	}, []account.ImportInput{{AccessToken: "at-old", RefreshToken: "rt-1", Email: "c1@example.com"}})
	f.accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{AccessToken: "at-new"}, false, nil
	})

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "generate", Prompt: "a pixel", Model: "codex-gpt-image-2", N: 1,
	})
	if err != nil || len(res.Assets) != 1 {
		t.Fatalf("expected success after inline refresh, assets=%d err=%v", len(res.Assets), err)
	}
	if calls.Load() != 2 || res.Attempts != 1 || res.Switched {
		t.Fatalf("expected same-account retry, calls=%d attempts=%d switched=%v", calls.Load(), res.Attempts, res.Switched)
	}
	acc := f.accountByEmail(t, "c1@example.com")
	if acc.AccessToken != "at-new" || acc.Status == "abnormal" {
		t.Fatalf("expected refreshed non-abnormal account, got at=%q status=%q", acc.AccessToken, acc.Status)
	}
}

func TestGenerateCodex401TerminalRefreshMarksAbnormalAndSwitches(t *testing.T) {
	var calls atomic.Int32
	var f *image401Fixture
	f = newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		codex401Handler(f, &calls)(w, r)
	}, []account.ImportInput{
		{AccessToken: "at-1", RefreshToken: "rt-1", Email: "c2a@example.com"},
		{AccessToken: "at-2", RefreshToken: "rt-2", Email: "c2b@example.com"},
	})
	f.accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{}, true, errors.New("invalid_grant")
	})

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "generate", Prompt: "a pixel", Model: "codex-gpt-image-2", N: 1,
	})
	if err != nil || len(res.Assets) != 1 || !res.Switched {
		t.Fatalf("expected failover success, assets=%d switched=%v err=%v", len(res.Assets), res.Switched, err)
	}
	if acc := f.accountByEmail(t, "c2a@example.com"); acc.Status != "abnormal" {
		t.Fatalf("terminal refresh must mark account abnormal, got status=%q", acc.Status)
	}
}

func TestGenerateCodex401TransientRefreshSwitchesWithoutAbnormal(t *testing.T) {
	var calls atomic.Int32
	var f *image401Fixture
	f = newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		codex401Handler(f, &calls)(w, r)
	}, []account.ImportInput{
		{AccessToken: "at-1", RefreshToken: "rt-1", Email: "c3a@example.com"},
		{AccessToken: "at-2", RefreshToken: "rt-2", Email: "c3b@example.com"},
	})
	f.accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{}, false, errors.New("HTTP 502")
	})

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "generate", Prompt: "a pixel", Model: "codex-gpt-image-2", N: 1,
	})
	if err != nil || len(res.Assets) != 1 || !res.Switched {
		t.Fatalf("expected failover success, assets=%d switched=%v err=%v", len(res.Assets), res.Switched, err)
	}
	if acc := f.accountByEmail(t, "c3a@example.com"); acc.Status == "abnormal" || acc.RefreshTokenInvalid {
		t.Fatalf("transient refresh error must not mark abnormal, got status=%q rtInvalid=%v", acc.Status, acc.RefreshTokenInvalid)
	}
}

func serveImageSentinel(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/":
		_, _ = w.Write([]byte("<html></html>"))
		return true
	case "/sentinel/chat-requirements/prepare":
		_, _ = w.Write([]byte(`{"prepare_token":"p","proofofwork":{"required":false}}`))
		return true
	case "/sentinel/chat-requirements/finalize":
		_, _ = w.Write([]byte(`{"token":"req-token"}`))
		return true
	}
	return false
}

func TestGenerateWebPrepareRejectedBreaksWithoutFailover(t *testing.T) {
	var prepareCalls atomic.Int32
	f := newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if serveImageSentinel(w, r) {
			return
		}
		if r.URL.Path == "/f/conversation/prepare" {
			prepareCalls.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":"Invalid conversation body"}`))
			return
		}
		http.NotFound(w, r)
	}, []account.ImportInput{
		{AccessToken: "at-1", RefreshToken: "rt-1", Email: "w1a@example.com"},
		{AccessToken: "at-2", RefreshToken: "rt-2", Email: "w1b@example.com"},
	})

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "generate", Prompt: "a pixel", Model: "gpt-image-2", N: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "上游拒绝") {
		t.Fatalf("expected explicit prepare-rejected error, got %v", err)
	}
	if prepareCalls.Load() != 1 || res.Attempts != 1 {
		t.Fatalf("prepare rejection must break without account failover, prepareCalls=%d attempts=%d", prepareCalls.Load(), res.Attempts)
	}
}

func TestGenerateWebUpload401RefreshesAndRetriesSameAccount(t *testing.T) {
	var f *image401Fixture
	var srvURL string
	handler := func(w http.ResponseWriter, r *http.Request) {
		if serveImageSentinel(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/files" && r.Method == http.MethodPost:
			if r.Header.Get("Authorization") == "Bearer at-old" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"detail":"token expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"file_id":"file-ref","upload_url":"` + srvURL + `/blob-upload"}`))
		case r.URL.Path == "/blob-upload":
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/files/file-ref/uploaded":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/f/conversation/prepare":
			_, _ = w.Write([]byte(`{"conduit_token":"ct"}`))
		case r.URL.Path == "/f/conversation":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"conversation_id":"conv-web-1","message":{"id":"m1","author":{"role":"assistant"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-out"}]}}}`)
			fmt.Fprintln(w, "data: [DONE]")
		case r.URL.Path == "/files/file-out/download":
			_, _ = w.Write([]byte(`{"download_url":"` + srvURL + `/blob-out"}`))
		case r.URL.Path == "/blob-out":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(f.pngRaw)
		default:
			http.NotFound(w, r)
		}
	}
	// Dedicated server so upload/download URLs can point back at it.
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()
	srvURL = srv.URL

	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "web401.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	accSvc := account.NewService(db.GORM, settingsSvc, proxy.NewService(db.GORM, settingsSvc))
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	imgStoreSvc, err := imagestorage.NewService(dir, imageDB, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(srv.URL)
	accSvc.SetUpstreamOps(upClient)
	if _, err := accSvc.ImportAccounts(context.Background(), []account.ImportInput{
		{AccessToken: "at-old", RefreshToken: "rt-1", Email: "w2@example.com"},
	}, nil, false, false); err != nil {
		t.Fatal(err)
	}
	accSvc.SetRefreshTokenFunc(func(context.Context, string, string, bool) (oauth.TokenResult, bool, error) {
		return oauth.TokenResult{AccessToken: "at-new"}, false, nil
	})
	svc := NewService(imageDB, settingsSvc, accSvc, catalog.NewService(settingsSvc), imgStoreSvc, filter.NewService(settingsSvc), upClient)
	f = &image401Fixture{svc: svc, accSvc: accSvc, db: db}
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	f.pngRaw = buf.Bytes()

	res, err := svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "edit", Prompt: "edit it", Model: "gpt-image-2", N: 1,
		ReferenceImgs: [][]byte{buf.Bytes()},
	})
	if err != nil || len(res.Assets) != 1 {
		t.Fatalf("expected upload 401 refresh retry success, assets=%d err=%v logs=%+v", len(res.Assets), err, res.AttemptLogs)
	}
	if res.Attempts != 1 || res.Switched {
		t.Fatalf("expected same-account retry, attempts=%d switched=%v", res.Attempts, res.Switched)
	}
	var acc database.UpstreamAccount
	if err := db.GORM.Where("email = ?", "w2@example.com").First(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if acc.AccessToken != "at-new" || acc.Status == "abnormal" {
		t.Fatalf("expected refreshed non-abnormal account, got at=%q status=%q", acc.AccessToken, acc.Status)
	}
	// Prompt persisted on the gallery row (item 6).
	page := imgStoreSvc.QueryGallery("", "", "", "edit it", 1, 24)
	if page.Total != 1 || page.Items[0].Prompt != "edit it" {
		t.Fatalf("expected prompt persisted and searchable, got %+v", page)
	}
}
