package imagetask

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"chatgpt2api/internal/domain/upload"
	"chatgpt2api/internal/imagedb"
)

var refPNG = append([]byte("\x89PNG\r\n\x1a\n"), []byte("ref-payload")...)

func TestTaskRowPersistsUploadRefsNotBase64(t *testing.T) {
	svc := &Service{uploadStore: upload.NewService(t.TempDir())}
	name := strings.Repeat("a", 64) + ".png"
	row := &ImageTaskRow{
		ID:               "task-1",
		OwnerID:          "uk_a",
		ReferenceImgs:    [][]byte{refPNG},
		ReferenceImgRefs: []string{"/api/uploads/" + name},
	}
	persisted := svc.taskRowToRow(row)
	if strings.Contains(persisted.ReferenceImgsJSON, base64.StdEncoding.EncodeToString(refPNG)) {
		t.Fatalf("ReferenceImgsJSON must not contain base64: %s", persisted.ReferenceImgsJSON)
	}
	var list []string
	if err := json.Unmarshal([]byte(persisted.ReferenceImgsJSON), &list); err != nil || len(list) != 1 || list[0] != "/api/uploads/"+name {
		t.Fatalf("persisted refs = %v err=%v", list, err)
	}
	restored := taskRowFromRow(persisted)
	if len(restored.ReferenceImgRefs) != 1 || restored.ReferenceImgRefs[0] != "/api/uploads/"+name {
		t.Fatalf("restored refs = %v", restored.ReferenceImgRefs)
	}
	if len(restored.ReferenceImgs) != 0 {
		t.Fatalf("refs must not be decoded as base64 bytes, got %d", len(restored.ReferenceImgs))
	}
}

func TestTaskRowPersistsRawBytesViaUploadStore(t *testing.T) {
	store := upload.NewService(t.TempDir())
	svc := &Service{uploadStore: store}
	row := &ImageTaskRow{ID: "task-2", OwnerID: "uk_a", ReferenceImgs: [][]byte{refPNG}}
	persisted := svc.taskRowToRow(row)
	var list []string
	if err := json.Unmarshal([]byte(persisted.ReferenceImgsJSON), &list); err != nil || len(list) != 1 {
		t.Fatalf("persisted = %s err=%v", persisted.ReferenceImgsJSON, err)
	}
	name, ok := upload.NameFromURL(list[0])
	if !ok {
		t.Fatalf("raw bytes should persist as upload URL, got %q", list[0])
	}
	data, _, err := store.Read("uk_a", false, name)
	if err != nil || string(data) != string(refPNG) {
		t.Fatalf("stored upload read: err=%v", err)
	}
	// The in-memory row gains the ref so later saves stay URL-only.
	if len(row.ReferenceImgRefs) != 1 || row.ReferenceImgRefs[0] != list[0] {
		t.Fatalf("row refs not backfilled: %v", row.ReferenceImgRefs)
	}
}

func TestTaskRowFromRowLegacyBase64StillParses(t *testing.T) {
	legacy := imagedb.ImageTask{
		ID:                "task-3",
		OwnerID:           "uk_a",
		ReferenceImgsJSON: `["` + base64.StdEncoding.EncodeToString(refPNG) + `"]`,
	}
	restored := taskRowFromRow(legacy)
	if len(restored.ReferenceImgs) != 1 || string(restored.ReferenceImgs[0]) != string(refPNG) {
		t.Fatalf("legacy base64 not parsed: %v", restored.ReferenceImgs)
	}
	if len(restored.ReferenceImgRefs) != 0 {
		t.Fatalf("legacy row should have no refs, got %v", restored.ReferenceImgRefs)
	}
}

func TestResolveReferenceImgsFromRefs(t *testing.T) {
	store := upload.NewService(t.TempDir())
	res, err := store.Save("uk_a", refPNG)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{uploadStore: store}
	req := GenerateRequest{OwnerID: "uk_a", ReferenceImgRefs: []string{res.URL}}
	if err := svc.resolveReferenceImgs(&req); err != nil {
		t.Fatal(err)
	}
	if len(req.ReferenceImgs) != 1 || string(req.ReferenceImgs[0]) != string(refPNG) {
		t.Fatalf("resolved imgs = %v", req.ReferenceImgs)
	}
	// Cross-owner refs must not resolve.
	other := GenerateRequest{OwnerID: "uk_b", ReferenceImgRefs: []string{res.URL}}
	if err := svc.resolveReferenceImgs(&other); err == nil {
		t.Fatal("cross-owner ref must fail")
	}
	// Builtin admin owner may read any upload.
	admin := GenerateRequest{OwnerID: "admin", ReferenceImgRefs: []string{res.URL}}
	if err := svc.resolveReferenceImgs(&admin); err != nil {
		t.Fatalf("admin resolve: %v", err)
	}
}
