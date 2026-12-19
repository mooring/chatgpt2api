package auth

import (
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
)

func TestAuthAndUserKeyCRUD(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "auth.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc := NewService(db.GORM, "admin-master-secret")

	// Admin auth
	id, err := svc.Authenticate("admin-master-secret")
	if err != nil || !id.IsAdmin() {
		t.Fatalf("expected admin identity, got %+v err=%v", id, err)
	}
	view := svc.ProjectAuthView(id)
	if !view.Authenticated || !view.Capabilities.AdminConsole || view.HomeRoute != "/" {
		t.Fatalf("unexpected admin auth view: %+v", view)
	}

	// Create user key
	uk, rawKey, err := svc.CreateUserKey("studio-tester")
	if err != nil || rawKey == "" || uk.Name != "studio-tester" {
		t.Fatalf("create user key failed: %+v err=%v", uk, err)
	}
	if _, _, err := svc.CreateUserKey("studio-tester"); err != ErrDuplicateName {
		t.Fatalf("expected duplicate name error, got %v", err)
	}

	// Authenticate with user key
	uid, err := svc.Authenticate(rawKey)
	if err != nil || uid.IsAdmin() || !uid.Capabilities.Studio {
		t.Fatalf("expected studio user identity, got %+v err=%v", uid, err)
	}
	uview := svc.ProjectAuthView(uid)
	if uview.HomeRoute != "/studio" {
		t.Fatalf("expected /studio home route, got %q", uview.HomeRoute)
	}

	// Disable user key
	disabled := false
	if _, err := svc.UpdateUserKey(uk.ID, nil, &disabled, nil); err != nil {
		t.Fatalf("disable user key failed: %v", err)
	}
	if _, err := svc.Authenticate(rawKey); err != ErrUnauthorized {
		t.Fatalf("expected unauthorized for disabled key, got %v", err)
	}

	// Delete user key
	if err := svc.DeleteUserKey(uk.ID); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if err := svc.DeleteUserKey(uk.ID); err != ErrNotFound {
		t.Fatalf("expected not found, got %v", err)
	}
}

func TestUserKeyRateLimitRPM(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "auth_rl.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc := NewService(db.GORM, "admin-secret")
	uk, rawKey, err := svc.CreateUserKey("rate-limited-user")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.GORM.Model(&database.UserKey{}).Where("id = ?", uk.ID).Update("rate_limit_rpm", 2).Error; err != nil {
		t.Fatal(err)
	}

	id, err := svc.Authenticate(rawKey)
	if err != nil || id.RateLimitRPM != 2 {
		t.Fatalf("expected RateLimitRPM=2, got %+v err=%v", id, err)
	}
	if !svc.AllowRateLimit(id) || !svc.AllowRateLimit(id) {
		t.Fatal("first 2 requests within RPM should be allowed")
	}
	if svc.AllowRateLimit(id) {
		t.Fatal("3rd request exceeding RPM=2 should be rejected")
	}
	adminID, _ := svc.Authenticate("admin-secret")
	if !svc.AllowRateLimit(adminID) {
		t.Fatal("admin should never be rate-limited")
	}
}
