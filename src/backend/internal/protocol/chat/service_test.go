package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
)

func serveMockSentinel(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/":
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html></html>"))
		return true
	case "/sentinel/chat-requirements/prepare":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"prepare_token":"p","proofofwork":{"required":false}}`))
		return true
	case "/sentinel/chat-requirements/finalize":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"req-token"}`))
		return true
	}
	return false
}

func TestChatResponsesAnthropicAndSearchWithMockUpstream(t *testing.T) {
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `data: {"conversation_id":"conv-test-1","message":{"id":"m-1","author":{"role":"assistant"},"content":{"parts":["Hello "]}}}`)
		fmt.Fprintln(w, `data: {"conversation_id":"conv-test-1","message":{"id":"m-1","author":{"role":"assistant"},"content":{"parts":["Hello from Go!"]}}}`)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer mockUp.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "chat.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	catSvc := catalog.NewService(settingsSvc)
	filterSvc := filter.NewService(settingsSvc)
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)

	_, err = accSvc.ImportAccounts(context.Background(), []account.ImportInput{
		{AccessToken: "mock-access-token", Email: "bot@example.com"},
	}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(settingsSvc, accSvc, catSvc, filterSvc, upClient)

	// 1. Non-streaming OpenAI chat completion
	rec := httptest.NewRecorder()
	_, status, err := svc.HandleChatCompletions(context.Background(), rec, "gpt-5.6", []map[string]any{{"role": "user", "content": "hi"}}, "", false, false)
	if err != nil || status != http.StatusOK {
		t.Fatalf("chat completion failed: status=%d err=%v", status, err)
	}
	var chatOut map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &chatOut)
	if chatOut["object"] != "chat.completion" || !strings.Contains(rec.Body.String(), "Hello from Go!") {
		t.Fatalf("unexpected chat completion body: %s", rec.Body.String())
	}

	// 2. Streaming OpenAI chat completion
	recStream := httptest.NewRecorder()
	_, status, err = svc.HandleChatCompletions(context.Background(), recStream, "gpt-5.6", []map[string]any{{"role": "user", "content": "hi stream"}}, "", true, false)
	if err != nil || status != http.StatusOK || !strings.Contains(recStream.Body.String(), "data: [DONE]") {
		t.Fatalf("stream failed: status=%d err=%v body=%s", status, err, recStream.Body.String())
	}

	// 3. OpenAI Responses API
	recResp := httptest.NewRecorder()
	_, status, err = svc.HandleResponses(context.Background(), recResp, map[string]any{"model": "gpt-5.6", "input": "ping"})
	if err != nil || status != http.StatusOK || !strings.Contains(recResp.Body.String(), `"object":"response"`) {
		t.Fatalf("responses failed: status=%d err=%v body=%s", status, err, recResp.Body.String())
	}

	// 4. Anthropic Messages API
	recAnth := httptest.NewRecorder()
	_, status, err = svc.HandleAnthropicMessages(context.Background(), recAnth, map[string]any{
		"model":    "gpt-5.6",
		"messages": []any{map[string]any{"role": "user", "content": "hello anthropic"}},
	})
	if err != nil || status != http.StatusOK || !strings.Contains(recAnth.Body.String(), `"type":"message"`) {
		t.Fatalf("anthropic messages failed: status=%d err=%v body=%s", status, err, recAnth.Body.String())
	}

	// 5. Search
	searchOut, _, err := svc.HandleSearch(context.Background(), "go language")
	if err != nil || searchOut["answer"] != "Hello from Go!" {
		t.Fatalf("search failed: out=%+v err=%v", searchOut, err)
	}
}

