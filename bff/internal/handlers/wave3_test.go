package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"salt-bff/internal/auth"
	"salt-bff/internal/config"
	"salt-bff/internal/sessions"
)

func testServiceAccountPEM(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa keygen: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestTVDeviceFlow_EndToEnd(t *testing.T) {
	privPEM := testServiceAccountPEM(t)
	sa, err := auth.ParseServiceAccount("salt-media-app1", "", "firebase-admin@salt-media-app1.iam.gserviceaccount.com", privPEM)
	if err != nil || sa == nil {
		t.Fatalf("parse service account: %v", err)
	}

	store := sessions.NewStore(http.DefaultClient, "", "")
	tv := sessions.NewTVAuth(store, sa, "https://edge.solofx.net")

	// 1. Start session
	started, err := tv.Start(context.Background(), "Living Room TV")
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	secret := started["deviceSecret"].(string)
	userCode := started["userCode"].(string)
	if len(userCode) != 9 || userCode[4] != '-' {
		t.Fatalf("expected ABCD-EFGH userCode, got %q", userCode)
	}

	// 2. Poll while pending
	pending, err := tv.Poll(context.Background(), secret)
	if err != nil || pending["status"] != "pending" {
		t.Fatalf("expected pending, got (%v, %v)", pending, err)
	}

	// 3. Approve as user-1
	if err := tv.Approve(context.Background(), userCode, "uid-1", "u@example.com"); err != nil {
		t.Fatalf("approve failed: %v", err)
	}

	// 4. Different user approving same code must return 409 already_approved
	if err := tv.Approve(context.Background(), userCode, "uid-2", ""); err == nil {
		t.Fatalf("expected conflict error when second user approves code")
	}

	// 5. Poll returns approved + RS256 custom token (3 JWT segments)
	approved, err := tv.Poll(context.Background(), secret)
	if err != nil || approved["status"] != "approved" {
		t.Fatalf("expected approved, got (%v, %v)", approved, err)
	}
	tok, _ := approved["customToken"].(string)
	if len(strings.Split(tok, ".")) != 3 {
		t.Fatalf("expected 3-part RS256 customToken, got %q", tok)
	}
}

func TestTVLoginPageAndRedirect(t *testing.T) {
	cfg := config.FromEnv()
	cfg.FirebaseWebAPIKey = "AIzaTestKey"
	cfg.FirebaseProjectID = "salt-media-app1"
	srv := NewServer(cfg, http.DefaultClient)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/tv-login", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "AIzaTestKey") {
		t.Fatalf("unexpected /tv-login response: status=%d", rec.Code)
	}

	redir := httptest.NewRecorder()
	h.ServeHTTP(redir, httptest.NewRequest("GET", "/tv?code=ABCD1234", nil))
	if redir.Code != http.StatusFound || redir.Header().Get("Location") != "/tv-login?code=ABCD1234" {
		t.Fatalf("unexpected /tv redirect: status=%d loc=%q", redir.Code, redir.Header().Get("Location"))
	}
}

func TestEnforceBroadcastLocks(t *testing.T) {
	current := map[string]any{
		"tv": map[string]any{
			"encoderBitrate": 4000,
			"streamUrl":      "srt://old",
			"locks": map[string]any{
				"encoder": true,
			},
		},
		"radio": map[string]any{
			"extension": "presenter1",
			"locks": map[string]any{
				"radio": true,
			},
		},
	}
	incoming := map[string]any{
		"tv": map[string]any{
			"encoderBitrate": 9999, // locked section -> must be stripped
			"streamUrl":      "srt://new",
			"locks":          map[string]any{"encoder": false}, // locks map -> must be stripped
		},
		"radio": map[string]any{
			"extension": "hacked", // whole radio locked -> must be stripped
		},
	}

	cleaned := enforceBroadcastLocks(current, incoming)
	merged := mergeConfigMap(current, cleaned)

	tv := merged["tv"].(map[string]any)
	if tv["encoderBitrate"] != 4000 {
		t.Fatalf("locked encoderBitrate was overwritten: %v", tv["encoderBitrate"])
	}
	if tv["streamUrl"] != "srt://new" {
		t.Fatalf("unlocked streamUrl should update, got %v", tv["streamUrl"])
	}
	locks := tv["locks"].(map[string]any)
	if locks["encoder"] != true {
		t.Fatalf("locks map was tampered with: %v", locks)
	}

	radio := merged["radio"].(map[string]any)
	if radio["extension"] != "presenter1" {
		t.Fatalf("locked radio section was overwritten: %v", radio)
	}
}

func TestRadioParticipants_AuthAndReplicatedRead(t *testing.T) {
	postgrest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"participants": []map[string]any{
					{"Channel": "PJSIP/presenter1-00000010", "CallerIDNum": "2001", "CallerIDName": "Host", "Muted": "No"},
					{"Channel": "PJSIP/station-00000011", "CallerIDNum": "100", "CallerIDName": "Salt Live", "Muted": "No"},
				},
			},
		})
	}))
	defer postgrest.Close()

	cfg := config.FromEnv()
	cfg.MeshRestURL = postgrest.URL
	cfg.MeshServiceKey = "svc-key"
	cfg.RadioControlKey = "secret-radio-key"
	cfg.AsteriskAMIHost = "" // simulate read replica without AMI
	srv := NewServer(cfg, postgrest.Client())
	h := srv.Handler()

	// Missing radio key -> 403
	forb := httptest.NewRecorder()
	h.ServeHTTP(forb, httptest.NewRequest("GET", "/api/v1/bff/radio/participants", nil))
	if forb.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without x-radio-key, got %d", forb.Code)
	}

	// Valid radio key -> 200 with comrexInRoom=true
	req := httptest.NewRequest("GET", "/api/v1/bff/radio/participants", nil)
	req.Header.Set("x-radio-key", "secret-radio-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["comrexInRoom"] != true {
		t.Fatalf("expected comrexInRoom=true, got %v", resp)
	}
}
