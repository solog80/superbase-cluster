package cache

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const gzipMinBytes = 1024

// EncodedPayload holds pre-serialized JSON bytes plus an optional pre-gzipped
// representation so cache hits never re-encode or re-compress on the hot path.
type EncodedPayload struct {
	Raw      []byte
	Gzip     []byte
	CachedAt time.Time
	Meta     any
}

// NewEncodedPayload builds an immutable EncodedPayload, pre-compressing with
// gzip when raw exceeds gzipMinBytes.
func NewEncodedPayload(raw []byte, meta any) *EncodedPayload {
	var gz []byte
	if len(raw) >= gzipMinBytes {
		var buf bytes.Buffer
		w, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err == nil {
			if _, err = w.Write(raw); err == nil && w.Close() == nil {
				gz = buf.Bytes()
			}
		}
	}
	return &EncodedPayload{
		Raw:      raw,
		Gzip:     gz,
		CachedAt: time.Now(),
		Meta:     meta,
	}
}

// WriteJSON writes pre-encoded bytes (gzipped when client accepts gzip and a
// pre-gzipped buffer is available) with zero serialization overhead.
func (p *EncodedPayload) WriteJSON(w http.ResponseWriter, r *http.Request, status int, xCache string) {
	w.Header().Set("Content-Type", "application/json")
	if xCache != "" {
		w.Header().Set("X-Cache", xCache)
	}
	if len(p.Gzip) > 0 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.WriteHeader(status)
		_, _ = w.Write(p.Gzip)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(p.Raw)
}

// SingleSlot is a lock-free atomic SWR cache for singleton payloads (catalog,
// EPG snapshots, active events).
type SingleSlot struct {
	ttl    time.Duration
	val    atomic.Pointer[EncodedPayload]
	flight Singleflight[*EncodedPayload]
}

func NewSingleSlot(ttl time.Duration) *SingleSlot {
	return &SingleSlot{ttl: ttl}
}

func (s *SingleSlot) Peek() (entry *EncodedPayload, fresh bool) {
	p := s.val.Load()
	if p == nil {
		return nil, false
	}
	return p, time.Since(p.CachedAt) < s.ttl
}

func (s *SingleSlot) Set(p *EncodedPayload) {
	s.val.Store(p)
}

func (s *SingleSlot) Purge() {
	s.val.Store(nil)
}

// Revalidate runs fn via singleflight so concurrent refreshes share one call.
func (s *SingleSlot) Revalidate(fn func() (*EncodedPayload, error)) (*EncodedPayload, error) {
	return s.flight.Do("singleton", func() (*EncodedPayload, error) {
		p, err := fn()
		if err == nil && p != nil {
			s.val.Store(p)
		}
		return p, err
	})
}

// BoundedCache is a thread-safe, bounded TTL cache with singleflight
// revalidation (used for news queries, Bible chapters, and EPG windows).
type BoundedCache struct {
	mu      sync.RWMutex
	maxSize int
	ttl     time.Duration
	entries map[string]*EncodedPayload
	order   []string
	flight  Singleflight[*EncodedPayload]
}

func NewBoundedCache(maxSize int, ttl time.Duration) *BoundedCache {
	if maxSize <= 0 {
		maxSize = 64
	}
	return &BoundedCache{
		maxSize: maxSize,
		ttl:     ttl,
		entries: make(map[string]*EncodedPayload, maxSize),
		order:   make([]string, 0, maxSize),
	}
}

func (b *BoundedCache) Get(key string) (entry *EncodedPayload, fresh bool) {
	b.mu.RLock()
	p := b.entries[key]
	b.mu.RUnlock()
	if p == nil {
		return nil, false
	}
	if b.ttl <= 0 {
		return p, true
	}
	return p, time.Since(p.CachedAt) < b.ttl
}

func (b *BoundedCache) Put(key string, p *EncodedPayload) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.entries[key]; exists {
		b.entries[key] = p
		return
	}

	if len(b.entries) >= b.maxSize {
		b.evictLocked()
	}
	b.entries[key] = p
	b.order = append(b.order, key)
}

func (b *BoundedCache) evictLocked() {
	// First drop expired entries if TTL is configured.
	if b.ttl > 0 {
		now := time.Now()
		kept := b.order[:0]
		for _, k := range b.order {
			if p, ok := b.entries[k]; ok && now.Sub(p.CachedAt) < b.ttl {
				kept = append(kept, k)
			} else {
				delete(b.entries, k)
			}
		}
		b.order = kept
	}
	// If still at capacity, evict the oldest entry.
	for len(b.entries) >= b.maxSize && len(b.order) > 0 {
		oldest := b.order[0]
		b.order = b.order[1:]
		delete(b.entries, oldest)
	}
}

func (b *BoundedCache) Clear() {
	b.mu.Lock()
	b.entries = make(map[string]*EncodedPayload, b.maxSize)
	b.order = b.order[:0]
	b.mu.Unlock()
}

// Revalidate runs fn once per key across concurrent callers and stores the result.
func (b *BoundedCache) Revalidate(key string, fn func() (*EncodedPayload, error)) (*EncodedPayload, error) {
	return b.flight.Do(key, func() (*EncodedPayload, error) {
		p, err := fn()
		if err == nil && p != nil {
			b.Put(key, p)
		}
		return p, err
	})
}
