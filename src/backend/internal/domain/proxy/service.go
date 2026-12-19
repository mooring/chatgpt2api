package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/upstream/tlsclient"
)

var (
	ErrNotFound   = errors.New("proxy group not found")
	ErrInUse      = errors.New("proxy group is referenced and cannot be deleted")
	ErrValidation = errors.New("invalid proxy configuration")
)

type ProxyReference struct {
	Mode    string `json:"mode"` // direct | group | custom
	GroupID string `json:"group_id"`
	URL     string `json:"url"`
}

type ProxyEffectiveReference struct {
	Source     string `json:"source"` // disabled | direct | group | custom
	Label      string `json:"label"`
	Configured bool   `json:"configured"`
	Available  bool   `json:"available"`
	HasProxy   bool   `json:"has_proxy"`
	GroupID    string `json:"group_id"`
}

type ProxyHealth struct {
	State     string  `json:"state"` // unknown | healthy | unhealthy
	CheckedAt *string `json:"checked_at"`
	LatencyMs *int64  `json:"latency_ms"`
	Error     *string `json:"error"`
}

type ProxyNode struct {
	ID                    string      `json:"id"`
	Name                  string      `json:"name"`
	URL                   string      `json:"url"`
	Enabled               bool        `json:"enabled"`
	ImageConcurrencyLimit int         `json:"image_concurrency_limit"`
	Notes                 string      `json:"notes"`
	Health                ProxyHealth `json:"health"`
}

type ProxyGroup struct {
	ID                      string      `json:"id"`
	Name                    string      `json:"name"`
	Strategy                string      `json:"strategy"` // request_random | time_window | round_robin
	RotationIntervalMinutes float64     `json:"rotation_interval_minutes"`
	Enabled                 bool        `json:"enabled"`
	Notes                   string      `json:"notes"`
	Nodes                   []ProxyNode `json:"nodes"`
	ReferenceText           string      `json:"reference_text"`
	Health                  ProxyHealth `json:"health"`
	CanDelete               bool        `json:"can_delete"`
	References              []string    `json:"references"`
}

type ProxyView struct {
	SchemaVersion     int                     `json:"schema_version"`
	GeneratedAt       string                  `json:"generated_at"`
	Revision          string                  `json:"revision"`
	DefaultReference  ProxyReference          `json:"default_reference"`
	FallbackReference *ProxyReference         `json:"fallback_reference"`
	EffectiveDefault  ProxyEffectiveReference `json:"effective_default"`
	EffectiveFallback ProxyEffectiveReference `json:"effective_fallback"`
	Groups            []ProxyGroup            `json:"groups"`
}

type ProxyDefaultsMutation struct {
	DefaultReference  ProxyReference          `json:"default_reference"`
	FallbackReference *ProxyReference         `json:"fallback_reference"`
	EffectiveDefault  ProxyEffectiveReference `json:"effective_default"`
	EffectiveFallback ProxyEffectiveReference `json:"effective_fallback"`
	Revision          string                  `json:"revision"`
}

type ProxyGroupMutation struct {
	Group    ProxyGroup `json:"group"`
	Revision string     `json:"revision"`
}

type ProxyGroupDeleteMutation struct {
	DeletedID string `json:"deleted_id"`
	Revision  string `json:"revision"`
}

type ProxyTestResult struct {
	OK          bool    `json:"ok"`
	Status      int     `json:"status"`
	LatencyMs   int64   `json:"latency_ms"`
	Error       *string `json:"error"`
	ProxySource string  `json:"proxy_source"`
	HasProxy    bool    `json:"has_proxy"`
}

type ProxyNodeTestEntry struct {
	NodeID string          `json:"node_id"`
	Result ProxyTestResult `json:"result"`
}

type ProxyGroupTestSummary struct {
	Status       string `json:"status"` // success | partial | failed
	Tone         string `json:"tone"`   // success | warning | danger
	Total        int    `json:"total"`
	Succeeded    int    `json:"succeeded"`
	Failed       int    `json:"failed"`
	MaxLatencyMs int64  `json:"max_latency_ms"`
	Label        string `json:"label"`
	Message      string `json:"message"`
}

type ProxyGroupTestResponse struct {
	Summary ProxyGroupTestSummary `json:"summary"`
	Results []ProxyNodeTestEntry  `json:"results"`
	Result  *ProxyTestResult      `json:"result"`
}

type ImportedNode struct {
	URL                   string `json:"url"`
	ImageConcurrencyLimit int    `json:"image_concurrency_limit"`
}

