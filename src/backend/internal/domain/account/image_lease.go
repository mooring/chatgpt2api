package account

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"chatgpt2api/internal/database"
)

// Dual-track dynamic image cooldown leases (upstream 1815651 port).
//
// Image generation and reference-image upload cool down independently:
// image_cooldown_until / upload_cooldown_until are unix-second deadlines
// persisted on the account row together with inflight lease counters, so
// selection is one CAS UPDATE per candidate and survives restarts
// (startup clears inflight and migrates legacy limited accounts).
//
// A non-zero deadline in the past means the account is awaiting a probe:
// the next lease is single-concurrency, and only that probe lease — when
// its cooldown snapshot still matches the stored deadline — may clear the
// cooldown and streak on success. Ordinary successes never clear a
// sibling's newer cooldown.

var shanghaiLoc = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*3600)
	}
	return loc
}()

// ShanghaiDate returns the Asia/Shanghai calendar date for daily limits.
func ShanghaiDate(t time.Time) string {
	return t.In(shanghaiLoc).Format("2006-01-02")
}

func nextShanghaiMidnight(t time.Time) time.Time {
	s := t.In(shanghaiLoc)
	return time.Date(s.Year(), s.Month(), s.Day()+1, 0, 0, 0, 0, shanghaiLoc)
}

// ImageSelectFilter narrows image account selection. Empty Plans/Routes/
// GroupIDs match everything; Routes match the account source type
// ("web"/"codex"). DailyLimit 0 falls back to the
// image_account_daily_limit setting (itself 0 = unlimited); -1 forces
// unlimited regardless of the setting.
type ImageSelectFilter struct {
	NeedUpload bool
	Excluded   map[uint64]struct{}
	Plans      []string
	Routes     []string
	GroupIDs   []string
	DailyLimit int
}

// ImageLease is one acquired image-generation slot. Finish exactly once
// via FinishImageLease (idempotent); leaking it holds inflight until the
// next process start clears counters.
type ImageLease struct {
	Account                database.UpstreamAccount
	NeedUpload             bool
	ProbeImage             bool
	ProbeUpload            bool
	ImageCooldownSnapshot  int64
	UploadCooldownSnapshot int64
	AcquiredAt             time.Time

	finished atomic.Bool
}

type LeaseOutcome int

const (
	LeaseReleaseOnly LeaseOutcome = iota
	LeaseSuccess
	LeaseFail
	LeaseImageCooldown
	LeaseUploadCooldown
)

type LeaseFinishOptions struct {
	Reason string // stable cooldown reason code
	Error  string // human/upstream error text for last_error
	// AuthInvalid marks the account abnormal (terminal credential failure).
	AuthInvalid bool
	// Transient marks a probe failure as transient: the probe track gets a
	// short ~15s jittered cooldown instead of a streak increment.
	Transient bool
	// NoDailyCount suppresses the daily image count on LeaseSuccess
	// (e.g. policy-refusal text: account alive, no image produced).
	NoDailyCount bool
	// CooldownSecs is an explicit recovery hint; 0 uses LadderMins indexed
	// by the stored streak.
	CooldownSecs int64
	LadderMins   []int
	Now          time.Time // test seam; zero = time.Now
}

// Stable NoImageAccountError codes distinguishing authorization misses
// from temporary unavailability.
const (
	// CodeNoAuthorizedImageAccount: no pooled account matches the key's
	// plan/route/group authorization at all.
	CodeNoAuthorizedImageAccount = "no_authorized_image_account"
	// CodeImageAccountCooling: matching accounts exist but are cooling
	// down / daily-limited; RetryAfterSecs carries the recovery hint.
	CodeImageAccountCooling = "image_account_cooling"
)

// NoImageAccountError reports that no account can take an image lease now.
// RetryAfterSecs is the earliest expected recovery (0 = unknown/none).
type NoImageAccountError struct {
	// Code is CodeNoAuthorizedImageAccount or CodeImageAccountCooling
	// (empty for the unrestricted no-account case).
	Code           string
	RetryAfterSecs int64
	// Cause is the last attempt error when failover ran out of accounts.
	Cause error
}

