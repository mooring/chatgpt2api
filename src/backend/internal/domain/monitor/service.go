package monitor

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

const (
	defaultCompletedCapacity = 500
	defaultEventCapacity     = 2000
)

type RuntimeEnvironment struct {
	RuntimeMode          string   `json:"runtime_mode"` // "binary"
	InstanceName         string   `json:"instance_name"`
	Distribution         string   `json:"distribution"`
	KernelVersion        string   `json:"kernel_version"`
	Architecture         string   `json:"architecture"`
	GoVersion            string   `json:"go_version"`
	CPUCapacity          float64  `json:"cpu_capacity"`
	ServiceStartedAt     string   `json:"service_started_at"`
	ServiceUptimeSeconds int64    `json:"service_uptime_seconds"`
	ProcessCPUPercent    *float64 `json:"process_cpu_percent"`
	ProcessMemoryBytes   *uint64  `json:"process_memory_bytes"`
	ProcessMemoryPercent *float64 `json:"process_memory_percent"`
	MemoryScope          string   `json:"memory_scope"` // "system"
	MemoryPercent        *float64 `json:"memory_percent"`
	StoragePercent       *float64 `json:"storage_percent"`
	NetworkRxBytesPerSec *float64 `json:"network_rx_bytes_per_sec"`
	NetworkTxBytesPerSec *float64 `json:"network_tx_bytes_per_sec"`
}

type MonitorEvent struct {
	Time       string `json:"time"`
	CallID     string `json:"call_id"`
	Event      string `json:"event"`
	Label      string `json:"label"`
	DetailText string `json:"detail_text"`
	TimingText string `json:"timing_text"`
}

type MonitorRecord struct {
	CallID          string         `json:"call_id"`
	Endpoint        string         `json:"endpoint,omitempty"`
	Model           string         `json:"model,omitempty"`
	Business        string         `json:"business,omitempty"`
	Status          string         `json:"status,omitempty"`
	Stage           string         `json:"stage,omitempty"`
	StageLabel      string         `json:"stage_label,omitempty"`
	AccountEmail    string         `json:"account_email,omitempty"`
	StartedAt       string         `json:"started_at,omitempty"`
	EndedAt         string         `json:"ended_at,omitempty"`
	DurationMs      int64          `json:"duration_ms,omitempty"`
	StatusCode      int            `json:"status_code,omitempty"`
	ErrorCode       string         `json:"error_code,omitempty"`
	ErrorMessage    string         `json:"error_message,omitempty"`
	AccountSwitched bool           `json:"account_switched,omitempty"`
	AttemptCount    int            `json:"attempt_count,omitempty"`
	Metrics         map[string]any `json:"metrics"`
	Perf            map[string]any `json:"perf"`
	TimingsMs       map[string]int `json:"timings_ms"`
	Images          map[string]any `json:"images"`
	Egress          map[string]any `json:"egress"`
	AccountAttempt  map[string]any `json:"account_attempt"`
	Presentation    map[string]any `json:"presentation"`
	startedTime     time.Time
}

type MonitorRecordDetail struct {
	MonitorRecord
	Events []MonitorEvent `json:"events"`
}

type ActiveStageItem struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

type DiagnosticItem struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value any    `json:"value"`
	Meta  string `json:"meta"`
	Tone  string `json:"tone"`
}

type DiagnosticGroup struct {
	Key   string           `json:"key"`
	Title string           `json:"title"`
	Meta  string           `json:"meta"`
	Items []DiagnosticItem `json:"items"`
}

type RealtimeSnapshot struct {
	SchemaVersion       int               `json:"schema_version"`
	UpdatedAt           string            `json:"updated_at"`
	Threadpool          map[string]int    `json:"threadpool"`
	Window              map[string]int    `json:"window"`
	Summary             map[string]any    `json:"summary"`
	Active              []MonitorRecord   `json:"active"`
	Recent              []MonitorRecord   `json:"recent"`
	Slow                []MonitorRecord   `json:"slow"`
	MetricLabels        map[string]string `json:"metric_labels"`
	CompletedWindowText string            `json:"completed_window_text"`
	EntryQueueText      string            `json:"entry_queue_text"`
	ActiveStageItems    []ActiveStageItem `json:"active_stage_items"`
	DiagnosticGroups    []DiagnosticGroup `json:"diagnostic_groups"`
}

