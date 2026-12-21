package auth

import (
	"path/filepath"
	"reflect"
	"testing"

	"chatgpt2api/internal/database"
)

func TestNormalizePlansAndRoutes(t *testing.T) {
	plans, err := NormalizePlans([]string{" Plus ", "plus", "TEAM", "", "self_serve_business_prolite"})
	if err != nil || !reflect.DeepEqual(plans, []string{"plus", "team", "self_serve_business_prolite"}) {
		t.Fatalf("NormalizePlans = %v, %v", plans, err)
	}
	if _, err := NormalizePlans([]string{"bad plan!"}); err == nil {
		t.Fatal("invalid plan must be rejected")
	}
	routes, err := NormalizeRoutes([]string{" Web ", "CODEX", "web"})
	if err != nil || !reflect.DeepEqual(routes, []string{"web", "codex"}) {
		t.Fatalf("NormalizeRoutes = %v, %v", routes, err)
	}
	if _, err := NormalizeRoutes([]string{"api"}); err == nil {
		t.Fatal("invalid route must be rejected")
	}
	empty, err := NormalizePlans(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty plans = %v, %v (empty means unrestricted)", empty, err)
	}
}

func TestUserKeyPlanRouteAccessRoundTrip(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "access.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := NewService(db.GORM, "admin-master-secret")

	uk, rawKey, err := svc.CreateUserKeyWithAccess("plus-only", []string{"Plus"}, []string{"web"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(uk.AllowedPlans, []string{"plus"}) || !reflect.DeepEqual(uk.AllowedRoutes, []string{"web"}) {
		t.Fatalf("view access = %+v", uk)
	}
	id, err := svc.Authenticate(rawKey)
	if err != nil || !reflect.DeepEqual(id.AllowedPlans, []string{"plus"}) || !reflect.DeepEqual(id.AllowedRoutes, []string{"web"}) {
		t.Fatalf("identity access = %+v err=%v", id, err)
	}
	if _, _, err := svc.CreateUserKeyWithAccess("bad-route", nil, []string{"api"}); err == nil {
		t.Fatal("invalid route on create must fail")
	}

	// Clearing with explicit empty slices restores unrestricted semantics.
	emptyPlans, emptyRoutes := []string{}, []string{}
	uk, err = svc.UpdateUserKeyWithAccess(uk.ID, nil, nil, nil, &emptyPlans, &emptyRoutes)
	if err != nil || len(uk.AllowedPlans) != 0 || len(uk.AllowedRoutes) != 0 {
		t.Fatalf("cleared view = %+v err=%v", uk, err)
	}
	id, err = svc.Authenticate(rawKey)
	if err != nil || len(id.AllowedPlans) != 0 || len(id.AllowedRoutes) != 0 || len(id.AllowedGroupIDs) != 0 {
		t.Fatalf("cleared identity must be unrestricted: %+v err=%v", id, err)
	}

	// Admin identity is unrestricted.
	admin, err := svc.Authenticate("admin-master-secret")
	if err != nil || len(admin.AllowedPlans) != 0 || len(admin.AllowedRoutes) != 0 {
		t.Fatalf("admin identity = %+v err=%v", admin, err)
	}
	// Legacy create keeps empty (unrestricted) access in the view as [].
	legacy, _, err := svc.CreateUserKey("legacy")
	if err != nil || legacy.AllowedPlans == nil || legacy.AllowedRoutes == nil || len(legacy.AllowedPlans) != 0 {
		t.Fatalf("legacy view = %+v err=%v", legacy, err)
	}
}