func (e *NoImageAccountError) Error() string {
	msg := ErrNoAccount.Error()
	if e.Code == CodeNoAuthorizedImageAccount {
		msg = "no authorized image account for this key (plan/route/group): " + CodeNoAuthorizedImageAccount
	} else if e.Code == CodeImageAccountCooling {
		msg = "authorized image accounts are cooling down or quota exhausted: " + CodeImageAccountCooling
	}
	if e.Cause != nil {
		msg = e.Cause.Error() + "; " + msg
	}
	if e.RetryAfterSecs > 0 {
		return fmt.Sprintf("%s (retry after %ds)", msg, e.RetryAfterSecs)
	}
	return msg
}

func (e *NoImageAccountError) Unwrap() error { return e.Cause }

func (e *NoImageAccountError) Is(target error) bool { return target == ErrNoAccount }

// probeJitterSecs is a seam for deterministic tests.
var probeJitterSecs = func() int64 { return int64(rand.Intn(11)) } // 0..10s

func (s *Service) imageConcurrency() int {
	n := s.settingsSvc.Get().ImageAccountConcurrency
	if n < 1 {
		n = 1
	}
	return n
}

func (s *Service) effectiveDailyLimit(filter ImageSelectFilter) int {
	if filter.DailyLimit < 0 {
		return 0
	}
	if filter.DailyLimit > 0 {
		return filter.DailyLimit
	}
	return s.settingsSvc.Get().ImageAccountDailyLimit
}

func lowerSet(vals []string) map[string]struct{} {
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		out[strings.ToLower(strings.TrimSpace(v))] = struct{}{}
	}
	return out
}

// candidateState is the per-account eligibility verdict for one filter.
type candidateState struct {
	acc         database.UpstreamAccount
	eligible    bool
	probeImage  bool
	probeUpload bool
	slots       int   // remaining image slots when eligible
	recoveryAt  int64 // earliest unix time it may become eligible (0 = n/a)
}

// matchesAuthorization reports whether an account satisfies the filter's
// plan/route/group authorization (nil set = unrestricted on that axis).
// Empty plan_type counts as "free"; empty source type counts as "web".
func matchesAuthorization(a database.UpstreamAccount, plans, routes, groups map[string]struct{}) bool {
	if plans != nil {
		plan := strings.ToLower(strings.TrimSpace(a.PlanType))
		if plan == "" {
			plan = "free"
		}
		if _, ok := plans[plan]; !ok {
			return false
		}
	}
	if routes != nil {
		route := strings.ToLower(strings.TrimSpace(parseMeta(a.MetadataJSON).SourceType))
		if route == "" {
			route = "web"
		}
		if _, ok := routes[route]; !ok {
			return false
		}
	}
	if groups != nil {
		if _, ok := groups[strings.ToLower(strings.TrimSpace(a.GroupID))]; !ok {
			return false
		}
	}
	return true
}