type Service struct {
	dataDir        string
	startedAt      time.Time
	egressProvider func() map[string]int

	mu        sync.RWMutex
	active    map[string]*MonitorRecord
	completed []MonitorRecord
	events    []MonitorEvent
	byCallID  map[string][]MonitorEvent

	runtimeMu     sync.Mutex
	lastRuntimeAt time.Time
	cachedRuntime *RuntimeEnvironment
	lastNetTime   time.Time
	lastNetRx     uint64
	lastNetTx     uint64
	hasNetSample  bool
	proc          *process.Process
}

func NewService(dataDir string) *Service {
	p, _ := process.NewProcess(int32(os.Getpid()))
	return &Service{
		dataDir:   dataDir,
		startedAt: time.Now().UTC(),
		active:    make(map[string]*MonitorRecord),
		completed: make([]MonitorRecord, 0, defaultCompletedCapacity),
		events:    make([]MonitorEvent, 0, defaultEventCapacity),
		byCallID:  make(map[string][]MonitorEvent),
		proc:      p,
	}
}

func (s *Service) SetEgressProvider(fn func() map[string]int) {
	s.mu.Lock()
	s.egressProvider = fn
	s.mu.Unlock()
}

func (s *Service) ActiveCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.active)
}

func (s *Service) StartCall(callID, endpoint, model, business string) {
	now := time.Now().UTC()
	rec := &MonitorRecord{
		CallID:         callID,
		Endpoint:       endpoint,
		Model:          model,
		Business:       business,
		Status:         "running",
		Stage:          "dispatch",
		StageLabel:     "请求处理中",
		StartedAt:      now.Format(time.RFC3339),
		AttemptCount:   1,
		Metrics:        map[string]any{},
		Perf:           map[string]any{},
		TimingsMs:      map[string]int{},
		Images:         map[string]any{},
		Egress:         map[string]any{},
		AccountAttempt: map[string]any{},
		Presentation: map[string]any{
			"status": map[string]any{"label": "运行中", "tone": "info"},
		},
		startedTime: now,
	}
	s.mu.Lock()
	s.active[callID] = rec
	s.appendEventLocked(MonitorEvent{
		Time:       now.Format(time.RFC3339),
		CallID:     callID,
		Event:      "request_started",
		Label:      "请求开始",
		DetailText: fmt.Sprintf("%s · %s", endpoint, model),
		TimingText: "0ms",
	})
	s.mu.Unlock()
}

func (s *Service) UpdateStage(callID, stage, stageLabel, accountEmail, detail string) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.active[callID]
	if !ok {
		return
	}
	rec.Stage = stage
	rec.StageLabel = stageLabel
	if accountEmail != "" {
		rec.AccountEmail = accountEmail
	}
	elapsed := now.Sub(rec.startedTime).Milliseconds()
	rec.DurationMs = elapsed
	s.appendEventLocked(MonitorEvent{
		Time:       now.Format(time.RFC3339),
		CallID:     callID,
		Event:      stage,
		Label:      stageLabel,
		DetailText: detail,
		TimingText: fmt.Sprintf("%dms", elapsed),
	})
}

func (s *Service) FinishCall(callID, status string, statusCode int, accountEmail, errCode, errMsg string, switched bool, attempts int) {
	s.FinishCallWithTimings(callID, status, statusCode, accountEmail, errCode, errMsg, switched, attempts, nil)
}

func (s *Service) FinishCallWithTimings(callID, status string, statusCode int, accountEmail, errCode, errMsg string, switched bool, attempts int, timingsMs map[string]int) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.active[callID]
	if !ok {
		return
	}
	delete(s.active, callID)
	rec.Status = status
	rec.Stage = "completed"
	rec.StageLabel = "已完成"
	rec.EndedAt = now.Format(time.RFC3339)
	rec.DurationMs = now.Sub(rec.startedTime).Milliseconds()
	rec.StatusCode = statusCode
	if accountEmail != "" {
		rec.AccountEmail = accountEmail
	}
	rec.ErrorCode = errCode
	rec.ErrorMessage = errMsg
	rec.AccountSwitched = switched
	if attempts > 0 {
		rec.AttemptCount = attempts
	}
	if rec.TimingsMs == nil {
		rec.TimingsMs = map[string]int{}
	}
	for k, v := range timingsMs {
		if v >= 0 {
			rec.TimingsMs[k] = v
		}
	}
	rec.TimingsMs["total_ms"] = int(rec.DurationMs)
	tone := "success"
	label := "成功"
	switch status {
	case "failed", "error":
		tone = "danger"
		label = "失败"
	case "rate_limited":
		tone = "warning"
		label = "限流"
	case "text_review":
		tone = "warning"
		label = "文本审核"
	}
	rec.Presentation = map[string]any{
		"status": map[string]any{"label": label, "tone": tone},
	}

	s.completed = append(s.completed, *rec)
	if len(s.completed) > defaultCompletedCapacity {
		s.completed = s.completed[len(s.completed)-defaultCompletedCapacity:]
	}
	s.appendEventLocked(MonitorEvent{
		Time:       now.Format(time.RFC3339),
		CallID:     callID,
		Event:      "request_finished",
		Label:      label,
		DetailText: errMsg,
		TimingText: fmt.Sprintf("%dms", rec.DurationMs),
	})
}

