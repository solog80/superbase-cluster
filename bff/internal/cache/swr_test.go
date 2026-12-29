package cache

import (
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingleflight_CollapsesConcurrentCalls(t *testing.T) {
	var g Singleflight[int]
	var runs atomic.Int32

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			val, err := g.Do("k", func() (int, error) {
				runs.Add(1)
				time.Sleep(25 * time.Millisecond)
				return 42, nil
			})
			if err != nil || val != 42 {
				t.Errorf("got (%d, %v), want (42, nil)", val, err)
			}
		}()
	}
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("expected singleflight to run fn once, ran %d times", got)
	}
}

func TestBoundedCache_EvictsOldestAtCapacity(t *testing.T) {
	c := NewBoundedCache(2, time.Hour)
	c.Put("a", NewEncodedPayload([]byte(`"a"`), nil))
	c.Put("b", NewEncodedPayload([]byte(`"b"`), nil))
	c.Put("c", NewEncodedPayload([]byte(`"c"`), nil))

	if entry, _ := c.Get("a"); entry != nil {
		t.Fatalf("expected oldest key 'a' to be evicted")
	}
	if entry, fresh := c.Get("b"); entry == nil || !fresh {
		t.Fatalf("expected 'b' to remain cached and fresh")
	}
	if entry, fresh := c.Get("c"); entry == nil || !fresh {
		t.Fatalf("expected 'c' to remain cached and fresh")
	}
}

func TestPurger_LegacyCooldownPerIP(t *testing.T) {
	p := NewPurger(nil, "", "", "https://edge.solofx.net")
	req := httptest.NewRequest("POST", "/api/v1/bff/ondemand/purge-cache", nil)
	req.Header.Set("CF-Connecting-IP", "1.2.3.4")

	if !p.AllowLegacyCatalogPurge(req) {
		t.Fatalf("expected first purge from IP to be allowed")
	}
	if p.AllowLegacyCatalogPurge(req) {
		t.Fatalf("expected immediate second purge from same IP to be rate-limited")
	}

	req2 := httptest.NewRequest("POST", "/api/v1/bff/ondemand/purge-cache", nil)
	req2.Header.Set("CF-Connecting-IP", "5.6.7.8")
	if !p.AllowLegacyCatalogPurge(req2) {
		t.Fatalf("expected first purge from different IP to be allowed")
	}
}
