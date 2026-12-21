package chatgpt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestClearConversationsPatchAndStatus(t *testing.T) {
	status := http.StatusOK
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"detail":"nope"}`))
	}))
	defer srv.Close()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "clear.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)
	acc := database.UpstreamAccount{AccessToken: "tok", WorkspaceID: "ws-1"}

	out := cli.ClearConversations(context.Background(), acc, "")
	if out.Error != "" || out.StatusCode != 200 {
		t.Fatalf("success outcome=%+v", out)
	}
	if gotMethod != http.MethodPatch || gotPath != "/conversations" || gotBody["is_visible"] != false {
		t.Fatalf("request %s %s body=%v", gotMethod, gotPath, gotBody)
	}

	status = http.StatusUnauthorized
	out = cli.ClearConversations(context.Background(), acc, "")
	if out.StatusCode != 401 || out.Error == "" {
		t.Fatalf("401 outcome=%+v", out)
	}
	status = http.StatusInternalServerError
	out = cli.ClearConversations(context.Background(), acc, "")
	if out.StatusCode != 500 || out.Error == "" {
		t.Fatalf("500 outcome=%+v", out)
	}
}