type InvalidImportItem struct {
	Line   int    `json:"line"`
	Raw    string `json:"raw"`
	Reason string `json:"reason"`
}

type NodeImportResult struct {
	Nodes          []ImportedNode      `json:"nodes"`
	AddedCount     int                 `json:"added_count"`
	DuplicateCount int                 `json:"duplicate_count"`
	InvalidCount   int                 `json:"invalid_count"`
	InvalidItems   []InvalidImportItem `json:"invalid_items"`
}

type proxyGroupPayload struct {
	RotationIntervalMinutes float64     `json:"rotation_interval_minutes"`
	Enabled                 bool        `json:"enabled"`
	Nodes                   []ProxyNode `json:"nodes"`
}

type proxyDefaultPayload struct {
	Fallback *ProxyReference `json:"fallback,omitempty"`
}

type Service struct {
	db           *gorm.DB
	settingsSvc  *settings.Service
	mu           sync.Mutex
	rrIndex      map[string]int
	nodeHealth   map[string]ProxyHealth
	nodeInflight map[string]int
}

func NewService(db *gorm.DB, settingsSvc *settings.Service) *Service {
	return &Service{
		db:           db,
		settingsSvc:  settingsSvc,
		rrIndex:      make(map[string]int),
		nodeHealth:   make(map[string]ProxyHealth),
		nodeInflight: make(map[string]int),
	}
}

func ValidateProxyURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty proxy URL", ErrValidation)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: invalid proxy URL %q", ErrValidation, trimmed)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported proxy scheme %q", ErrValidation, u.Scheme)
	}
}

func ValidateReference(ref ProxyReference, groups map[string]ProxyGroup) error {
	switch ref.Mode {
	case "direct":
		if strings.TrimSpace(ref.GroupID) != "" || strings.TrimSpace(ref.URL) != "" {
			return fmt.Errorf("%w: direct reference must not set group_id or url", ErrValidation)
		}
		return nil
	case "group":
		if strings.TrimSpace(ref.GroupID) == "" || strings.TrimSpace(ref.URL) != "" {
			return fmt.Errorf("%w: group reference requires group_id and empty url", ErrValidation)
		}
		if groups != nil {
			if _, ok := groups[ref.GroupID]; !ok {
				return fmt.Errorf("%w: unknown proxy group %q", ErrValidation, ref.GroupID)
			}
		}
		return nil
	case "custom":
		if strings.TrimSpace(ref.GroupID) != "" {
			return fmt.Errorf("%w: custom reference must not set group_id", ErrValidation)
		}
		low := strings.ToLower(strings.TrimSpace(ref.URL))
		if low == "direct" || low == "global" || strings.HasPrefix(low, "group:") {
			return fmt.Errorf("%w: invalid custom proxy URL", ErrValidation)
		}
		_, err := ValidateProxyURL(ref.URL)
		return err
	default:
		return fmt.Errorf("%w: invalid proxy reference mode %q", ErrValidation, ref.Mode)
	}
}

func (s *Service) loadDefaults() (ProxyReference, *ProxyReference, error) {
	var row database.ProxyDefault
	err := s.db.Where("id = ?", "default").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ProxyReference{Mode: "direct"}, nil, nil
	}
	if err != nil {
		return ProxyReference{Mode: "direct"}, nil, err
	}
	def := ProxyReference{
		Mode:    row.Mode,
		GroupID: row.GroupID,
		URL:     row.CustomURL,
	}
	if def.Mode == "" {
		def.Mode = "direct"
	}
	var payload proxyDefaultPayload
	if row.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(row.PayloadJSON), &payload)
	}
	return def, payload.Fallback, nil
}

func (s *Service) ListGroups() ([]ProxyGroup, error) {
	var rows []database.ProxyGroup
	if err := s.db.Order("created_at asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	defRef, fbRef, _ := s.loadDefaults()
	refsByGroup := s.collectGroupReferences(defRef, fbRef)

	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]ProxyGroup, 0, len(rows))
	for _, r := range rows {
		out = append(out, s.rowToGroupLocked(r, refsByGroup[r.ID]))
	}
	return out, nil
}