func TestConversationGeneratedImagesAreSavedAndReturned(t *testing.T) {
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `data: {"conversation_id":"conv-chat-img","message":{"id":"m-1","author":{"role":"assistant"},"content":{"content_type":"multimodal_text","parts":["这是生成的图片：",{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-chat-out"}]}}}`)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer mockUp.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "chat_img.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	catSvc := catalog.NewService(settingsSvc)
	filterSvc := filter.NewService(settingsSvc)
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)
	_, err = accSvc.ImportAccounts(context.Background(), []account.ImportInput{
		{AccessToken: "mock-token", Email: "chat-img@example.com"},
	}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(settingsSvc, accSvc, catSvc, filterSvc, upClient)
	var savedIDs []string
	var savedPrompt string
	svc.SetConversationImageSaver(func(ctx context.Context, acc database.UpstreamAccount, proxyURL string, fileIDs []string, prompt string) ([]string, error) {
		savedIDs = append([]string(nil), fileIDs...)
		savedPrompt = prompt
		return []string{"/images/2026-12-19/chat-generated.png"}, nil
	})

	rec := httptest.NewRecorder()
	meta, status, err := svc.HandleChatCompletions(context.Background(), rec, "gpt-5.6", []map[string]any{{"role": "user", "content": "draw a cat"}}, "", false, false)
	if err != nil || status != http.StatusOK {
		t.Fatalf("chat completion with image failed: status=%d err=%v", status, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	choices, _ := payload["choices"].([]any)
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	content, _ := msg["content"].(string)
	if !strings.Contains(content, "这是生成的图片：") || !strings.Contains(content, "![image_1](/images/2026-12-19/chat-generated.png)") {
		t.Fatalf("expected saved image markdown in chat content, got %q", content)
	}
	if len(savedIDs) != 1 || savedIDs[0] != "file-chat-out" || savedPrompt != "draw a cat" {
		t.Fatalf("unexpected saver input ids=%v prompt=%q", savedIDs, savedPrompt)
	}
	if len(meta.ImageURLs) != 1 || meta.ImageURLs[0] != "/images/2026-12-19/chat-generated.png" {
		t.Fatalf("expected image URLs in meta, got %+v", meta.ImageURLs)
	}

	recStream := httptest.NewRecorder()
	meta, status, err = svc.HandleChatCompletions(context.Background(), recStream, "gpt-5.6", []map[string]any{{"role": "user", "content": "draw a second cat"}}, "", true, false)
	if err != nil || status != http.StatusOK {
		t.Fatalf("streaming chat completion with image failed: status=%d err=%v", status, err)
	}
	if !strings.Contains(recStream.Body.String(), "![image_1](/images/2026-12-19/chat-generated.png)") || !strings.Contains(recStream.Body.String(), "data: [DONE]") {
		t.Fatalf("expected streamed image markdown, got %s", recStream.Body.String())
	}
	if len(meta.ImageURLs) != 1 {
		t.Fatalf("expected streaming image URLs in meta, got %+v", meta.ImageURLs)
	}
}

func TestResponsesToolsAnthropicToolUseAndCacheReplay(t *testing.T) {
	upstreamHits := 0
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		upstreamHits++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if upstreamHits == 1 {
			// Return an Anthropic tool_use JSON block
			fmt.Fprintln(w, `data: {"conversation_id":"conv-tool","message":{"id":"m-1","author":{"role":"assistant"},"content":{"parts":["{\"tool_use\":{\"name\":\"get_weather\",\"input\":{\"city\":\"Tokyo\"}}}"]}}}`)
		} else {
			fmt.Fprintln(w, `data: {"conversation_id":"conv-cache","message":{"id":"m-2","author":{"role":"assistant"},"content":{"parts":["Cached reply text"]}}}`)
		}
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer mockUp.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "chat_adv.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	// Enable chat completion cache with 60s TTL
	patchPayload, _ := json.Marshal(map[string]any{
		"revision":           settingsSvc.GetView().Revision,
		"chat_cache_enabled": true,
		"chat_cache_ttl":     60,
	})
	if _, err := settingsSvc.Patch(patchPayload); err != nil {
		t.Fatal(err)
	}
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	catSvc := catalog.NewService(settingsSvc)
	filterSvc := filter.NewService(settingsSvc)
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)

	_, err = accSvc.ImportAccounts(context.Background(), []account.ImportInput{
		{AccessToken: "mock-token", Email: "adv@example.com"},
	}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(settingsSvc, accSvc, catSvc, filterSvc, upClient)
	svc.SetImageGenerator(func(ctx context.Context, model, prompt string) (string, string, error) {
		return "iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB", "/images/test.png", nil
	})

	// 1. Anthropic tool_use parsing
	recTool := httptest.NewRecorder()
	_, status, err := svc.HandleAnthropicMessages(context.Background(), recTool, map[string]any{
		"model":    "gpt-5.6",
		"messages": []any{map[string]any{"role": "user", "content": "weather in Tokyo?"}},
		"tools":    []any{map[string]any{"name": "get_weather", "description": "get city weather"}},
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("anthropic tool_use failed: status=%d err=%v", status, err)
	}
	if !strings.Contains(recTool.Body.String(), `"type":"tool_use"`) || !strings.Contains(recTool.Body.String(), `"stop_reason":"tool_use"`) {
		t.Fatalf("expected tool_use response, got %s", recTool.Body.String())
	}

	// 2. ChatCompletionCache hit + SSE stream replay (2nd & 3rd calls should NOT hit upstream again)
	hitsBefore := upstreamHits
	rec1 := httptest.NewRecorder()
	_, status, err = svc.HandleChatCompletions(context.Background(), rec1, "gpt-5.6", []map[string]any{{"role": "user", "content": "same prompt"}}, "", false, false)
	if err != nil || status != http.StatusOK || !strings.Contains(rec1.Body.String(), "Cached reply text") {
		t.Fatalf("first cached call failed: status=%d err=%v body=%s", status, err, rec1.Body.String())
	}
	rec2 := httptest.NewRecorder()
	_, status, err = svc.HandleChatCompletions(context.Background(), rec2, "gpt-5.6", []map[string]any{{"role": "user", "content": "same prompt"}}, "", false, false)
	if err != nil || status != http.StatusOK || !strings.Contains(rec2.Body.String(), "Cached reply text") {
		t.Fatalf("second cached call failed: status=%d err=%v body=%s", status, err, rec2.Body.String())
	}
	rec3 := httptest.NewRecorder()
	_, status, err = svc.HandleChatCompletions(context.Background(), rec3, "gpt-5.6", []map[string]any{{"role": "user", "content": "same prompt"}}, "", true, false)
	if err != nil || status != http.StatusOK || !strings.Contains(rec3.Body.String(), "Cached reply text") || !strings.Contains(rec3.Body.String(), "data: [DONE]") {
		t.Fatalf("stream cache replay failed: status=%d err=%v body=%s", status, err, rec3.Body.String())
	}
	if upstreamHits != hitsBefore+1 {
		t.Fatalf("expected exactly 1 upstream hit for 3 identical requests, got %d", upstreamHits-hitsBefore)
	}

	// 3. Responses API with image_generation tool
	recImg := httptest.NewRecorder()
	_, status, err = svc.HandleResponses(context.Background(), recImg, map[string]any{
		"model": "gpt-5.6",
		"input": "draw a tiny dot",
		"tools": []any{map[string]any{"type": "image_generation"}},
	})
	if err != nil || status != http.StatusOK || !strings.Contains(recImg.Body.String(), `"type":"image_generation_call"`) {
		t.Fatalf("responses image_generation failed: status=%d err=%v body=%s", status, err, recImg.Body.String())
	}

	// 4. Responses API with web_search tool (SSE)
	recWeb := httptest.NewRecorder()
	_, status, err = svc.HandleResponses(context.Background(), recWeb, map[string]any{
		"model":  "gpt-5.6",
		"input":  "latest go version",
		"stream": true,
		"tools":  []any{map[string]any{"type": "web_search"}},
	})
	if err != nil || status != http.StatusOK || !strings.Contains(recWeb.Body.String(), "response.completed") {
		t.Fatalf("responses web_search stream failed: status=%d err=%v body=%s", status, err, recWeb.Body.String())
	}
}

func TestThinkingEffortNormalizationAndForwarding(t *testing.T) {
	if NormalizeThinkingEffort("xhigh") != "extended" || NormalizeThinkingEffort("high") != "high" || NormalizeThinkingEffort("none") != "" {
		t.Fatalf("unexpected NormalizeThinkingEffort results")
	}
	if ThinkingEffortFromMap(map[string]any{"reasoning": map[string]any{"effort": "xhigh"}}) != "extended" {
		t.Fatalf("expected nested reasoning.effort=xhigh -> extended")
	}

	var seenEffort string
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenEffort, _ = body["thinking_effort"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `data: {"conversation_id":"conv-eff","message":{"id":"m-1","author":{"role":"assistant"},"content":{"parts":["thoughtful answer"]}}}`)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer mockUp.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "chat_eff.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	catSvc := catalog.NewService(settingsSvc)
	filterSvc := filter.NewService(settingsSvc)
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)
	_, _ = accSvc.ImportAccounts(context.Background(), []account.ImportInput{{AccessToken: "tok", Email: "eff@example.com"}}, nil, false, false)

	svc := NewService(settingsSvc, accSvc, catSvc, filterSvc, upClient)
	rec := httptest.NewRecorder()
	_, status, err := svc.HandleChatCompletions(context.Background(), rec, "gpt-5.6", []map[string]any{{"role": "user", "content": "think hard"}}, "", false, false, "xhigh")
	if err != nil || status != http.StatusOK || seenEffort != "extended" {
		t.Fatalf("expected thinking_effort=extended forwarded, got status=%d effort=%q err=%v", status, seenEffort, err)
	}
}
