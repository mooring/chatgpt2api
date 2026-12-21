package chatgpt

import (
	"net/http"
	"testing"
	"time"
)

func TestUpstreamErrorParsesRetryAfterHeader(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After", "240")
	err := newUpstreamErrorWithHeaders(http.StatusTooManyRequests, []byte(`{"detail":"slow down"}`), h)
	if err.RetryAfterSecs != 240 {
		t.Fatalf("expected RetryAfterSecs=240, got %d", err.RetryAfterSecs)
	}

	h = http.Header{}
	h.Set("Retry-After", time.Now().Add(5*time.Minute).UTC().Format(http.TimeFormat))
	err = newUpstreamErrorWithHeaders(http.StatusTooManyRequests, []byte(`{"detail":"slow down"}`), h)
	if err.RetryAfterSecs < 240 || err.RetryAfterSecs > 360 {
		t.Fatalf("expected HTTP-date Retry-After ~300s, got %d", err.RetryAfterSecs)
	}

	err = newUpstreamErrorWithHeaders(http.StatusTooManyRequests, []byte(`{"detail":"slow down"}`), nil)
	if err.RetryAfterSecs != 0 {
		t.Fatalf("missing header must give 0, got %d", err.RetryAfterSecs)
	}
}