// hasAuthorizedAccount reports whether any pooled account matches the
// filter's authorization axes, regardless of cooldown/capacity/status.
// Only meaningful when at least one axis is restricted.
func (s *Service) hasAuthorizedAccount(filter ImageSelectFilter) (bool, error) {
	var all []database.UpstreamAccount
	if err := s.db.Find(&all).Error; err != nil {
		return false, err
	}
	plans, routes, groups := lowerSet(filter.Plans), lowerSet(filter.Routes), lowerSet(filter.GroupIDs)
	for _, a := range all {
		if matchesAuthorization(a, plans, routes, groups) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) evaluateCandidates(filter ImageSelectFilter, now time.Time) ([]candidateState, error) {
	var all []database.UpstreamAccount
	err := s.db.Where("enabled = ?", true).
		Order("image_inflight ASC").
		Order("CASE WHEN last_used_at IS NULL THEN 0 ELSE 1 END").
		Order("last_used_at ASC").
		Order("id ASC").
		Find(&all).Error
	if err != nil {
		return nil, err
	}
	plans := lowerSet(filter.Plans)
	routes := lowerSet(filter.Routes)
	groups := lowerSet(filter.GroupIDs)
	dailyLimit := s.effectiveDailyLimit(filter)
	conc := s.imageConcurrency()
	nowUnix := now.Unix()
	today := ShanghaiDate(now)

	out := make([]candidateState, 0, len(all))
	for _, a := range all {
		st := candidateState{acc: a}
		if filter.Excluded != nil {
			if _, skip := filter.Excluded[a.ID]; skip {
				continue
			}
		}
		if strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if a.Status == "abnormal" || a.Status == "disabled" || a.Status == "异常" || a.Status == "禁用" {
			continue
		}
		if a.TokenExpiresAt != nil && a.TokenExpiresAt.Before(now) {
			continue
		}
		if !matchesAuthorization(a, plans, routes, groups) {
			continue
		}
		// Legacy rate-limit deadline (pre-migration rows) still benches the
		// image track until startup migration folds it into the cooldown.
		imageUntil := a.ImageCooldownUntil
		if a.RateLimitedUntil != nil && a.RateLimitedUntil.Unix() > imageUntil {
			imageUntil = a.RateLimitedUntil.Unix()
		}
		var recovery int64
		if imageUntil > nowUnix {
			recovery = imageUntil
		}
		if filter.NeedUpload && a.UploadCooldownUntil > nowUnix && a.UploadCooldownUntil > recovery {
			recovery = a.UploadCooldownUntil
		}
		if dailyLimit > 0 && a.DailyImageDate == today && a.DailyImageCount >= dailyLimit {
			if mid := nextShanghaiMidnight(now).Unix(); mid > recovery {
				recovery = mid
			}
		}
		if recovery > 0 {
			st.recoveryAt = recovery
			out = append(out, st)
			continue
		}
		st.probeImage = imageUntil > 0
		st.probeUpload = filter.NeedUpload && a.UploadCooldownUntil > 0
		imageCap := conc
		if st.probeImage {
			imageCap = 1
		}
		slots := imageCap - a.ImageInflight
		if filter.NeedUpload {
			uploadCap := conc
			if st.probeUpload {
				uploadCap = 1
			}
			if up := uploadCap - a.UploadInflight; up < slots {
				slots = up
			}
		}
		if slots <= 0 {
			// At capacity: recovery unknown (depends on running leases).
			out = append(out, st)
			continue
		}
		st.eligible = true
		st.slots = slots
		out = append(out, st)
	}
	// Least-loaded, least-recently-used first (query order already, but the
	// eligible subset keeps it; recovery candidates sort by recovery time
	// only for EarliestImageRecovery which scans all).
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].eligible != out[j].eligible {
			return out[i].eligible
		}
		if out[i].acc.ImageInflight != out[j].acc.ImageInflight {
			return out[i].acc.ImageInflight < out[j].acc.ImageInflight
		}
		return false
	})
	return out, nil
}

