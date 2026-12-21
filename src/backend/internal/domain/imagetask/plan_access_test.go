package imagetask

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"chatgpt2api/internal/domain/account"
)

// generateOneSlot must pass the key's plans/routes/groups into selection:
// a plus-only key with only a free account gets no_authorized_image_account,
// and a matching plan generates normally.
func TestGenerateRespectsAllowedPlans(t *testing.T) {
	var f *image401Fixture
	f = newImage401Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		webTextOrImageHandler(f, nil)(w, r)
	}, []account.ImportInput{
		{AccessToken: "at-1", Email: "free@example.com"},
	})
	patchPollFast(t, f)
	acc := f.accountByEmail(t, "free@example.com")
	if err := f.db.GORM.Model(&acc).Updates(map[string]any{"plan_type": "free", "group_id": "g1"}).Error; err != nil {
		t.Fatal(err)
	}

	_, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "uk_1", Mode: "generate", Prompt: "a pixel", Model: "gpt-image-2", N: 1,
		AllowedPlans: []string{"plus"},
	})
	var noAcc *account.NoImageAccountError
	if !errors.As(err, &noAcc) || noAcc.Code != "no_authorized_image_account" {
		t.Fatalf("plus-only key err=%v noAcc=%+v", err, noAcc)
	}

	_, err = f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "uk_1", Mode: "generate", Prompt: "a pixel", Model: "gpt-image-2", N: 1,
		AllowedGroupIDs: []string{"other"},
	})
	if !errors.As(err, &noAcc) || noAcc.Code != "no_authorized_image_account" {
		t.Fatalf("group-restricted key err=%v noAcc=%+v", err, noAcc)
	}

	res, err := f.svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID: "uk_1", Mode: "generate", Prompt: "a pixel", Model: "gpt-image-2", N: 1,
		AllowedPlans: []string{"free"}, AllowedRoutes: []string{"web"}, AllowedGroupIDs: []string{"g1"},
	})
	if err != nil || len(res.Assets) != 1 {
		t.Fatalf("matching access must generate: assets=%d err=%v logs=%+v", len(res.Assets), err, res.AttemptLogs)
	}
}
