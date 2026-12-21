package chatgpt

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/imroc/req/v3"
)

func imageModelSlug(model string) string {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if normalized == "gpt-image-2" {
		return "gpt-5-3"
	}
	if normalized == "codex-gpt-image-2" || strings.HasSuffix(normalized, "-codex-gpt-image-2") {
		return "codex-gpt-image-2"
	}
	return "auto"
}

func (c *Client) prepareImageConversation(
	ctx context.Context,
	cli *req.Client,
	baseHeaders map[string]string,
	prompt string,
	model string,
) (string, error) {
	path := "/backend-api/f/conversation/prepare"
	headers := cloneHeaders(baseHeaders)
	headers["Accept"] = "*/*"
	headers["Content-Type"] = "application/json"
	setTargetHeaders(headers, path)
	payload := map[string]any{
		"action":                 "next",
		"fork_from_shared_post":  false,
		"parent_message_id":      uuid.NewString(),
		"model":                  imageModelSlug(model),
		"client_prepare_state":   "success",
		"timezone_offset_min":    -480,
		"timezone":               "Asia/Shanghai",
		"conversation_mode":      map[string]string{"kind": "primary_assistant"},
		"system_hints":           []string{"picture_v2"},
		"supports_buffering":     true,
		"supported_encodings":    []string{"v1"},
		"client_contextual_info": map[string]string{"app_name": "chatgpt.com"},
		"partial_query": map[string]any{
			"id":     uuid.NewString(),
			"author": map[string]string{"role": "user"},
			"content": map[string]any{
				"content_type": "text",
				"parts":        []any{prompt},
			},
		},
	}
	resp, err := cli.R().SetContext(ctx).SetHeaders(headers).SetBody(payload).Post(c.baseURL + "/f/conversation/prepare")
	if err != nil {
		return "", fmt.Errorf("image conversation prepare failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		return "", newUpstreamErrorWithHeaders(resp.StatusCode, resp.Bytes(), resp.Header)
	}
	var out struct {
		ConduitToken string `json:"conduit_token"`
	}
	if err := json.Unmarshal(resp.Bytes(), &out); err != nil {
		return "", fmt.Errorf("image conversation prepare response invalid: %w", err)
	}
	return strings.TrimSpace(out.ConduitToken), nil
}

func buildImageConversationPayload(prompt string, model string, references []UploadedFile) map[string]any {
	parts := make([]any, 0, len(references)+1)
	attachments := make([]map[string]any, 0, len(references))
	for _, ref := range references {
		parts = append(parts, map[string]any{
			"content_type":  "image_asset_pointer",
			"asset_pointer": "file-service://" + ref.FileID,
			"width":         ref.Width,
			"height":        ref.Height,
			"size_bytes":    ref.FileSize,
		})
		attachments = append(attachments, map[string]any{
			"id":       ref.FileID,
			"mimeType": ref.MimeType,
			"name":     ref.FileName,
			"size":     ref.FileSize,
			"width":    ref.Width,
			"height":   ref.Height,
		})
	}
	parts = append(parts, prompt)
	content := map[string]any{
		"content_type": "text",
		"parts":        []any{prompt},
	}
	if len(references) > 0 {
		content = map[string]any{
			"content_type": "multimodal_text",
			"parts":        parts,
		}
	}
	metadata := map[string]any{
		"developer_mode_connector_ids": []any{},
		"selected_github_repos":        []any{},
		"selected_all_github_repos":    false,
		"system_hints":                 []string{"picture_v2"},
		"serialization_metadata":       map[string]any{"custom_symbol_offsets": []any{}},
	}
	if len(attachments) > 0 {
		metadata["attachments"] = attachments
	}
	return map[string]any{
		"action": "next",
		"messages": []map[string]any{{
			"id":          uuid.NewString(),
			"author":      map[string]string{"role": "user"},
			"create_time": float64(time.Now().UnixNano()) / 1e9,
			"content":     content,
			"metadata":    metadata,
		}},
		"parent_message_id":        uuid.NewString(),
		"model":                    imageModelSlug(model),
		"client_prepare_state":     "sent",
		"timezone_offset_min":      -480,
		"timezone":                 "Asia/Shanghai",
		"conversation_mode":        map[string]string{"kind": "primary_assistant"},
		"enable_message_followups": true,
		"system_hints":             []string{"picture_v2"},
		"supports_buffering":       true,
		"supported_encodings":      []string{"v1"},
		"client_contextual_info": map[string]any{
			"is_dark_mode":      false,
			"time_since_loaded": 1200,
			"page_height":       1072,
			"page_width":        1724,
			"pixel_ratio":       1.2,
			"screen_height":     1440,
			"screen_width":      2560,
			"app_name":          "chatgpt.com",
		},
		"paragen_cot_summary_display_override": "allow",
		"force_parallel_switch":                "auto",
	}
}
