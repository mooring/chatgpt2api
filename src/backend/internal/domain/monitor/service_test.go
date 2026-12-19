package monitor

import (
	"testing"
)

func TestMonitorSnapshotTimingsAndEgress(t *testing.T) {
	svc := NewService(t.TempDir())
	svc.SetEgressProvider(func() map[string]int {
		return map[string]int{"http://proxy-a:8080": 2}
	})

	svc.StartCall("c1", "/v1/images/generations", "gpt-image-2", "image")
	svc.UpdateStage("c1", "upstream", "调用上游", "a@example.com", "sending")
	svc.FinishCallWithTimings("c1", "success", 200, "a@example.com", "", "", true, 2, map[string]int{
		"prepare_ms":     120,
		"upstream_ms":    800,
		"resolve_ms":     2400,
		"download_ms":    180,
		"entry_queue_ms": 600,
	})

	svc.StartCall("c2", "/v1/chat/completions", "gpt-5.6", "chat")
	svc.FinishCallWithTimings("c2", "rate_limited", 429, "b@example.com", "busy", "too many requests", false, 1, map[string]int{
		"upstream_ms":     300,
		"account_wait_ms": 1500,
		"egress_wait_ms":  1200,
	})

	snap := svc.Snapshot()
	if snap.Summary["completed"] != 2 || snap.Summary["success"] != 1 || snap.Summary["rate_limited"] != 1 {
		t.Fatalf("unexpected counts: %+v", snap.Summary)
	}
	if snap.Summary["active_egress_count"] != 2 {
		t.Fatalf("expected active_egress_count=2, got %v", snap.Summary["active_egress_count"])
	}
	metricP95, ok := snap.Summary["metric_p95"].(map[string]int)
	if !ok || metricP95["upstream_ms"] != 800 || metricP95["resolve_ms"] != 2400 {
		t.Fatalf("unexpected metric_p95: %+v", snap.Summary["metric_p95"])
	}
	slowCounts, ok := snap.Summary["slow_counts"].(map[string]int)
	if !ok || slowCounts["handler_queue"] != 1 || slowCounts["account_wait"] != 1 || slowCounts["egress_wait"] != 1 || slowCounts["local_reject_or_busy"] != 1 {
		t.Fatalf("unexpected slow_counts: %+v", snap.Summary["slow_counts"])
	}
	if snap.Summary["account_switch_requests"] != 1 || snap.Summary["account_switch_success"] != 1 {
		t.Fatalf("unexpected switch stats: %+v", snap.Summary)
	}
}