func (s *Service) collectGroupReferences(defRef ProxyReference, fbRef *ProxyReference) map[string][]string {
	refs := map[string][]string{}
	if defRef.Mode == "group" && defRef.GroupID != "" {
		refs[defRef.GroupID] = append(refs[defRef.GroupID], "默认出口")
	}
	if fbRef != nil && fbRef.Mode == "group" && fbRef.GroupID != "" {
		refs[fbRef.GroupID] = append(refs[fbRef.GroupID], "备用出口")
	}
	var ags []database.AccountGroup
	if err := s.db.Where("proxy_mode = ? AND proxy_group <> ''", "group").Find(&ags).Error; err == nil {
		for _, ag := range ags {
			refs[ag.ProxyGroup] = append(refs[ag.ProxyGroup], "账号分组:"+ag.Name)
		}
	}
	type accRef struct {
		ProxyGroupID string
		Cnt          int64
	}
	var accRefs []accRef
	_ = s.db.Model(&database.UpstreamAccount{}).
		Select("proxy_group_id, count(*) as cnt").
		Where("proxy_mode = ? AND proxy_group_id <> ''", "group").
		Group("proxy_group_id").
		Scan(&accRefs).Error
	for _, ar := range accRefs {
		if ar.Cnt > 0 {
			refs[ar.ProxyGroupID] = append(refs[ar.ProxyGroupID], fmt.Sprintf("%d 个账号", ar.Cnt))
		}
	}
	return refs
}

func (s *Service) rowToGroupLocked(r database.ProxyGroup, refs []string) ProxyGroup {
	payload := proxyGroupPayload{Enabled: true, Nodes: []ProxyNode{}}
	if r.NodesJSON != "" {
		_ = json.Unmarshal([]byte(r.NodesJSON), &payload)
	}
	if payload.Nodes == nil {
		payload.Nodes = []ProxyNode{}
	}
	groupHealth := ProxyHealth{State: "unknown"}
	healthyCount := 0
	unhealthyCount := 0
	for i := range payload.Nodes {
		if h, ok := s.nodeHealth[payload.Nodes[i].ID]; ok {
			payload.Nodes[i].Health = h
		} else if payload.Nodes[i].Health.State == "" {
			payload.Nodes[i].Health = ProxyHealth{State: "unknown"}
		}
		switch payload.Nodes[i].Health.State {
		case "healthy":
			healthyCount++
		case "unhealthy":
			unhealthyCount++
		}
	}
	if healthyCount > 0 {
		groupHealth.State = "healthy"
	} else if unhealthyCount > 0 {
		groupHealth.State = "unhealthy"
	}
	if refs == nil {
		refs = []string{}
	}
	strategy := r.Strategy
	if strategy == "" {
		strategy = "round_robin"
	}
	return ProxyGroup{
		ID:                      r.ID,
		Name:                    r.Name,
		Strategy:                strategy,
		RotationIntervalMinutes: payload.RotationIntervalMinutes,
		Enabled:                 payload.Enabled,
		Notes:                   r.Description,
		Nodes:                   payload.Nodes,
		ReferenceText:           "group:" + r.ID,
		Health:                  groupHealth,
		CanDelete:               len(refs) == 0,
		References:              refs,
	}
}

func (s *Service) groupMap() (map[string]ProxyGroup, []ProxyGroup, error) {
	list, err := s.ListGroups()
	if err != nil {
		return nil, nil, err
	}
	m := make(map[string]ProxyGroup, len(list))
	for _, g := range list {
		m[g.ID] = g
	}
	return m, list, nil
}

func effectiveRef(ref *ProxyReference, groups map[string]ProxyGroup) ProxyEffectiveReference {
	if ref == nil {
		return ProxyEffectiveReference{
			Source:     "disabled",
			Label:      "未配置",
			Configured: false,
			Available:  false,
			HasProxy:   false,
		}
	}
	switch ref.Mode {
	case "direct":
		return ProxyEffectiveReference{
			Source:     "direct",
			Label:      "直连",
			Configured: true,
			Available:  true,
			HasProxy:   false,
		}
	case "custom":
		return ProxyEffectiveReference{
			Source:     "custom",
			Label:      "自定义代理",
			Configured: ref.URL != "",
			Available:  ref.URL != "",
			HasProxy:   ref.URL != "",
		}
	case "group":
		g, ok := groups[ref.GroupID]
		if !ok {
			return ProxyEffectiveReference{
				Source:     "group",
				Label:      "代理组不存在",
				Configured: true,
				Available:  false,
				HasProxy:   false,
				GroupID:    ref.GroupID,
			}
		}
		hasNode := false
		for _, n := range g.Nodes {
			if n.Enabled && n.URL != "" {
				hasNode = true
				break
			}
		}
		return ProxyEffectiveReference{
			Source:     "group",
			Label:      g.Name,
			Configured: true,
			Available:  g.Enabled && hasNode,
			HasProxy:   g.Enabled && hasNode,
			GroupID:    g.ID,
		}
	default:
		return ProxyEffectiveReference{Source: "disabled", Label: "未配置"}
	}
}