func (s *Service) appendEventLocked(ev MonitorEvent) {
	s.events = append(s.events, ev)
	if len(s.events) > defaultEventCapacity {
		s.events = s.events[len(s.events)-defaultEventCapacity:]
	}
	s.byCallID[ev.CallID] = append(s.byCallID[ev.CallID], ev)
	if len(s.byCallID) > defaultCompletedCapacity*2 {
		// Trim oldest call events outside active/completed window
		keep := make(map[string]struct{}, len(s.active)+len(s.completed))
		for id := range s.active {
			keep[id] = struct{}{}
		}
		for _, c := range s.completed {
			keep[c.CallID] = struct{}{}
		}
		for id := range s.byCallID {
			if _, ok := keep[id]; !ok {
				delete(s.byCallID, id)
			}
		}
	}
}

func (s *Service) Snapshot() RealtimeSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now().UTC()
	activeList := make([]MonitorRecord, 0, len(s.active))
	stageCounts := map[string]int{}
	activeByModel := map[string]int{}
	for _, r := range s.active {
		cp := *r
		cp.DurationMs = now.Sub(r.startedTime).Milliseconds()
		activeList = append(activeList, cp)
		lbl := cp.StageLabel
		if lbl == "" {
			lbl = "处理中"
		}
		stageCounts[lbl]++
		if cp.Model != "" {
			activeByModel[cp.Model]++
		}
	}
	sort.Slice(activeList, func(i, j int) bool { return activeList[i].DurationMs > activeList[j].DurationMs })

	recent := make([]MonitorRecord, 0, len(s.completed))
	var (
		successCount, failedCount, limitedCount, reviewCount int
		switchReqs, switchSuccess, totalSwitchHops           int
		localRejectCount, handlerQueueSlow, streamFirstSlow  int
		accountWaitSlow, egressWaitSlow                      int
		durations                                            []int64
	)
	byModel := map[string]int{}
	metricSamples := map[string][]int64{}
	for i := len(s.completed) - 1; i >= 0; i-- {
		c := s.completed[i]
		recent = append(recent, c)
		durations = append(durations, c.DurationMs)
		if c.Model != "" {
			byModel[c.Model]++
		}
		switch c.Status {
		case "success":
			successCount++
		case "rate_limited":
			limitedCount++
		case "text_review":
			reviewCount++
		default:
			failedCount++
		}
		if c.StatusCode == 429 || c.StatusCode == 503 || strings.Contains(c.ErrorCode, "busy") {
			localRejectCount++
		}
		if c.AccountSwitched {
			switchReqs++
			if c.AttemptCount > 1 {
				totalSwitchHops += c.AttemptCount - 1
			} else {
				totalSwitchHops++
			}
			if c.Status == "success" {
				switchSuccess++
			}
		}
		for mk, mv := range c.TimingsMs {
			if mv > 0 {
				metricSamples[mk] = append(metricSamples[mk], int64(mv))
			}
		}
		if v := c.TimingsMs["entry_queue_ms"]; v >= 500 {
			handlerQueueSlow++
		}
		if v := c.TimingsMs["stream_first_ms"]; v >= 5000 {
			streamFirstSlow++
		}
		if v := c.TimingsMs["account_wait_ms"]; v >= 1000 {
			accountWaitSlow++
		}
		if v := c.TimingsMs["egress_wait_ms"]; v >= 1000 {
			egressWaitSlow++
		}
	}

	metricP95 := map[string]int{}
	for mk, vals := range metricSamples {
		_, p95 := durationStats(vals)
		metricP95[mk] = int(p95)
	}
	entryQueueP95 := metricP95["entry_queue_ms"]

	activeByEgress := map[string]int{}
	if s.egressProvider != nil {
		for k, v := range s.egressProvider() {
			if v > 0 {
				activeByEgress[k] = v
			}
		}
	}
	activeEgressCount := 0
	for _, v := range activeByEgress {
		activeEgressCount += v
	}

	switchAvg := 0.0
	if switchReqs > 0 {
		switchAvg = round1(float64(totalSwitchHops) / float64(switchReqs))
	}

	slow := append([]MonitorRecord(nil), recent...)
	sort.Slice(slow, func(i, j int) bool { return slow[i].DurationMs > slow[j].DurationMs })
	if len(slow) > 20 {
		slow = slow[:20]
	}

	measured := len(recent)
	successRate := 0.0
	if measured > 0 {
		successRate = math.Round(float64(successCount)*1000/float64(measured)) / 10
	}
	avgDur, p95Dur := durationStats(durations)

	stageItems := make([]ActiveStageItem, 0, len(stageCounts))
	for k, v := range stageCounts {
		stageItems = append(stageItems, ActiveStageItem{Label: k, Count: v})
	}
	sort.Slice(stageItems, func(i, j int) bool { return stageItems[i].Count > stageItems[j].Count })

	return RealtimeSnapshot{
		SchemaVersion: 1,
		UpdatedAt:     now.Format(time.RFC3339),
		Threadpool: map[string]int{
			"tokens":          runtime.NumGoroutine(),
			"previous_tokens": runtime.NumGoroutine(),
		},
		Window: map[string]int{
			"completed":          len(s.completed),
			"completed_capacity": defaultCompletedCapacity,
			"events":             len(s.events),
			"event_capacity":     defaultEventCapacity,
		},
		Summary: map[string]any{
			"active":                       len(activeList),
			"completed":                    measured,
			"success":                      successCount,
			"partial_success":              0,
			"failed":                       failedCount,
			"rate_limited":                 limitedCount,
			"text_review":                  reviewCount,
			"measured":                     measured,
			"success_rate":                 successRate,
			"account_switch_requests":      switchReqs,
			"account_switches":             totalSwitchHops,
			"account_switch_success":       switchSuccess,
			"account_switch_recovery_rate": ratioPercent(switchSuccess, switchReqs),
			"switch_unrecovered":           switchReqs - switchSuccess,
			"switch_average":               switchAvg,
			"stream_error_requests":        0,
			"avg_duration_ms":              avgDur,
			"p95_duration_ms":              p95Dur,
			"entry_queue_p95_ms":           entryQueueP95,
			"active_egress_count":          activeEgressCount,
			"metric_p95":                   metricP95,
			"slow_counts": map[string]int{
				"handler_queue":        handlerQueueSlow,
				"stream_first_queue":   streamFirstSlow,
				"account_wait":         accountWaitSlow,
				"egress_wait":          egressWaitSlow,
				"total_over_120s":      countOverMs(durations, 120000),
				"local_reject_or_busy": localRejectCount,
			},
			"by_model":         byModel,
			"active_by_model":  activeByModel,
			"active_by_egress": activeByEgress,
			"active_by_stage":  stageCounts,
		},
		Active: activeList,
		Recent: recent,
		Slow:   slow,
		MetricLabels: map[string]string{
			"total_ms":        "总耗时",
			"prepare_ms":      "参考图上传/预处理",
			"upstream_ms":     "上游请求耗时",
			"resolve_ms":      "出图轮询耗时",
			"download_ms":     "资源下载/落盘",
			"entry_queue_ms":  "入口排队",
			"account_wait_ms": "账号槽位等待",
			"egress_wait_ms":  "出口等待",
		},
		CompletedWindowText: fmt.Sprintf("%d / %d", len(s.completed), defaultCompletedCapacity),
		EntryQueueText:      fmt.Sprintf("Goroutines: %d · 活跃出口: %d", runtime.NumGoroutine(), activeEgressCount),
		ActiveStageItems:    stageItems,
		DiagnosticGroups: []DiagnosticGroup{
			{
				Key:   "overview",
				Title: "实时窗口概览",
				Meta:  fmt.Sprintf("最近 %d 条", measured),
				Items: []DiagnosticItem{
					{Key: "active", Label: "活跃请求", Value: len(activeList), Meta: "进行中", Tone: "info"},
					{Key: "success_rate", Label: "成功率", Value: fmt.Sprintf("%.1f%%", successRate), Meta: fmt.Sprintf("%d/%d", successCount, measured), Tone: "success"},
					{Key: "p95", Label: "P95 耗时", Value: fmt.Sprintf("%dms", p95Dur), Meta: fmt.Sprintf("均值 %dms", avgDur), Tone: "muted"},
					{Key: "upstream_p95", Label: "上游 P95", Value: fmt.Sprintf("%dms", metricP95["upstream_ms"]), Meta: fmt.Sprintf("轮询 P95 %dms", metricP95["resolve_ms"]), Tone: "muted"},
				},
			},
		},
	}
}