// AcquireImageAccount CAS-acquires one image lease. The UPDATE re-checks
// every eligibility invariant atomically, so concurrent acquirers (even
// across processes sharing the database) cannot oversubscribe an account
// or double-probe a recovering one.
func (s *Service) AcquireImageAccount(filter ImageSelectFilter) (*ImageLease, error) {
	now := time.Now().UTC()
	conc := s.imageConcurrency()
	dailyLimit := s.effectiveDailyLimit(filter)
	today := ShanghaiDate(now)
	nowUnix := now.Unix()

	for round := 0; round < 3; round++ {
		candidates, err := s.evaluateCandidates(filter, now)
		if err != nil {
			return nil, err
		}
		anyEligible := false
		for _, cand := range candidates {
			if !cand.eligible {
				continue
			}
			anyEligible = true
			a := cand.acc
			imageCap := conc
			if cand.probeImage {
				imageCap = 1
			}
			updates := map[string]any{
				"image_inflight": gorm.Expr("image_inflight + 1"),
				"last_used_at":   now,
				"updated_at":     now,
			}
			q := s.db.Model(&database.UpstreamAccount{}).
				Where("id = ? AND enabled = ?", a.ID, true).
				Where("status NOT IN ?", []string{"abnormal", "disabled", "异常", "禁用"}).
				Where("image_inflight < ?", imageCap).
				Where("image_cooldown_until <= ?", nowUnix).
				Where("(rate_limited_until IS NULL OR rate_limited_until <= ?)", now)
			if filter.NeedUpload {
				uploadCap := conc
				if cand.probeUpload {
					uploadCap = 1
				}
				updates["upload_inflight"] = gorm.Expr("upload_inflight + 1")
				q = q.Where("upload_inflight < ?", uploadCap).
					Where("upload_cooldown_until <= ?", nowUnix)
			}
			if dailyLimit > 0 {
				q = q.Where("(daily_image_date <> ? OR daily_image_count < ?)", today, dailyLimit)
			}
			res := q.Updates(updates)
			if res.Error != nil {
				return nil, res.Error
			}
			if res.RowsAffected == 1 {
				acc := a
				acc.ImageInflight++
				if filter.NeedUpload {
					acc.UploadInflight++
				}
				acc.LastUsedAt = &now
				return &ImageLease{
					Account:                acc,
					NeedUpload:             filter.NeedUpload,
					ProbeImage:             cand.probeImage,
					ProbeUpload:            cand.probeUpload,
					ImageCooldownSnapshot:  a.ImageCooldownUntil,
					UploadCooldownSnapshot: a.UploadCooldownUntil,
					AcquiredAt:             now,
				}, nil
			}
		}
		if !anyEligible {
			break
		}
		// All CAS attempts lost races; re-evaluate with fresh state.
		now = time.Now().UTC()
		nowUnix = now.Unix()
	}
	recovery, ok, err := s.EarliestImageRecovery(filter)
	if err != nil {
		return nil, err
	}
	noAcc := &NoImageAccountError{}
	if ok {
		if secs := recovery - time.Now().Unix(); secs > 0 {
			noAcc.RetryAfterSecs = secs
		}
	}
	if len(filter.Plans) > 0 || len(filter.Routes) > 0 || len(filter.GroupIDs) > 0 {
		authorized, authErr := s.hasAuthorizedAccount(filter)
		if authErr != nil {
			return nil, authErr
		}
		if !authorized {
			// No account matches the key's authorization at all; a
			// Retry-After would be misleading.
			noAcc.Code = CodeNoAuthorizedImageAccount
			noAcc.RetryAfterSecs = 0
		} else if noAcc.RetryAfterSecs > 0 {
			noAcc.Code = CodeImageAccountCooling
		}
	} else if noAcc.RetryAfterSecs > 0 {
		noAcc.Code = CodeImageAccountCooling
	}
	return nil, noAcc
}

