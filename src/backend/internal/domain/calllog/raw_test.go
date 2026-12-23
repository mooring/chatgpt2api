package calllog

import (
	"path/filepath"
	"strings"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestRecordRawChatRequestResponse(t *testing.T) {
	dir := t.TempDir()
	db, err := database.Open("sqlite:///" + filepath.ToSlash(filepath.Join(dir, "log.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db.GORM, settingsSvc)
	rawReq := `{"model":"gpt-5.5","messages":[{"role":"user","content":"你好"}]}`
	rawResp := "data: {\"choices\":[{\"delta\":{\"content\":\"你好！\"}}]}\n\ndata: [DONE]\n\n"
	id := svc.Record(RecordInput{
		Endpoint: "/v1/chat/completions", Method: "POST", Model: "gpt-5.5",
		CallType: "chat", Status: "success", HTTPStatus: 200,
		RawRequest: rawReq, RawResponse: rawResp,
	})
	detail, err := svc.GetDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	if detail["raw_request"] != rawReq {
		t.Fatalf("raw_request mismatch: %v", detail["raw_request"])
	}
	if detail["raw_response"] != rawResp {
		t.Fatalf("raw_response mismatch: %v", detail["raw_response"])
	}
	if detail["raw_request_truncated"] != false || detail["raw_response_truncated"] != false {
		t.Fatalf("truncated flags wrong: %v %v", detail["raw_request_truncated"], detail["raw_response_truncated"])
	}

	big := strings.Repeat("x", MaxRawBytes+100)
	id2 := svc.Record(RecordInput{
		Endpoint: "/v1/responses", CallType: "responses", Status: "success",
		RawRequest: big, RawResponse: big,
	})
	detail2, err := svc.GetDetail(id2)
	if err != nil {
		t.Fatal(err)
	}
	if detail2["raw_request_truncated"] != true || detail2["raw_response_truncated"] != true {
		t.Fatalf("expected truncated flags: %v %v", detail2["raw_request_truncated"], detail2["raw_response_truncated"])
	}
	if got := len(detail2["raw_request"].(string)); got > MaxRawBytes {
		t.Fatalf("raw_request not capped: %d", got)
	}
}
