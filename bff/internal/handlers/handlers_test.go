package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"salt-bff/internal/cache"
	"salt-bff/internal/config"
)

func TestCacheControlPolicy_NeverCachesChatOrRefresh(t *testing.T) {
	cases := []struct {
		method string
		target string
		want   string
	}{
		{"GET", "/api/v1/bff/ondemand/catalog", cache.CatalogCacheControl},
		{"GET", "/api/v1/bff/epg?from=2026-12-28T21:00:00Z&to=2026-12-29T21:00:00Z", cache.EPGCacheControl},
		{"GET", "/api/v1/bff/epg?from=2026-12-28T21:00:00Z&to=2026-12-29T21:00:00Z&refresh=1", cache.NoStoreCacheControl},
		{"GET", "/api/v1/bff/ads", cache.AdsCacheControl},
		{"GET", "/api/v1/bff/redis/get/events:active", cache.EventsCacheControl},
		{"GET", "/api/v1/bff/news/articles?limit=5&offset=0", cache.NewsCacheControl},
		{"GET", "/api/v1/bff/bible/chapter?version=en-kjv&book=john&chapter=3", cache.BibleCacheControl},
		{"GET", "/api/v1/bff/chat?roomId=salt_tv_one", ""},
		{"GET", "/api/v1/bff/redis/get/other_key", ""},
		{"POST", "/api/v1/bff/ondemand/purge-cache", ""},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		got := cache.CacheControlFor(req)
		if got != tc.want {
			t.Errorf("%s %s: CacheControlFor = %q, want %q", tc.method, tc.target, got, tc.want)
		}
	}
}

func TestCatalog_CacheHitAndGzip(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.URL.Path != "/rpc/get_on_demand_catalog" {
			http.NotFound(w, r)
			return
		}
		// Pad description so gzip buffer is generated (>1024 bytes).
		pad := strings.Repeat("Salt Media streaming catalog description. ", 40)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"shows": []any{
					map[string]any{
						"id":          "show_1",
						"title":       "Sunday Service",
						"description": pad,
						"thumbnail":   "https://cdn.example/thumb.jpg",
						"published":   true,
					},
					map[string]any{
						"id":        "show_draft",
						"title":     "Unpublished Draft",
						"published": false,
					},
				},
			},
		})
	}))
	defer upstream.Close()

	cfg := config.FromEnv()
	cfg.GoMeshURL = upstream.URL
	cfg.MeshRestURL = upstream.URL
	srv := NewServer(cfg, upstream.Client())
	h := srv.Handler()

	// Req 1: MISS
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest("GET", "/api/v1/bff/ondemand/catalog", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("req1 status = %d, body = %s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Cache") != "BFF-RAM-MISS" {
		t.Fatalf("req1 X-Cache = %q, want BFF-RAM-MISS", rec1.Header().Get("X-Cache"))
	}
	if rec1.Header().Get("Cache-Control") != cache.CatalogCacheControl {
		t.Fatalf("req1 Cache-Control = %q", rec1.Header().Get("Cache-Control"))
	}

	var body map[string]any
	if err := json.Unmarshal(rec1.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	shows := body["data"].(map[string]any)["shows"].([]any)
	if len(shows) != 1 {
		t.Fatalf("expected 1 published show, got %d", len(shows))
	}

	// Req 2: HIT + pre-gzipped delivery
	req2 := httptest.NewRequest("GET", "/api/v1/bff/ondemand/catalog", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Header().Get("X-Cache") != "BFF-RAM-HIT" {
		t.Fatalf("req2 X-Cache = %q, want BFF-RAM-HIT", rec2.Header().Get("X-Cache"))
	}
	if rec2.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("req2 expected gzip Content-Encoding, got %q", rec2.Header().Get("Content-Encoding"))
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", upstreamHits.Load())
	}
}

func TestActiveEvents_CachesInRAMAndSetsCacheControl(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	}))
	defer upstream.Close()

	cfg := config.FromEnv()
	cfg.GoMeshURL = upstream.URL
	cfg.MeshRestURL = upstream.URL
	srv := NewServer(cfg, upstream.Client())
	h := srv.Handler()

	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest("GET", "/api/v1/bff/redis/get/events:active", nil))
	if rec1.Code != http.StatusOK || rec1.Header().Get("Cache-Control") != cache.EventsCacheControl {
		t.Fatalf("req1 status=%d cc=%q", rec1.Code, rec1.Header().Get("Cache-Control"))
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest("GET", "/api/v1/bff/redis/get/events:active", nil))
	if rec2.Header().Get("X-Cache") != "BFF-RAM-HIT" {
		t.Fatalf("req2 X-Cache = %q, want BFF-RAM-HIT", rec2.Header().Get("X-Cache"))
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 mesh query, got %d", hits.Load())
	}
}

func TestBibleDedupeAndSort(t *testing.T) {
	in := []map[string]any{
		{"verse": 2, "text": "Second"},
		{"verse": 1, "text": "First"},
		{"verse": 1, "text": "First"}, // exact duplicate
		{"verse": 3, "text": "Third"},
	}
	got := dedupeAndSortVerses(in)
	if len(got) != 3 {
		t.Fatalf("expected 3 verses after dedupe, got %d", len(got))
	}
	if verseNum(got[0]["verse"]) != 1 || verseNum(got[2]["verse"]) != 3 {
		t.Fatalf("expected ascending verse order, got %v", got)
	}
}
