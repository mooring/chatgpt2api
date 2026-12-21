package imagetask

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"chatgpt2api/internal/domain/account"
)

// webTextOrImageHandler serves sentinel + prepare, then a conversation SSE
// whose content depends on the bearer token: tokens in textByToken get an
// assistant text reply (also via conversation poll), others get an image.
func webTextOrImageHandler(f *image401Fixture, textByToken map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if serveImageSentinel(w, r) {
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.URL.Path == "/f/conversation/prepare":
			_, _ = w.Write([]byte(`{"conduit_token":"ct"}`))
		case r.URL.Path == "/f/conversation":
			w.Header().Set("Content-Type", "text/event-stream")
			if text, ok := textByToken[auth]; ok {
				fmt.Fprintf(w, "data: {\"conversation_id\":\"conv-%s\",\"message\":{\"id\":\"m1\",\"author\":{\"role\":\"assistant\"},\"content\":{\"content_type\":\"text\",\"parts\":[%q]}}}\n\n", auth, text)
			} else {
				fmt.Fprintln(w, `data: {"conversation_id":"conv-img","message":{"id":"m1","author":{"role":"assistant"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-out"}]}}}`)
			}
			fmt.Fprintln(w, "data: [DONE]")
		case strings.HasPrefix(r.URL.Path, "/conversation/conv-"):
			token := strings.TrimPrefix(r.URL.Path, "/conversation/conv-")
			text := textByToken[token]
			fmt.Fprintf(w, `{"mapping":{"n1":{"message":{"id":"m1","author":{"role":"assistant"},"status":"finished_successfully","content":{"parts":[%q]}}}}}`, text)
		case r.URL.Path == "/files/file-out/download":
			// DownloadAsset resolves via base URL; point at this server is
			// handled by returning a data path the client then fetches —
			// instead serve bytes through the download_url host rewrite
			// used by the fixture server URL stored on the client.
			_, _ = w.Write([]byte(`{"download_url":"` + downloadBase(f) + `/blob-out"}`))
		case r.URL.Path == "/blob-out":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(f.pngRaw)
		default:
			http.NotFound(w, r)
		}
	}
}

func downloadBase(f *image401Fixture) string {
	return strings.TrimSuffix(f.baseURL, "/")
}

func patchPollFast(t *testing.T, f *image401Fixture) {
	t.Helper()
	rev := f.settingsSvc.GetView().Revision
	payload := `{"revision":"` + rev + `","image_poll_initial_wait_secs":0,"image_poll_interval_secs":0.5,"image_settle_enabled":false}`
	if _, err := f.settingsSvc.Patch([]byte(payload)); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateQuotaTextCoolsAndSwitchesAccount(t *testing.T) {
	var f *image401Fixture
	f = newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		webTextOrImageHandler(f, map[string]string{
			"at-1": "You've reached your image generation limit. Please try again in 2 hours.",
		})(w, r)
	}, []account.ImportInput{
		{AccessToken: "at-1", Email: "q1@example.com"},
		{AccessToken: "at-2", Email: "q2@example.com"},
	})
	patchPollFast(t, f)

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "generate", Prompt: "a pixel", Model: "gpt-image-2", N: 1,
	})
	if err != nil || len(res.Assets) != 1 || !res.Switched {
		t.Fatalf("quota text must cool account and fail over, assets=%d switched=%v err=%v logs=%+v",
			len(res.Assets), res.Switched, err, res.AttemptLogs)
	}
	acc := f.accountByEmail(t, "q1@example.com")
	if acc.ImageCooldownUntil < time.Now().Add(110*time.Minute).Unix() || acc.ImageCooldownStreak != 1 {
		t.Fatalf("quota account must cool ~2h streak=1, got until=%d streak=%d", acc.ImageCooldownUntil, acc.ImageCooldownStreak)
	}
	if acc.ImageInflight != 0 {
		t.Fatalf("lease must settle, inflight=%d", acc.ImageInflight)
	}
	acc2 := f.accountByEmail(t, "q2@example.com")
	if acc2.DailyImageCount != 1 || acc2.ImageInflight != 0 {
		t.Fatalf("success account daily=1 inflight=0 expected, got daily=%d inflight=%d", acc2.DailyImageCount, acc2.ImageInflight)
	}
}

func TestGeneratePolicyTextReturnsTextReviewWithoutCooldown(t *testing.T) {
	var f *image401Fixture
	f = newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		webTextOrImageHandler(f, map[string]string{
			"at-1": "I can't create that image because it violates our content policy.",
			"at-2": "I can't create that image because it violates our content policy.",
		})(w, r)
	}, []account.ImportInput{
		{AccessToken: "at-1", Email: "p1@example.com"},
		{AccessToken: "at-2", Email: "p2@example.com"},
	})
	patchPollFast(t, f)

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "generate", Prompt: "a pixel", Model: "gpt-image-2", N: 1,
	})
	if err != nil || res.TextReview == "" || res.Attempts != 1 || res.Switched {
		t.Fatalf("policy text must return text_review without failover, res=%+v err=%v", res, err)
	}
	acc := f.accountByEmail(t, "p1@example.com")
	if acc.ImageCooldownUntil != 0 || acc.DailyImageCount != 0 || acc.ImageInflight != 0 {
		t.Fatalf("policy must not cool or count daily, got until=%d daily=%d inflight=%d",
			acc.ImageCooldownUntil, acc.DailyImageCount, acc.ImageInflight)
	}
}

func TestGenerateUploadProtectionCoolsUploadTrackOnly(t *testing.T) {
	var f *image401Fixture
	handler := func(w http.ResponseWriter, r *http.Request) {
		if serveImageSentinel(w, r) {
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.URL.Path == "/files" && r.Method == http.MethodPost:
			if auth == "at-1" {
				w.Header().Set("Retry-After", "600")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail":{"code":"upload_protection_limit_exceeded","message":"upload protection limit exceeded"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"file_id":"file-ref","upload_url":"` + downloadBase(f) + `/blob-upload"}`))
		case r.URL.Path == "/blob-upload":
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/files/file-ref/uploaded":
			w.WriteHeader(http.StatusOK)
		default:
			webTextOrImageHandler(f, nil)(w, r)
		}
	}
	f = newImage401Fixture(t, handler, []account.ImportInput{
		{AccessToken: "at-1", Email: "u1@example.com"},
		{AccessToken: "at-2", Email: "u2@example.com"},
	})
	patchPollFast(t, f)

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "admin", Mode: "edit", Prompt: "edit it", Model: "gpt-image-2", N: 1,
		ReferenceImgs: [][]byte{f.pngRaw},
	})
	if err != nil || len(res.Assets) != 1 || !res.Switched {
		t.Fatalf("upload limit must fail over, assets=%d switched=%v err=%v logs=%+v",
			len(res.Assets), res.Switched, err, res.AttemptLogs)
	}
	acc := f.accountByEmail(t, "u1@example.com")
	if acc.UploadCooldownUntil < time.Now().Add(9*time.Minute).Unix() || acc.UploadCooldownStreak != 1 {
		t.Fatalf("upload track must cool ~10m (Retry-After) streak=1, got until=%d streak=%d",
			acc.UploadCooldownUntil, acc.UploadCooldownStreak)
	}
	if acc.ImageCooldownUntil != 0 || acc.ImageInflight != 0 || acc.UploadInflight != 0 {
		t.Fatalf("image track must stay uncooled and leases settled, got imageUntil=%d inflight=%d/%d",
			acc.ImageCooldownUntil, acc.ImageInflight, acc.UploadInflight)
	}
}
