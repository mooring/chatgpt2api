package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"chatgpt2api/internal/domain/settings"
)

var DefaultChatModels = []string{
	"gpt-5.6-terra-wm",
	"gpt-5.6-luna-wm",
	"gpt-5-6-mini",
	"gpt-5-6-t-mini",
	"gpt-5-6-t-mini-mini",
	"gpt-6",
	"gpt-6-mini",
	"gpt-6-t-mini",
	"gpt-6-t-mini-mini",
	"research",
	"auto",
}

var BuiltinWebImageModels = []string{
	"gpt-image-2",
	"gpt-image-2.5",
	"gpt-image-2.5-mini",
	"gpt-image-2.6",
	"gpt-image-2.6-flare",
	"gpt-image-2.6-sunburst",
	"codex-gpt-image-2",
}

type Defaults struct {
	ChatModel  string `json:"chat_model"`
	ImageModel string `json:"image_model"`
}

type Capabilities struct {
	ImageUpscale             bool     `json:"image_upscale"`
	HighResolutionImageModel []string `json:"high_resolution_image_models"`
	GIFModels                []string `json:"gif_models"`
	ImageMaxN                int      `json:"image_max_n"`
}

type Source struct {
	Chat  string `json:"chat"`  // config | accounts | fallback
	Image string `json:"image"` // config | accounts | fallback
}

type ModelCatalogView struct {
	Object               string       `json:"object"`
	SchemaVersion        int          `json:"schema_version"`
	GeneratedAt          string       `json:"generated_at"`
	Revision             string       `json:"revision"`
	ChatModels           []string     `json:"chat_models"`
	ImageModels          []string     `json:"image_models"`
	AllModels            []string     `json:"all_models"`
	Defaults             Defaults     `json:"defaults"`
	Capabilities         Capabilities `json:"capabilities"`
	Source               Source       `json:"source"`
	OpenAIModelsEndpoint string       `json:"openai_models_endpoint"`
}

type OpenAIModel struct {
	ID         string   `json:"id"`
	Object     string   `json:"object"`
	Created    int64    `json:"created"`
	OwnedBy    string   `json:"owned_by"`
	Permission []string `json:"permission"`
	Root       string   `json:"root"`
	Parent     *string  `json:"parent"`
}

type OpenAIModelList struct {
	Object string        `json:"object"`
	Data   []OpenAIModel `json:"data"`
}

type Service struct {
	settingsSvc *settings.Service
}

func NewService(settingsSvc *settings.Service) *Service {
	return &Service{settingsSvc: settingsSvc}
}

func (s *Service) IsImageModel(model string) bool {
	norm := strings.ToLower(strings.TrimSpace(model))
	if norm == "" {
		return false
	}
	view := s.GetCatalog()
	for _, m := range view.ImageModels {
		if strings.ToLower(m) == norm {
			return true
		}
	}
	return strings.Contains(norm, "image") || strings.Contains(norm, "dall-e")
}

func (s *Service) IsGIFEligible(model string) bool {
	norm := strings.ToLower(strings.TrimSpace(model))
	cfg := s.settingsSvc.Get()
	for _, m := range cfg.GIFModels {
		if strings.ToLower(strings.TrimSpace(m)) == norm {
			return true
		}
	}
	return false
}

func (s *Service) GetCatalog() ModelCatalogView {
	cfg := s.settingsSvc.Get()
	chatModels := append([]string(nil), DefaultChatModels...)
	chatSource := "fallback"
	if len(cfg.ChatModels) > 0 {
		chatModels = append([]string(nil), cfg.ChatModels...)
		chatSource = "config"
	}

	imageModels := append([]string(nil), BuiltinWebImageModels...)
	imageSource := "fallback"
	if len(cfg.ImageModels) > 0 {
		imageModels = append([]string(nil), cfg.ImageModels...)
		imageSource = "config"
	}

	seen := map[string]struct{}{}
	allModels := make([]string, 0, len(chatModels)+len(imageModels))
	for _, m := range chatModels {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			allModels = append(allModels, m)
		}
	}
	for _, m := range imageModels {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			allModels = append(allModels, m)
		}
	}

	gifModels := append([]string(nil), cfg.GIFModels...)
	if gifModels == nil {
		gifModels = []string{}
	}

	view := ModelCatalogView{
		Object:        "model_catalog",
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		ChatModels:    chatModels,
		ImageModels:   imageModels,
		AllModels:     allModels,
		Defaults: Defaults{
			ChatModel:  chatModels[0],
			ImageModel: imageModels[0],
		},
		Capabilities: Capabilities{
			ImageUpscale:             cfg.ImageUpscaleEnabled,
			HighResolutionImageModel: append([]string(nil), imageModels...),
			GIFModels:                gifModels,
			ImageMaxN:                cfg.ImageMaxN,
		},
		Source: Source{
			Chat:  chatSource,
			Image: imageSource,
		},
		OpenAIModelsEndpoint: "/v1/models",
	}
	payload, _ := json.Marshal(struct {
		Chat  []string
		Image []string
		Caps  Capabilities
	}{view.ChatModels, view.ImageModels, view.Capabilities})
	sum := sha256.Sum256(payload)
	view.Revision = hex.EncodeToString(sum[:])[:16]
	return view
}

func (s *Service) GetOpenAIModels() OpenAIModelList {
	cat := s.GetCatalog()
	items := make([]OpenAIModel, 0, len(cat.AllModels))
	for _, id := range cat.AllModels {
		items = append(items, OpenAIModel{
			ID:         id,
			Object:     "model",
			Created:    0,
			OwnedBy:    "chatgpt2api",
			Permission: []string{},
			Root:       id,
			Parent:     nil,
		})
	}
	return OpenAIModelList{
		Object: "list",
		Data:   items,
	}
}
