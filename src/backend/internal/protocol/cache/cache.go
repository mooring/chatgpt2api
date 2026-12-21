// Package cache provides the in-memory completion cache and in-flight
// request deduplication shared by the protocol layer.
//
// WARNING — protocol partitioning: this cache currently serves only the
// Chat Completions protocol (/v1/chat/completions), and MakeKey does not
// include any protocol discriminator. Before adding Responses API
// (/v1/responses) caching here, keys MUST be partitioned by protocol
// (e.g. a "chat:" / "responses:" key prefix or separate cache instances).
// Chat and Responses payloads for the same model/messages are not
// interchangeable, so an unpartitioned key would serve one protocol's
// cached payload to the other.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

type Entry struct {
	Value     any
	ExpiresAt time.Time
}

type inflight struct {
	done chan struct{}
	val  any
	err  error
}

type CompletionCache struct {
	mu       sync.Mutex
	entries  map[string]Entry
	order    []string
	inflight map[string]*inflight
}

func NewCompletionCache() *CompletionCache {
	return &CompletionCache{
		entries:  make(map[string]Entry),
		inflight: make(map[string]*inflight),
	}
}

func MakeKey(model string, messages any, extra any) string {
	raw, _ := json.Marshal(struct {
		M any `json:"m"`
		P any `json:"p"`
		E any `json:"e"`
	}{model, messages, extra})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (c *CompletionCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.ExpiresAt) {
		delete(c.entries, key)
		return nil, false
	}
	return e.Value, true
}

func (c *CompletionCache) Set(key string, val any, ttl time.Duration, maxEntries int) {
	if ttl <= 0 || maxEntries <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		c.order = append(c.order, key)
	}
	c.entries[key] = Entry{
		Value:     val,
		ExpiresAt: time.Now().Add(ttl),
	}
	for len(c.entries) > maxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// Do deduplicates concurrent identical requests while in-flight.
func (c *CompletionCache) Do(key string, fn func() (any, error)) (any, error) {
	c.mu.Lock()
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.val, call.err
	}
	call := &inflight{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	val, err := fn()
	call.val, call.err = val, err
	close(call.done)

	c.mu.Lock()
	delete(c.inflight, key)
	c.mu.Unlock()
	return val, err
}
