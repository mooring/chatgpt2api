package tlsclient

import (
	"net"
	"testing"
)

// Ported from basketikun/chatgpt2api a01bb3e: IANA non-public special-purpose
// ranges must be rejected even where Go's IsPrivate/IsGlobalUnicast miss them.
func TestIsRestrictedIPSpecialRanges(t *testing.T) {
	rejected := []string{
		"100.64.0.1", "100.127.255.254", "::ffff:100.64.10.2",
		"192.0.0.1", "198.18.0.1", "198.19.255.254", "0.0.0.1",
		"192.0.2.1", "198.51.100.1", "203.0.113.1", "240.0.0.1",
		"255.255.255.255", "127.0.0.1", "10.0.0.1", "172.16.0.1",
		"192.168.1.1", "169.254.169.254", "2001:db8::1", "100::1",
		"2001:2::1", "2001:10::1", "2001:20::1", "64:ff9b::1",
		"64:ff9b:1::1", "::ffff:0:0:1", "::1", "fe80::1", "fd00::1",
	}
	for _, raw := range rejected {
		if !isRestrictedIP(net.ParseIP(raw)) {
			t.Errorf("expected %s restricted", raw)
		}
	}
	allowed := []string{"100.63.255.255", "100.128.0.0", "8.8.8.8", "1.1.1.1", "::ffff:8.8.8.8", "2606:4700:4700::1111"}
	for _, raw := range allowed {
		if isRestrictedIP(net.ParseIP(raw)) {
			t.Errorf("expected %s allowed", raw)
		}
	}
	if !isRestrictedIP(nil) {
		t.Error("nil IP must be restricted")
	}
}
