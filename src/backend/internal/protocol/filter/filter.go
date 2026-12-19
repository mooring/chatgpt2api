package filter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/upstream/tlsclient"
)

var ErrContentBlocked = errors.New("content blocked by policy")

type Service struct {
	settingsSvc *settings.Service
}

func NewService(settingsSvc *settings.Service) *Service {
	return &Service{settingsSvc: settingsSvc}
}

// CheckPrompt checks configured sensitive words and optional AI content review.
func (s *Service) CheckPrompt(ctx context.Context, text string) error {
	cfg := s.settingsSvc.Get()
	lower := strings.ToLower(text)
	for _, word := range cfg.SensitiveWords {
		w := strings.ToLower(strings.TrimSpace(word))
		if w != "" && strings.Contains(lower, w) {
			return fmt.Errorf("%w: matched sensitive word", ErrContentBlocked)
		}
	}
	if cfg.AIReview.Enabled && strings.TrimSpace(cfg.AIReview.BaseURL) != "" && strings.TrimSpace(cfg.AIReview.APIKey) != "" {
		return s.runAIReview(ctx, cfg.AIReview, text)
	}
	return nil
}

func (s *Service) runAIReview(ctx context.Context, rev settings.AIReview, text string) error {
	base := strings.TrimRight(strings.TrimSpace(rev.BaseURL), "/")
	endpoint := base + "/chat/completions"
	if strings.HasSuffix(base, "/chat/completions") {
		endpoint = base
	}
	model := strings.TrimSpace(rev.Model)
	if model == "" {
		model = "gpt-4o-mini"
	}
	sysPrompt := strings.TrimSpace(rev.Prompt)
	if sysPrompt == "" {
		sysPrompt = "You are a content moderation classifier. Reply strictly with ALLOW or BLOCK."
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 15 * time.Second})
	var respBody struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	resp, err := client.R().SetContext(ctx).
		SetHeader("Authorization", "Bearer "+rev.APIKey).
		SetBody(map[string]any{
			"model": model,
			"messages": []map[string]string{
				{"role": "system", "content": sysPrompt},
				{"role": "user", "content": text},
			},
			"temperature": 0,
		}).
		SetSuccessResult(&respBody).
		Post(endpoint)
	if err != nil || resp.StatusCode >= 400 || len(respBody.Choices) == 0 {
		// Fail open on external review network error rather than breaking all traffic.
		return nil
	}
	verdict := strings.ToUpper(strings.TrimSpace(respBody.Choices[0].Message.Content))
	if strings.Contains(verdict, "BLOCK") || strings.Contains(verdict, "REJECT") || strings.Contains(verdict, "UNSAFE") {
		return fmt.Errorf("%w: blocked by AI content review", ErrContentBlocked)
	}
	return nil
}
