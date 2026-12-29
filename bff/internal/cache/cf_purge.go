package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	CatalogCacheControl = "public, max-age=0, s-maxage=30, stale-while-revalidate=30"
	EPGCacheControl     = "public, max-age=0, s-maxage=60, stale-while-revalidate=60"
	AdsCacheControl     = "public, max-age=0, s-maxage=30, stale-while-revalidate=30"
	EventsCacheControl  = "public, max-age=0, s-maxage=30, stale-while-revalidate=30"
	NewsCacheControl    = "public, max-age=0, s-maxage=60, stale-while-revalidate=60"
	BibleCacheControl   = "public, max-age=0, s-maxage=43200, stale-while-revalidate=3600"
	NoStoreCacheControl = "no-store"
)

// CacheControlFor returns the exact Cache-Control policy for public GET/HEAD
// BFF routes. Explicitly returns "" for /api/v1/bff/chat so it stays uncached.
func CacheControlFor(r *http.Request) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ""
	}
	p := r.URL.Path
	switch {
	case p == "/api/v1/bff/ondemand/catalog":
		return CatalogCacheControl
	case p == "/api/v1/bff/epg":
		refresh := r.URL.Query().Get("refresh")
		if refresh == "1" || refresh == "true" {
			return NoStoreCacheControl
		}
		return EPGCacheControl
	case p == "/api/v1/bff/ads":
		return AdsCacheControl
	case p == "/api/v1/bff/redis/get/events:active":
		return EventsCacheControl
	case strings.HasPrefix(p, "/api/v1/bff/news/"):
		return NewsCacheControl
	case strings.HasPrefix(p, "/api/v1/bff/bible/"):
		return BibleCacheControl
	default:
		return ""
	}
}

// Purger tracks recently served cacheable URLs and purges them from Cloudflare.
type Purger struct {
	httpClient *http.Client
	apiToken   string
	zoneID     string
	publicBase string

	mu            sync.Mutex
	remembered    map[string]time.Time
	maxRemembered int
	rememberTTL   time.Duration

	legacyPurgeAt       map[string]time.Time
	legacyPurgeCooldown time.Duration
}

func NewPurger(client *http.Client, apiToken, zoneID, publicBase string) *Purger {
	return &Purger{
		httpClient:          client,
		apiToken:            apiToken,
		zoneID:              zoneID,
		publicBase:          strings.TrimRight(publicBase, "/"),
		remembered:          make(map[string]time.Time),
		maxRemembered:       250,
		rememberTTL:         10 * time.Minute,
		legacyPurgeAt:       make(map[string]time.Time),
		legacyPurgeCooldown: 60 * time.Second,
	}
}

func (p *Purger) RememberRequest(r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return
	}
	path := r.URL.Path
	switch {
	case path == "/api/v1/bff/ondemand/catalog":
	case path == "/api/v1/bff/redis/get/events:active":
	case path == "/api/v1/bff/epg":
		refresh := r.URL.Query().Get("refresh")
		if refresh == "1" || refresh == "true" {
			return
		}
	case strings.HasPrefix(path, "/api/v1/bff/news/"):
	default:
		return
	}

	full := p.publicBase + path
	if r.URL.RawQuery != "" {
		full += "?" + r.URL.RawQuery
	}

	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, at := range p.remembered {
		if now.Sub(at) > p.rememberTTL {
			delete(p.remembered, k)
		}
	}
	if len(p.remembered) >= p.maxRemembered {
		for k := range p.remembered {
			delete(p.remembered, k)
			break
		}
	}
	p.remembered[full] = now
}

func (p *Purger) RememberedContaining(fragment string) []string {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0)
	for k, at := range p.remembered {
		if now.Sub(at) > p.rememberTTL {
			delete(p.remembered, k)
			continue
		}
		if strings.Contains(k, fragment) {
			out = append(out, k)
		}
	}
	return out
}

// AllowLegacyCatalogPurge enforces a per-IP cooldown on the legacy public purge route.
func (p *Purger) AllowLegacyCatalogPurge(r *http.Request) bool {
	ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))
	if ip == "" {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			ip = strings.TrimSpace(strings.Split(xff, ",")[0])
		}
	}
	if ip == "" {
		ip = "unknown"
	}

	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, at := range p.legacyPurgeAt {
		if now.Sub(at) > 5*time.Minute {
			delete(p.legacyPurgeAt, k)
		}
	}
	if last, ok := p.legacyPurgeAt[ip]; ok && now.Sub(last) < p.legacyPurgeCooldown {
		return false
	}
	p.legacyPurgeAt[ip] = now
	return true
}

func (p *Purger) PurgeURLs(ctx context.Context, urls []string) {
	seen := make(map[string]struct{}, len(urls))
	files := make([]string, 0, len(urls))
	for _, u := range urls {
		if u == "" {
			continue
		}
		if _, dup := seen[u]; !dup {
			seen[u] = struct{}{}
			files = append(files, u)
		}
	}
	if len(files) == 0 {
		return
	}
	if p.apiToken == "" || p.zoneID == "" {
		log.Printf("[BFF Cache] Cloudflare purge skipped (token/zone not configured)")
		return
	}

	endpoint := fmt.Sprintf("https://api.cloudflare.com/client/v4/zones/%s/purge_cache", p.zoneID)
	for i := 0; i < len(files); i += 30 {
		end := i + 30
		if end > len(files) {
			end = len(files)
		}
		chunk := files[i:end]
		body, _ := json.Marshal(map[string]any{"files": chunk})
		reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("Authorization", "Bearer "+p.apiToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := p.httpClient.Do(req)
		cancel()
		if err != nil {
			log.Printf("[BFF Cache] Cloudflare purge failed: %v", err)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("[BFF Cache] Cloudflare purge returned %d", resp.StatusCode)
		} else {
			log.Printf("[BFF Cache] Cloudflare purged %d URL(s)", len(chunk))
		}
	}
}