func computeProxyRevision(def ProxyReference, fb *ProxyReference, groups []ProxyGroup) string {
	raw, _ := json.Marshal(struct {
		Def ProxyReference
		FB  *ProxyReference
		G   []ProxyGroup
	}{def, fb, groups})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

func (s *Service) GetView() (ProxyView, error) {
	defRef, fbRef, err := s.loadDefaults()
	if err != nil {
		return ProxyView{}, err
	}
	gmap, glist, err := s.groupMap()
	if err != nil {
		return ProxyView{}, err
	}
	return ProxyView{
		SchemaVersion:     1,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		Revision:          computeProxyRevision(defRef, fbRef, glist),
		DefaultReference:  defRef,
		FallbackReference: fbRef,
		EffectiveDefault:  effectiveRef(&defRef, gmap),
		EffectiveFallback: effectiveRef(fbRef, gmap),
		Groups:            glist,
	}, nil
}

func (s *Service) SaveDefaults(defRef ProxyReference, fbRef *ProxyReference) (ProxyDefaultsMutation, error) {
	gmap, glist, err := s.groupMap()
	if err != nil {
		return ProxyDefaultsMutation{}, err
	}
	if err := ValidateReference(defRef, gmap); err != nil {
		return ProxyDefaultsMutation{}, err
	}
	if fbRef != nil {
		if err := ValidateReference(*fbRef, gmap); err != nil {
			return ProxyDefaultsMutation{}, err
		}
	}
	payloadBytes, _ := json.Marshal(proxyDefaultPayload{Fallback: fbRef})
	now := time.Now().UTC()
	row := database.ProxyDefault{
		ID:          "default",
		Mode:        defRef.Mode,
		GroupID:     defRef.GroupID,
		CustomURL:   defRef.URL,
		PayloadJSON: string(payloadBytes),
		UpdatedAt:   now,
	}
	if err := s.db.Save(&row).Error; err != nil {
		return ProxyDefaultsMutation{}, err
	}
	return ProxyDefaultsMutation{
		DefaultReference:  defRef,
		FallbackReference: fbRef,
		EffectiveDefault:  effectiveRef(&defRef, gmap),
		EffectiveFallback: effectiveRef(fbRef, gmap),
		Revision:          computeProxyRevision(defRef, fbRef, glist),
	}, nil
}

type GroupPatch struct {
	ID                      string       `json:"id"`
	Name                    *string      `json:"name"`
	Strategy                *string      `json:"strategy"`
	RotationIntervalMinutes *float64     `json:"rotation_interval_minutes"`
	Enabled                 *bool        `json:"enabled"`
	Notes                   *string      `json:"notes"`
	Nodes                   *[]ProxyNode `json:"nodes"`
	CreateOnly              bool         `json:"create_only"`
}

func (s *Service) UpsertGroup(patch GroupPatch) (ProxyGroupMutation, error) {
	id := strings.TrimSpace(patch.ID)
	if id == "" {
		id = "pg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}

	var row database.ProxyGroup
	err := s.db.Where("id = ?", id).First(&row).Error
	exists := err == nil
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return ProxyGroupMutation{}, err
	}
	if patch.CreateOnly && exists {
		return ProxyGroupMutation{}, fmt.Errorf("%w: proxy group %q already exists", ErrValidation, id)
	}

	payload := proxyGroupPayload{Enabled: true, Nodes: []ProxyNode{}}
	if exists && row.NodesJSON != "" {
		_ = json.Unmarshal([]byte(row.NodesJSON), &payload)
	}
	if !exists {
		row = database.ProxyGroup{
			ID:        id,
			Name:      id,
			Strategy:  "round_robin",
			CreatedAt: time.Now().UTC(),
		}
	}

	if patch.Name != nil {
		n := strings.TrimSpace(*patch.Name)
		if n == "" {
			return ProxyGroupMutation{}, fmt.Errorf("%w: name is required", ErrValidation)
		}
		row.Name = n
	}
	if patch.Strategy != nil {
		switch *patch.Strategy {
		case "request_random", "time_window", "round_robin":
			row.Strategy = *patch.Strategy
		default:
			return ProxyGroupMutation{}, fmt.Errorf("%w: invalid strategy %q", ErrValidation, *patch.Strategy)
		}
	}
	if patch.RotationIntervalMinutes != nil {
		if *patch.RotationIntervalMinutes < 0 || *patch.RotationIntervalMinutes > 1440 {
			return ProxyGroupMutation{}, fmt.Errorf("%w: rotation_interval_minutes must be 0..1440", ErrValidation)
		}
		payload.RotationIntervalMinutes = *patch.RotationIntervalMinutes
	}
	if patch.Enabled != nil {
		payload.Enabled = *patch.Enabled
	}
	if patch.Notes != nil {
		row.Description = strings.TrimSpace(*patch.Notes)
	}
	if patch.Nodes != nil {
		normNodes := make([]ProxyNode, 0, len(*patch.Nodes))
		for _, n := range *patch.Nodes {
			cleanURL, uErr := ValidateProxyURL(n.URL)
			if uErr != nil {
				return ProxyGroupMutation{}, uErr
			}
			nid := strings.TrimSpace(n.ID)
			if nid == "" {
				nid = "pn_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			}
			limit := n.ImageConcurrencyLimit
			if limit < 0 {
				limit = 0
			}
			if limit > 10000 {
				limit = 10000
			}
			normNodes = append(normNodes, ProxyNode{
				ID:                    nid,
				Name:                  strings.TrimSpace(n.Name),
				URL:                   cleanURL,
				Enabled:               n.Enabled,
				ImageConcurrencyLimit: limit,
				Notes:                 strings.TrimSpace(n.Notes),
				Health:                ProxyHealth{State: "unknown"},
			})
		}
		payload.Nodes = normNodes
	}

	rawPayload, _ := json.Marshal(payload)
	row.NodesJSON = string(rawPayload)
	row.UpdatedAt = time.Now().UTC()

	if exists {
		if err := s.db.Save(&row).Error; err != nil {
			return ProxyGroupMutation{}, err
		}
	} else {
		if err := s.db.Create(&row).Error; err != nil {
			return ProxyGroupMutation{}, err
		}
	}

	view, err := s.GetView()
	if err != nil {
		return ProxyGroupMutation{}, err
	}
	for _, g := range view.Groups {
		if g.ID == row.ID {
			return ProxyGroupMutation{Group: g, Revision: view.Revision}, nil
		}
	}
	return ProxyGroupMutation{}, ErrNotFound
}

func (s *Service) DeleteGroup(groupID string) (ProxyGroupDeleteMutation, error) {
	defRef, fbRef, err := s.loadDefaults()
	if err != nil {
		return ProxyGroupDeleteMutation{}, err
	}
	refs := s.collectGroupReferences(defRef, fbRef)
	if len(refs[groupID]) > 0 {
		return ProxyGroupDeleteMutation{}, fmt.Errorf("%w: %s", ErrInUse, strings.Join(refs[groupID], ", "))
	}
	res := s.db.Where("id = ?", groupID).Delete(&database.ProxyGroup{})
	if res.Error != nil {
		return ProxyGroupDeleteMutation{}, res.Error
	}
	if res.RowsAffected == 0 {
		return ProxyGroupDeleteMutation{}, ErrNotFound
	}
	view, err := s.GetView()
	if err != nil {
		return ProxyGroupDeleteMutation{}, err
	}
	return ProxyGroupDeleteMutation{DeletedID: groupID, Revision: view.Revision}, nil
}

// ImportNodes parses newline-delimited proxy URLs (optionally "url,limit" or "url|limit").
func (s *Service) ImportNodes(text string, existingURLs []string) NodeImportResult {
	seen := make(map[string]struct{}, len(existingURLs))
	for _, u := range existingURLs {
		seen[strings.TrimSpace(u)] = struct{}{}
	}
	res := NodeImportResult{
		Nodes:        []ImportedNode{},
		InvalidItems: []InvalidImportItem{},
	}
	lines := strings.Split(text, "\n")
	for idx, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rawURL := line
		limit := 0
		for _, sep := range []string{"|", ",", " "} {
			if parts := strings.SplitN(line, sep, 2); len(parts) == 2 && strings.Contains(parts[0], "://") {
				if parsed, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && parsed >= 0 && parsed <= 10000 {
					rawURL = strings.TrimSpace(parts[0])
					limit = parsed
					break
				}
			}
		}
		validURL, err := ValidateProxyURL(rawURL)
		if err != nil {
			res.InvalidCount++
			res.InvalidItems = append(res.InvalidItems, InvalidImportItem{
				Line:   idx + 1,
				Raw:    line,
				Reason: err.Error(),
			})
			continue
		}
		if _, dup := seen[validURL]; dup {
			res.DuplicateCount++
			continue
		}
		seen[validURL] = struct{}{}
		res.AddedCount++
		res.Nodes = append(res.Nodes, ImportedNode{
			URL:                   validURL,
			ImageConcurrencyLimit: limit,
		})
	}
	return res
}

// ResolveEgress selects the effective proxy URL for an upstream request following
// precedence: account override -> account group override -> default reference -> fallback.
func (s *Service) ResolveEgress(accMode, accGroupID, accURL, grpMode, grpGroupID, grpURL string) (proxyURL string, source string) {
	if accMode != "" {
		if u, src, ok := s.resolveRef(ProxyReference{Mode: accMode, GroupID: accGroupID, URL: accURL}); ok {
			return u, src
		}
	}
	if grpMode != "" {
		if u, src, ok := s.resolveRef(ProxyReference{Mode: grpMode, GroupID: grpGroupID, URL: grpURL}); ok {
			return u, src
		}
	}
	defRef, fbRef, err := s.loadDefaults()
	if err == nil {
		if u, src, ok := s.resolveRef(defRef); ok {
			return u, src
		}
		if fbRef != nil {
			if u, src, ok := s.resolveRef(*fbRef); ok {
				return u, src
			}
		}
	}
	return "", "direct"
}

func (s *Service) resolveRef(ref ProxyReference) (string, string, bool) {
	switch ref.Mode {
	case "direct":
		return "", "direct", true
	case "custom":
		if strings.TrimSpace(ref.URL) != "" {
			return strings.TrimSpace(ref.URL), "custom", true
		}
		return "", "direct", false
	case "group":
		gmap, _, err := s.groupMap()
		if err != nil {
			return "", "", false
		}
		g, ok := gmap[ref.GroupID]
		if !ok || !g.Enabled {
			return "", "", false
		}
		enabled := make([]ProxyNode, 0, len(g.Nodes))
		s.mu.Lock()
		for _, n := range g.Nodes {
			if !n.Enabled || n.URL == "" {
				continue
			}
			if n.ImageConcurrencyLimit > 0 && s.nodeInflight[n.URL] >= n.ImageConcurrencyLimit {
				continue
			}
			enabled = append(enabled, n)
		}
		if len(enabled) == 0 {
			// Fallback to all enabled nodes if all are at soft concurrency cap
			for _, n := range g.Nodes {
				if n.Enabled && n.URL != "" {
					enabled = append(enabled, n)
				}
			}
		}
		if len(enabled) == 0 {
			s.mu.Unlock()
			return "", "", false
		}
		var chosen ProxyNode
		switch g.Strategy {
		case "request_random":
			chosen = enabled[rand.Intn(len(enabled))]
		case "time_window":
			interval := g.RotationIntervalMinutes
			if interval <= 0 {
				interval = 5
			}
			slot := int(time.Now().Unix()/int64(interval*60)) % len(enabled)
			chosen = enabled[slot]
		default:
			idx := s.rrIndex[g.ID] % len(enabled)
			s.rrIndex[g.ID] = idx + 1
			chosen = enabled[idx]
		}
		s.mu.Unlock()
		return chosen.URL, "group:" + g.ID, true
	default:
		return "", "", false
	}
}

func (s *Service) TestProxyURL(ctx context.Context, targetProxyURL string) ProxyTestResult {
	proxyURL := strings.TrimSpace(targetProxyURL)
	source := "custom"
	if proxyURL == "" {
		proxyURL, source = s.ResolveEgress("", "", "", "", "", "")
	}
	cfg := s.settingsSvc.Get()
	client := tlsclient.NewReqClient(tlsclient.Options{
		ProxyURL:      proxyURL,
		SkipSSLVerify: cfg.ProxyRuntime.SkipSSLVerify,
		Timeout:       12 * time.Second,
		Impersonate:   true,
	})
	start := time.Now()
	resp, err := client.R().SetContext(ctx).Get("https://chatgpt.com/cdn-cgi/trace")
	latency := time.Since(start).Milliseconds()
	if err != nil {
		msg := err.Error()
		return ProxyTestResult{
			OK:          false,
			Status:      0,
			LatencyMs:   latency,
			Error:       &msg,
			ProxySource: source,
			HasProxy:    proxyURL != "",
		}
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 500
	var errPtr *string
	if !ok {
		m := fmt.Sprintf("HTTP %d", resp.StatusCode)
		errPtr = &m
	}
	return ProxyTestResult{
		OK:          ok,
		Status:      resp.StatusCode,
		LatencyMs:   latency,
		Error:       errPtr,
		ProxySource: source,
		HasProxy:    proxyURL != "",
	}
}

func (s *Service) TestGroup(ctx context.Context, groupID, nodeID, rawURL string) (ProxyGroupTestResponse, error) {
	if strings.TrimSpace(rawURL) != "" {
		r := s.TestProxyURL(ctx, rawURL)
		return summarizeNodeTests([]ProxyNodeTestEntry{{NodeID: nodeID, Result: r}}, &r), nil
	}
	gmap, _, err := s.groupMap()
	if err != nil {
		return ProxyGroupTestResponse{}, err
	}
	g, ok := gmap[groupID]
	if !ok {
		return ProxyGroupTestResponse{}, ErrNotFound
	}
	targets := g.Nodes
	if strings.TrimSpace(nodeID) != "" {
		targets = nil
		for _, n := range g.Nodes {
			if n.ID == nodeID {
				targets = append(targets, n)
				break
			}
		}
		if len(targets) == 0 {
			return ProxyGroupTestResponse{}, ErrNotFound
		}
	}
	entries := make([]ProxyNodeTestEntry, 0, len(targets))
	nowStr := time.Now().UTC().Format(time.RFC3339)
	for _, n := range targets {
		res := s.TestProxyURL(ctx, n.URL)
		lat := res.LatencyMs
		state := "unhealthy"
		if res.OK {
			state = "healthy"
		}
		s.mu.Lock()
		s.nodeHealth[n.ID] = ProxyHealth{
			State:     state,
			CheckedAt: &nowStr,
			LatencyMs: &lat,
			Error:     res.Error,
		}
		s.mu.Unlock()
		entries = append(entries, ProxyNodeTestEntry{NodeID: n.ID, Result: res})
	}
	var first *ProxyTestResult
	if len(entries) == 1 {
		r := entries[0].Result
		first = &r
	}
	return summarizeNodeTests(entries, first), nil
}

func summarizeNodeTests(entries []ProxyNodeTestEntry, single *ProxyTestResult) ProxyGroupTestResponse {
	var succeeded, failed int
	var maxLat int64
	for _, e := range entries {
		if e.Result.OK {
			succeeded++
		} else {
			failed++
		}
		if e.Result.LatencyMs > maxLat {
			maxLat = e.Result.LatencyMs
		}
	}
	total := len(entries)
	status, tone, label := "failed", "danger", "全部失败"
	if total > 0 && failed == 0 {
		status, tone, label = "success", "success", "全部通过"
	} else if succeeded > 0 {
		status, tone, label = "partial", "warning", "部分通过"
	}
	return ProxyGroupTestResponse{
		Summary: ProxyGroupTestSummary{
			Status:       status,
			Tone:         tone,
			Total:        total,
			Succeeded:    succeeded,
			Failed:       failed,
			MaxLatencyMs: maxLat,
			Label:        label,
			Message:      fmt.Sprintf("测试 %d 个节点，成功 %d，失败 %d", total, succeeded, failed),
		},
		Results: entries,
		Result:  single,
	}
}

func (s *Service) RuntimeStatus() map[string]any {
	cfg := s.settingsSvc.Get()
	proxyURL, source := s.ResolveEgress("", "", "", "", "", "")
	defRef, _, _ := s.loadDefaults()
	return map[string]any{
		"runtime": map[string]any{
			"enabled":                    cfg.ProxyRuntime.Enabled,
			"resource_proxy_url":         cfg.ProxyRuntime.ResourceProxyURL,
			"skip_ssl_verify":            cfg.ProxyRuntime.SkipSSLVerify,
			"reset_session_status_codes": cfg.ProxyRuntime.ResetSessionStatusCode,
			"clearance": map[string]any{
				"enabled":          cfg.ProxyRuntime.Clearance.Enabled,
				"mode":             cfg.ProxyRuntime.Clearance.Mode,
				"user_agent":       cfg.ProxyRuntime.Clearance.UserAgent,
				"browser":          cfg.ProxyRuntime.Clearance.Browser,
				"timeout_sec":      cfg.ProxyRuntime.Clearance.TimeoutSec,
				"refresh_interval": cfg.ProxyRuntime.Clearance.RefreshInterval,
				"warm_up_on_start": cfg.ProxyRuntime.Clearance.WarmUpOnStart,
				"cf_cookies":       "",
				"cf_clearance":     "",
				"has_cf_cookies":   strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFCookies) != "",
				"has_cf_clearance": strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFClearance) != "",
			},
		},
		"status": map[string]any{
			"enabled":                 cfg.ProxyRuntime.Enabled,
			"egress_mode":             defRef.Mode,
			"proxy_source":            source,
			"egress_key":              source,
			"egress_label":            source,
			"image_concurrency_limit": 0,
			"has_proxy":               proxyURL != "",
			"skip_ssl_verify":         cfg.ProxyRuntime.SkipSSLVerify,
			"clearance_enabled":       cfg.ProxyRuntime.Clearance.Enabled,
			"clearance_mode":          cfg.ProxyRuntime.Clearance.Mode,
			"has_clearance_bundle":    strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFClearance) != "" || strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFCookies) != "",
			"cached_clearance_hosts":  []string{},
		},
	}
}

