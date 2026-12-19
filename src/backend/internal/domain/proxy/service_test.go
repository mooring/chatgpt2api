package proxy

import (
	"errors"
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestProxyGroupsDefaultsImportAndEgress(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "proxy.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db.GORM, settingsSvc)

	// Import nodes
	imp := svc.ImportNodes("http://127.0.0.1:7890,2\nsocks5://127.0.0.1:1080\nhttp://127.0.0.1:7890\nbad-url", nil)
	if imp.AddedCount != 2 || imp.DuplicateCount != 1 || imp.InvalidCount != 1 {
		t.Fatalf("unexpected import result: %+v", imp)
	}

	name := "Pool A"
	strategy := "round_robin"
	nodes := []ProxyNode{
		{Name: "N1", URL: "http://127.0.0.1:7890", Enabled: true},
		{Name: "N2", URL: "socks5://127.0.0.1:1080", Enabled: true},
	}
	mut, err := svc.UpsertGroup(GroupPatch{Name: &name, Strategy: &strategy, Nodes: &nodes})
	if err != nil {
		t.Fatalf("UpsertGroup failed: %v", err)
	}

	// Set default egress to group
	if _, err := svc.SaveDefaults(ProxyReference{Mode: "group", GroupID: mut.Group.ID}, nil); err != nil {
		t.Fatalf("SaveDefaults failed: %v", err)
	}

	// Cannot delete referenced group
	if _, err := svc.DeleteGroup(mut.Group.ID); !errors.Is(err, ErrInUse) {
		t.Fatalf("expected ErrInUse, got %v", err)
	}

	// Round-robin resolution
	u1, src1 := svc.ResolveEgress("", "", "", "", "", "")
	u2, src2 := svc.ResolveEgress("", "", "", "", "", "")
	if u1 == u2 || src1 != "group:"+mut.Group.ID || src2 != src1 {
		t.Fatalf("expected round-robin between nodes, got %q and %q", u1, u2)
	}
	// Account direct override wins
	uDirect, srcDirect := svc.ResolveEgress("direct", "", "", "", "", "")
	if uDirect != "" || srcDirect != "direct" {
		t.Fatalf("expected direct override, got %q %q", uDirect, srcDirect)
	}
}