// FinishImageLease settles a lease exactly once: decrements inflight and
// applies the outcome (success bookkeeping + daily count, failure,
// cooldown with streak/ladder, probe clearing rules).
func (s *Service) FinishImageLease(lease *ImageLease, outcome LeaseOutcome, opts LeaseFinishOptions) {
	if lease == nil || !lease.finished.CompareAndSwap(false, true) {
		return
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUnix := now.Unix()
	id := lease.Account.ID

	_ = s.db.Transaction(func(tx *gorm.DB) error {
		var cur database.UpstreamAccount
		if err := tx.First(&cur, id).Error; err != nil {
			return nil // account deleted mid-flight: nothing to settle
		}
		updates := map[string]any{
			"image_inflight": gorm.Expr("CASE WHEN image_inflight > 0 THEN image_inflight - 1 ELSE 0 END"),
			"last_used_at":   now,
			"updated_at":     now,
		}
		if lease.NeedUpload {
			updates["upload_inflight"] = gorm.Expr("CASE WHEN upload_inflight > 0 THEN upload_inflight - 1 ELSE 0 END")
		}

		switch outcome {
		case LeaseReleaseOnly:
			// No outcome bookkeeping.
		case LeaseSuccess:
			updates["success_count"] = gorm.Expr("success_count + 1")
			if !opts.NoDailyCount {
				updates["daily_image_count"] = gorm.Expr(
					"CASE WHEN daily_image_date = ? THEN daily_image_count + 1 ELSE 1 END", ShanghaiDate(now))
				updates["daily_image_date"] = ShanghaiDate(now)
			}
			if cur.Status != "abnormal" && cur.Status != "disabled" {
				updates["status"] = "active"
				updates["last_error"] = ""
				updates["status_reason"] = ""
				updates["rate_limited_until"] = nil
			}
			// Only a probe whose snapshot still matches may clear its track.
			clearedImage := lease.ProbeImage && cur.ImageCooldownUntil == lease.ImageCooldownSnapshot
			clearedUpload := lease.ProbeUpload && cur.UploadCooldownUntil == lease.UploadCooldownSnapshot
			if clearedImage {
				updates["image_cooldown_until"] = 0
				updates["image_cooldown_streak"] = 0
			}
			if clearedUpload {
				updates["upload_cooldown_until"] = 0
				updates["upload_cooldown_streak"] = 0
			}
			if (clearedImage || clearedUpload) &&
				(cur.ImageCooldownUntil <= nowUnix || clearedImage) &&
				(cur.UploadCooldownUntil <= nowUnix || clearedUpload) {
				updates["cooldown_reason"] = ""
			}
		case LeaseFail:
			updates["error_count"] = gorm.Expr("error_count + 1")
			if opts.Error != "" {
				updates["last_error"] = cleanErrorDisplay(opts.Error)
			}
			if opts.AuthInvalid {
				updates["status"] = "abnormal"
				updates["status_reason"] = cleanErrorDisplay(opts.Error)
			} else if opts.Transient {
				// Probe transient failure: short jittered re-cooldown on
				// the probed track, streak untouched, and never shorten a
				// sibling's longer cooldown.
				until := nowUnix + 15 + probeJitterSecs()
				if lease.ProbeImage && cur.ImageCooldownUntil <= nowUnix {
					updates["image_cooldown_until"] = until
					updates["cooldown_reason"] = firstNonEmpty(opts.Reason, "probe_transient")
				} else if lease.ProbeUpload && cur.UploadCooldownUntil <= nowUnix {
					updates["upload_cooldown_until"] = until
					updates["cooldown_reason"] = firstNonEmpty(opts.Reason, "probe_transient")
				}
			}
		case LeaseImageCooldown, LeaseUploadCooldown:
			updates["error_count"] = gorm.Expr("error_count + 1")
			if opts.Error != "" {
				updates["last_error"] = cleanErrorDisplay(opts.Error)
			}
			applyCooldown(updates, cur, outcome == LeaseUploadCooldown, opts, nowUnix)
		}
		return tx.Model(&database.UpstreamAccount{}).Where("id = ?", id).Updates(updates).Error
	})
}

// applyCooldown folds a cooldown outcome into the update map. Streak
// window dedupe: if the track is already cooling (a sibling set it), this
// failure belongs to the same incident — extend to the later deadline
// only, without incrementing the streak.
func applyCooldown(updates map[string]any, cur database.UpstreamAccount, upload bool, opts LeaseFinishOptions, nowUnix int64) {
	untilCol, streakCol := "image_cooldown_until", "image_cooldown_streak"
	curUntil, curStreak := cur.ImageCooldownUntil, cur.ImageCooldownStreak
	if upload {
		untilCol, streakCol = "upload_cooldown_until", "upload_cooldown_streak"
		curUntil, curStreak = cur.UploadCooldownUntil, cur.UploadCooldownStreak
	}
	secs := opts.CooldownSecs
	if secs <= 0 {
		ladder := opts.LadderMins
		if len(ladder) == 0 {
			ladder = []int{15}
		}
		idx := curStreak
		if idx >= len(ladder) {
			idx = len(ladder) - 1
		}
		if idx < 0 {
			idx = 0
		}
		secs = int64(ladder[idx]) * 60
	}
	until := nowUnix + secs
	if curUntil > nowUnix {
		if until > curUntil {
			updates[untilCol] = until
		}
		// Same incident window: streak unchanged.
	} else {
		updates[untilCol] = until
		updates[streakCol] = curStreak + 1
	}
	if opts.Reason != "" {
		updates["cooldown_reason"] = opts.Reason
	}
	if !upload {
		// Image cooldown supersedes the legacy limited markers.
		updates["rate_limited_until"] = nil
		if cur.Status == "limited" || cur.Status == "限流" {
			updates["status"] = "active"
		}
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ImageCapacity returns total remaining image slots across eligible
// accounts for the filter.
func (s *Service) ImageCapacity(filter ImageSelectFilter) (int, error) {
	candidates, err := s.evaluateCandidates(filter, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	total := 0
	for _, c := range candidates {
		if c.eligible {
			total += c.slots
		}
	}
	return total, nil
}

// EarliestImageRecovery returns the earliest unix time at which a
// currently-cooling (or daily-limited) account matching the filter may
// become eligible again.
func (s *Service) EarliestImageRecovery(filter ImageSelectFilter) (int64, bool, error) {
	candidates, err := s.evaluateCandidates(filter, time.Now().UTC())
	if err != nil {
		return 0, false, err
	}
	var earliest int64
	for _, c := range candidates {
		if c.recoveryAt > 0 && (earliest == 0 || c.recoveryAt < earliest) {
			earliest = c.recoveryAt
		}
	}
	return earliest, earliest > 0, nil
}

// ResetImageLeasesOnStartup clears persisted inflight counters (leases do
// not survive process restart) and migrates legacy limited accounts:
// RateLimitedUntil folds into the image cooldown exactly once (status
// leaves "limited", so re-running is a no-op).
func (s *Service) ResetImageLeasesOnStartup() error {
	now := time.Now().UTC()
	if err := s.db.Model(&database.UpstreamAccount{}).
		Where("image_inflight <> 0 OR upload_inflight <> 0").
		Updates(map[string]any{"image_inflight": 0, "upload_inflight": 0, "updated_at": now}).Error; err != nil {
		return err
	}
	var limited []database.UpstreamAccount
	if err := s.db.Where("status IN ?", []string{"limited", "限流"}).Find(&limited).Error; err != nil {
		return err
	}
	for _, a := range limited {
		updates := map[string]any{
			"status":             "active",
			"rate_limited_until": nil,
			"updated_at":         now,
		}
		if a.RateLimitedUntil != nil && a.RateLimitedUntil.After(now) &&
			a.RateLimitedUntil.Unix() > a.ImageCooldownUntil {
			updates["image_cooldown_until"] = a.RateLimitedUntil.Unix()
			if a.CooldownReason == "" {
				reason := cleanErrorDisplay(a.StatusReason)
				if reason == "" {
					reason = "image_quota"
				}
				updates["cooldown_reason"] = reason
			}
		}
		if err := s.db.Model(&database.UpstreamAccount{}).
			Where("id = ? AND status IN ?", a.ID, []string{"limited", "限流"}).
			Updates(updates).Error; err != nil {
			return err
		}
	}
	return nil
}

// ClearCooldown manually clears cooldown state for the given accounts.
// kind: ""/"all" clears both tracks, "image"/"upload" one track. Streaks
// reset with their track; reason clears when no track remains cooling.
func (s *Service) ClearCooldown(ids []string, kind string) ([]string, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "" && kind != "all" && kind != "image" && kind != "upload" {
		return nil, fmt.Errorf("%w: invalid cooldown kind %q", ErrValidation, kind)
	}
	now := time.Now().UTC()
	cleared := []string{}
	for _, idStr := range ids {
		id, err := parseAccountID(idStr)
		if err != nil {
			return cleared, err
		}
		var cur database.UpstreamAccount
		if err := s.db.First(&cur, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return cleared, ErrNotFound
			}
			return cleared, err
		}
		updates := map[string]any{"updated_at": now}
		if kind == "" || kind == "all" || kind == "image" {
			updates["image_cooldown_until"] = 0
			updates["image_cooldown_streak"] = 0
			updates["rate_limited_until"] = nil
			if cur.Status == "limited" || cur.Status == "限流" {
				updates["status"] = "active"
			}
		}
		if kind == "" || kind == "all" || kind == "upload" {
			updates["upload_cooldown_until"] = 0
			updates["upload_cooldown_streak"] = 0
		}
		imageLeft := cur.ImageCooldownUntil > now.Unix() && kind == "upload"
		uploadLeft := cur.UploadCooldownUntil > now.Unix() && kind == "image"
		if !imageLeft && !uploadLeft {
			updates["cooldown_reason"] = ""
		}
		if err := s.db.Model(&database.UpstreamAccount{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return cleared, err
		}
		cleared = append(cleared, formatAccountID(id))
	}
	return cleared, nil
}
