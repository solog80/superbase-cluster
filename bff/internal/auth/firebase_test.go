package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func generateTestCert(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa keygen: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-firebase"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return priv, string(pemBytes)
}

func signTestJWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	claimsJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestFirebaseVerifier_LocalRS256(t *testing.T) {
	priv, certPEM := generateTestCert(t)
	certSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-1": certPEM})
	}))
	defer certSrv.Close()

	v := NewFirebaseVerifier("salt-media-app1", "", certSrv.Client())
	v.certsURL = certSrv.URL

	now := time.Now().Unix()
	validTok := signTestJWT(t, priv, "kid-1", map[string]any{
		"iss": "https://securetoken.google.com/salt-media-app1",
		"aud": "salt-media-app1",
		"sub": "user-123",
		"iat": now - 10,
		"exp": now + 3600,
	})

	uid, err := v.VerifyToken(context.Background(), validTok)
	if err != nil || uid != "user-123" {
		t.Fatalf("expected user-123, got (%q, %v)", uid, err)
	}

	// Expired token must fail.
	expiredTok := signTestJWT(t, priv, "kid-1", map[string]any{
		"iss": "https://securetoken.google.com/salt-media-app1",
		"aud": "salt-media-app1",
		"sub": "user-123",
		"iat": now - 7200,
		"exp": now - 60,
	})
	if _, err := v.VerifyToken(context.Background(), expiredTok); err == nil {
		t.Fatalf("expected expired token to fail")
	}

	// Wrong audience must fail.
	wrongAudTok := signTestJWT(t, priv, "kid-1", map[string]any{
		"iss": "https://securetoken.google.com/salt-media-app1",
		"aud": "other-project",
		"sub": "user-123",
		"iat": now - 10,
		"exp": now + 3600,
	})
	if _, err := v.VerifyToken(context.Background(), wrongAudTok); err == nil {
		t.Fatalf("expected wrong aud token to fail")
	}

	// Tampered signature must fail.
	if _, err := v.VerifyToken(context.Background(), validTok+"x"); err == nil {
		t.Fatalf("expected tampered token to fail")
	}
}

func TestSignSFX(t *testing.T) {
	now := time.Unix(1700000000, 0)
	signedURL, sig, exp := SignSFX("test-secret", "/hls/v1/master.m3u8", 3600, now)
	if exp != 1700003600 {
		t.Fatalf("exp = %d, want 1700003600", exp)
	}
	if len(sig) != 64 {
		t.Fatalf("expected 64-char hex sha256 signature, got %d chars", len(sig))
	}
	wantURL := "/hls/v1/master.m3u8?st=" + sig + "&exp=1700003600"
	if signedURL != wantURL {
		t.Fatalf("signedURL = %q, want %q", signedURL, wantURL)
	}
}