func (s *Service) TestClearance(ctx context.Context, targetURL string) map[string]any {
	cfg := s.settingsSvc.Get()
	rt := s.RuntimeStatus()["status"]
	if !cfg.ProxyRuntime.Clearance.Enabled || cfg.ProxyRuntime.Clearance.Mode == "none" {
		return map[string]any{
			"ok":          false,
			"status":      "disabled",
			"latency_ms":  0,
			"has_cookies": false,
			"user_agent":  cfg.ProxyRuntime.Clearance.UserAgent,
			"error":       "Clearance 未启用",
			"runtime":     rt,
		}
	}
	if strings.TrimSpace(targetURL) == "" {
		targetURL = "https://chatgpt.com"
	}
	proxyURL, _ := s.ResolveEgress("", "", "", "", "", "")
	client := tlsclient.NewReqClient(tlsclient.Options{
		ProxyURL:      proxyURL,
		SkipSSLVerify: cfg.ProxyRuntime.SkipSSLVerify,
		Timeout:       time.Duration(cfg.ProxyRuntime.Clearance.TimeoutSec) * time.Second,
		UserAgent:     cfg.ProxyRuntime.Clearance.UserAgent,
		Impersonate:   true,
	})
	reqBuilder := client.R().SetContext(ctx)
	cookieVal := strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFCookies)
	if cf := strings.TrimSpace(cfg.ProxyRuntime.Clearance.CFClearance); cf != "" {
		if cookieVal != "" {
			cookieVal += "; "
		}
		cookieVal += "cf_clearance=" + cf
	}
	if cookieVal != "" {
		reqBuilder.SetHeader("Cookie", cookieVal)
	}
	start := time.Now()
	resp, err := reqBuilder.Get(targetURL)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return map[string]any{
			"ok":          false,
			"status":      "error",
			"latency_ms":  latency,
			"has_cookies": cookieVal != "",
			"user_agent":  cfg.ProxyRuntime.Clearance.UserAgent,
			"error":       err.Error(),
			"runtime":     rt,
		}
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	status := "ok"
	var errMsg any = nil
	if !ok {
		status = "failed"
		errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return map[string]any{
		"ok":          ok,
		"status":      status,
		"latency_ms":  latency,
		"has_cookies": cookieVal != "",
		"user_agent":  cfg.ProxyRuntime.Clearance.UserAgent,
		"error":       errMsg,
		"runtime":     rt,
	}
}

// AcquireImageSlot reserves an image concurrency slot for a proxy URL and returns a release callback.
func (s *Service) AcquireImageSlot(proxyURL string) func() {
	u := strings.TrimSpace(proxyURL)
	if u == "" {
		return func() {}
	}
	s.mu.Lock()
	s.nodeInflight[u]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.nodeInflight[u] > 0 {
			s.nodeInflight[u]--
		}
		if s.nodeInflight[u] == 0 {
			delete(s.nodeInflight, u)
		}
		s.mu.Unlock()
	}
}

// ActiveEgressCounts returns a snapshot of in-flight image slots per proxy URL.
func (s *Service) ActiveEgressCounts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.nodeInflight))
	for k, v := range s.nodeInflight {
		if v > 0 {
			out[k] = v
		}
	}
	return out
}
