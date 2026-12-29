package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"salt-bff/internal/config"
)

func TestChat_NeverCachedAndCallsPostgRESTEveryTime(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/chat_messages" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "1", "room_id": "salt_tv_one", "message_content": "Hello"},
		})
	}))
	defer upstream.Close()

	cfg := config.FromEnv()
	cfg.GoMeshURL = upstream.URL
	srv := NewServer(cfg, upstream.Client())
	h := srv.Handler()

	for i := range 2 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/bff/chat?roomId=salt_tv_one&limit=5", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d status=%d", i, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "" {
			t.Fatalf("chat must not set Cache-Control, got %q", cc)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 live PostgREST queries for uncached chat, got %d", hits.Load())
	}
}

func TestPaymentBridge_InjectsServiceKeyAndClientIP(t *testing.T) {
	var gotPath, gotAPIKey, gotAuth, gotClientIP string
	goMesh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("apikey")
		gotAuth = r.Header.Get("Authorization")
		gotClientIP = r.Header.Get("X-Client-IP")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"OK","reference":"ref_123"}`))
	}))
	defer goMesh.Close()

	cfg := config.FromEnv()
	cfg.GoAPIURL = goMesh.URL
	cfg.MeshServiceKey = "super-secret-service-key"
	srv := NewServer(cfg, goMesh.Client())
	h := srv.Handler()

	req := httptest.NewRequest("POST", "/api/v1/bff/payments/yo/initiate", bytes.NewBufferString(`{"amount":5000}`))
	req.Header.Set("CF-Connecting-IP", "41.210.1.2")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/initiateYoDeposit" {
		t.Fatalf("path = %q, want /initiateYoDeposit", gotPath)
	}
	if gotAPIKey != "super-secret-service-key" || gotAuth != "Bearer super-secret-service-key" {
		t.Fatalf("service key not injected properly: apikey=%q auth=%q", gotAPIKey, gotAuth)
	}
	if gotClientIP != "41.210.1.2" {
		t.Fatalf("X-Client-IP = %q, want 41.210.1.2", gotClientIP)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
}

func TestWhepProxy_StreamsAndRemapsHeaders(t *testing.T) {
	mediamtx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/studio/whep" {
			http.NotFound(w, r)
			return
		}
		w.Header().Add("Link", `<stun:stun1.example:3478>; rel="ice-server",<turn:turn.example:3478>; rel="ice-server"`)
		w.Header().Set("Location", "/studio/whep/session-42")
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("v=0\r\n"))
	}))
	defer mediamtx.Close()

	cfg := config.FromEnv()
	cfg.MediaMTXWhepOrigin = mediamtx.URL
	srv := NewServer(cfg, mediamtx.Client())
	h := srv.Handler()

	// Path traversal must be rejected.
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest("POST", "/api/v1/bff/whep/..%2Fsecret", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("traversal status = %d, want 400", badRec.Code)
	}

	// Valid WHEP POST.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/bff/whep/studio/whep", strings.NewReader("v=0\r\n")))
	if rec.Code != http.StatusCreated {
		t.Fatalf("whep status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/bff/whep/studio/whep/session-42" {
		t.Fatalf("Location = %q, want remapped BFF prefix", loc)
	}
	if link := rec.Header().Get("Link"); !strings.Contains(link, `, <turn:`) {
		t.Fatalf("Link header missing normalized comma-space: %q", link)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("missing WHEP CORS header")
	}
}

func TestSFXSignAndStreamsFallback(t *testing.T) {
	cfg := config.FromEnv()
	cfg.SFXSignKey = "sfx-test-key"
	cfg.GoMeshURL = "http://127.0.0.1:1" // force fallback
	srv := NewServer(cfg, http.DefaultClient)
	h := srv.Handler()

	// SFX sign
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/bff/sfx/sign", strings.NewReader(`{"path":"/hls/demo/master.m3u8","expiry":600}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("sfx sign status=%d", rec.Code)
	}
	var signResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &signResp); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if signResp["success"] != true || !strings.HasPrefix(signResp["signedUrl"].(string), "/hls/demo/master.m3u8?st=") {
		t.Fatalf("unexpected sfx sign response: %v", signResp)
	}

	// Stream fallback for channel 2
	sRec := httptest.NewRecorder()
	h.ServeHTTP(sRec, httptest.NewRequest("GET", "/api/v1/bff/streams/salt_tv_2", nil))
	if sRec.Code != http.StatusOK {
		t.Fatalf("stream status=%d", sRec.Code)
	}
	var streamResp map[string]any
	_ = json.Unmarshal(sRec.Body.Bytes(), &streamResp)
	if streamResp["streamUrl"] != "https://stream.salttelevision.com/tv2/live/abr.m3u8" {
		t.Fatalf("unexpected channel 2 fallback streamUrl: %v", streamResp["streamUrl"])
	}
}

func TestReturnFeedStatus_RequiresAuth(t *testing.T) {
	cfg := config.FromEnv()
	srv := NewServer(cfg, http.DefaultClient)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/bff/return-feed/status?url=https://edge.solofx.net/api/v1/bff/whep/studio", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", rec.Code)
	}
}