func (s *Service) Detail(callID string) (*MonitorRecordDetail, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if rec, ok := s.active[callID]; ok {
		cp := *rec
		cp.DurationMs = time.Since(rec.startedTime).Milliseconds()
		evs := append([]MonitorEvent(nil), s.byCallID[callID]...)
		return &MonitorRecordDetail{MonitorRecord: cp, Events: evs}, true
	}
	for i := len(s.completed) - 1; i >= 0; i-- {
		if s.completed[i].CallID == callID {
			evs := append([]MonitorEvent(nil), s.byCallID[callID]...)
			return &MonitorRecordDetail{MonitorRecord: s.completed[i], Events: evs}, true
		}
	}
	return nil, false
}

// RuntimeSnapshot returns a 1-second cached host & Go process environment snapshot.
func (s *Service) RuntimeSnapshot() RuntimeEnvironment {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()

	if s.cachedRuntime != nil && time.Since(s.lastRuntimeAt) < time.Second {
		cp := *s.cachedRuntime
		return cp
	}

	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "unknown"
	}
	dist := runtime.GOOS
	kernel := "unknown"
	if info, err := host.Info(); err == nil && info != nil {
		if info.Platform != "" {
			dist = strings.TrimSpace(info.Platform + " " + info.PlatformVersion)
		}
		if info.KernelVersion != "" {
			kernel = info.KernelVersion
		}
	}

	cpuCap := float64(runtime.NumCPU())
	var memPct, procMemPct, procCPUPct, storagePct, rxRate, txRate *float64
	var procMemBytes *uint64

	var totalMem uint64
	if vm, err := mem.VirtualMemory(); err == nil && vm != nil && vm.Total > 0 {
		totalMem = vm.Total
		p := round1(vm.UsedPercent)
		memPct = &p
	}

	if s.proc != nil {
		if mi, err := s.proc.MemoryInfo(); err == nil && mi != nil {
			rss := mi.RSS
			procMemBytes = &rss
			if totalMem > 0 {
				p := round1(float64(rss) * 100.0 / float64(totalMem))
				procMemPct = &p
			}
		}
		if cp, err := s.proc.CPUPercent(); err == nil && !math.IsNaN(cp) {
			norm := round1(math.Max(0, math.Min(100, cp/math.Max(1, cpuCap))))
			procCPUPct = &norm
		}
	}

	if du, err := disk.Usage(s.dataDir); err == nil && du != nil && du.Total > 0 {
		p := round1(du.UsedPercent)
		storagePct = &p
	}

	if counters, err := gnet.IOCounters(true); err == nil {
		var rx, tx uint64
		for _, c := range counters {
			if c.Name == "lo" || c.Name == "lo0" {
				continue
			}
			rx += c.BytesRecv
			tx += c.BytesSent
		}
		now := time.Now()
		if s.hasNetSample {
			dt := now.Sub(s.lastNetTime).Seconds()
			if dt > 0 && rx >= s.lastNetRx && tx >= s.lastNetTx {
				r := round1(float64(rx-s.lastNetRx) / dt)
				t := round1(float64(tx-s.lastNetTx) / dt)
				rxRate = &r
				txRate = &t
			}
		}
		s.lastNetTime = now
		s.lastNetRx = rx
		s.lastNetTx = tx
		s.hasNetSample = true
	}

	snap := RuntimeEnvironment{
		RuntimeMode:          "binary",
		InstanceName:         hostname,
		Distribution:         dist,
		KernelVersion:        kernel,
		Architecture:         runtime.GOARCH,
		GoVersion:            strings.TrimPrefix(runtime.Version(), "go"),
		CPUCapacity:          cpuCap,
		ServiceStartedAt:     s.startedAt.Format(time.RFC3339),
		ServiceUptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
		ProcessCPUPercent:    procCPUPct,
		ProcessMemoryBytes:   procMemBytes,
		ProcessMemoryPercent: procMemPct,
		MemoryScope:          "system",
		MemoryPercent:        memPct,
		StoragePercent:       storagePct,
		NetworkRxBytesPerSec: rxRate,
		NetworkTxBytesPerSec: txRate,
	}
	s.cachedRuntime = &snap
	s.lastRuntimeAt = time.Now()
	return snap
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func ratioPercent(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return round1(float64(num) * 100.0 / float64(den))
}

func durationStats(durs []int64) (avg int64, p95 int64) {
	if len(durs) == 0 {
		return 0, 0
	}
	var sum int64
	sorted := append([]int64(nil), durs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	for _, d := range sorted {
		sum += d
	}
	idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sum / int64(len(sorted)), sorted[idx]
}

func countOverMs(durs []int64, threshold int64) int {
	n := 0
	for _, d := range durs {
		if d > threshold {
			n++
		}
	}
	return n
}
