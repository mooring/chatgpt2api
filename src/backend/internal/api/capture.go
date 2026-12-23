package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"chatgpt2api/internal/domain/calllog"
)

// readRawJSON reads the request body once, returning the original bytes
// (for call-log raw request recording) alongside the decoded value.
func readRawJSON(r *http.Request, dst any, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		raw = raw[:maxBytes]
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return raw, err
	}
	return raw, nil
}

// captureWriter tees the response so chat handlers can record the exact
// result returned to the caller (JSON body or SSE stream text), capped.
type captureWriter struct {
	http.ResponseWriter
	buf    bytes.Buffer
	status int
}

func newCaptureWriter(w http.ResponseWriter) *captureWriter {
	return &captureWriter{ResponseWriter: w, status: http.StatusOK}
}

func (c *captureWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *captureWriter) Write(p []byte) (int, error) {
	if c.buf.Len() < calllog.MaxRawBytes {
		room := calllog.MaxRawBytes - c.buf.Len()
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return c.ResponseWriter.Write(p)
}

func (c *captureWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *captureWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
