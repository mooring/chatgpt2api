package account

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/auth"
)

// ClearConversationsAsync clears the official-site conversations of each
// target account (upstream PATCH /conversations {is_visible:false}),
// reusing the memory operation's async progress model. A 401 refreshes the
// Access Token inline via RefreshAfter401 and retries the same account
// once; a terminal refresh failure marks the account abnormal.
func (s *Service) ClearConversationsAsync(targets []database.UpstreamAccount, admissionErrors ...MutationError) (string, []string) {
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, formatAccountID(t.ID))
	}
	total := len(targets) + len(admissionErrors)
	pid, p := s.registerProgress(total, "running", "清空官网聊天")
	p.Processed = len(admissionErrors)
	conc := s.settingsSvc.Get().AccountProcessingConcurrency
	if conc < 1 {
		conc = 10
	}

	go func() {
		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup
		var mu sync.Mutex
		cleared := 0
		updatedIDs := []string{}
		errs := append([]MutationError{}, admissionErrors...)
		events := OperationErrorEvents("clear_conversations", admissionErrors, 0, time.Now().UTC())

		for _, acc := range targets {
			wg.Add(1)
			go func(a database.UpstreamAccount) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				out := s.clearConversationsOne(a)
				now := time.Now().UTC()
				mu.Lock()
				if out.Error != "" {
					errs = append(errs, MutationError{ID: formatAccountID(a.ID), Code: "clear_conversations_failed", Message: out.Error})
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "clear_conversations", Status: "failed", Tone: "danger", Message: out.Error,
					})
				} else {
					cleared++
					updatedIDs = append(updatedIDs, formatAccountID(a.ID))
					events = append(events, OperationEvent{
						Sequence: len(events) + 1, Timestamp: now.Format(time.RFC3339),
						AccountID: formatAccountID(a.ID), AccountLabel: a.Email,
						Action: "clear_conversations", Status: "success", Tone: "success", Message: "官网聊天已清空",
					})
				}
				mu.Unlock()
				s.bumpProgress(p)
			}(acc)
		}
		wg.Wait()

		tone, label := "success", "已完成"
		if len(errs) > 0 {
			if cleared == 0 {
				tone, label = "danger", "失败"
			} else {
				tone, label = "warning", "部分完成"
			}
		}
		var errorText *string
		if len(errs) > 0 && cleared == 0 {
			if summary := mutationErrorSummary(errs); summary != "" {
				errorText = &summary
			}
		}
		s.progMu.Lock()
		p.Done = true
		p.Stage = "completed"
		p.StageLabel = "完成"
		p.StatusLabel = label
		p.Tone = tone
		p.Error = errorText
		p.Processed = total
		p.Message = fmt.Sprintf("已清空 %d，失败 %d", cleared, len(errs))
		p.Events = events
		p.SummaryItems = []OperationSummaryItem{
			{Key: "cleared", Label: "已清空", Value: cleared},
			{Key: "failed", Label: "失败", Value: len(errs), Tone: "danger"},
		}
		p.Result = map[string]any{
			"cleared":     cleared,
			"updated_ids": updatedIDs,
			"removed_ids": []string{},
			"errors":      errs,
			"events":      events,
			"items":       []AccountRow{},
		}
		p.UpdatedAt = time.Now().UTC()
		s.progMu.Unlock()
	}()
	return pid, ids
}

// clearConversationsOne runs one account's clear, retrying once after an
// inline 401 token refresh. The identity lock serializes same-email
// accounts around each upstream call but is released before
// RefreshAfter401, which takes the same lock itself.
func (s *Service) clearConversationsOne(a database.UpstreamAccount) UpstreamClearConversationsOutcome {
	ops := s.getUpstreamOps()
	if ops == nil {
		return UpstreamClearConversationsOutcome{Error: "上游客户端未就绪"}
	}
	call := func(acc database.UpstreamAccount) UpstreamClearConversationsOutcome {
		lock := s.identityLock(acc.Email, acc.ID)
		lock.Lock()
		defer lock.Unlock()
		return ops.ClearConversations(context.Background(), acc, s.resolveAccountProxy(acc))
	}
	out := call(a)
	if out.StatusCode != 401 {
		return out
	}
	refreshed, authFailed, refreshErr := s.RefreshAfter401(context.Background(), a)
	if refreshErr != nil {
		if authFailed {
			now := time.Now().UTC()
			_ = s.db.Model(&database.UpstreamAccount{}).Where("id = ?", a.ID).Updates(map[string]any{
				"status": "abnormal", "status_reason": cleanErrorDisplay(out.Error),
				"last_error": cleanErrorDisplay(out.Error), "updated_at": now,
			}).Error
			return out
		}
		return UpstreamClearConversationsOutcome{
			StatusCode: 401,
			Error:      fmt.Sprintf("401 后刷新 Access Token 失败：%v", refreshErr),
		}
	}
	return call(refreshed)
}

// AvailablePlans returns the dynamic plan list for key authorization:
// builtin plans first (in builtin order), then distinct plan_type values
// present in the account pool, then plans already stored on user keys —
// the latter two sorted, all normalized lowercase, deduped. Empty stored
// plan_type counts as "free" (already builtin).
func (s *Service) AvailablePlans() ([]string, error) {
	seen := map[string]struct{}{}
	out := []string{}
	add := func(plan string) {
		plan = strings.ToLower(strings.TrimSpace(plan))
		if plan == "" {
			return
		}
		if _, ok := seen[plan]; ok {
			return
		}
		seen[plan] = struct{}{}
		out = append(out, plan)
	}
	for _, plan := range auth.BuiltinPlans {
		add(plan)
	}
	var poolPlans []string
	if err := s.db.Model(&database.UpstreamAccount{}).
		Distinct().Pluck("plan_type", &poolPlans).Error; err != nil {
		return nil, err
	}
	extra := []string{}
	for _, plan := range poolPlans {
		plan = strings.ToLower(strings.TrimSpace(plan))
		if plan == "" {
			plan = "free"
		}
		if _, ok := seen[plan]; !ok {
			extra = append(extra, plan)
		}
	}
	var stored []string
	if err := s.db.Model(&database.UserKey{}).
		Where("allowed_plans_json <> ''").
		Pluck("allowed_plans_json", &stored).Error; err != nil {
		return nil, err
	}
	for _, raw := range stored {
		var plans []string
		if json.Unmarshal([]byte(raw), &plans) != nil {
			continue
		}
		for _, plan := range plans {
			plan = strings.ToLower(strings.TrimSpace(plan))
			if plan != "" {
				if _, ok := seen[plan]; !ok {
					extra = append(extra, plan)
				}
			}
		}
	}
	sort.Strings(extra)
	for _, plan := range extra {
		add(plan)
	}
	return out, nil
}
