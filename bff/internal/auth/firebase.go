package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultGoogleCertsURL = "https://www.googleapis.com/robot/v1/metadata/x509/securetoken@system.gserviceaccount.com"

var maxAgeRe = regexp.MustCompile(`max-age=(\d+)`)

// FirebaseVerifier validates Firebase ID tokens locally using Google's cached
// X.509 public keys (<0.1 ms, zero outbound network per request) with an
// optional fallback to Identity Toolkit lookup.
type FirebaseVerifier struct {
	projectID   string
	webAPIKey   string
	certsURL    string
	httpClient  *http.Client
	nowFunc     func() time.Time

	certMu        sync.RWMutex
	certs         map[string]*rsa.PublicKey
	certsExpireAt time.Time

	fallbackMu    sync.Mutex
	fallbackCache map[string]cachedUID
}

type cachedUID struct {
	uid       string
	expiresAt time.Time
}

func NewFirebaseVerifier(projectID, webAPIKey string, client *http.Client) *FirebaseVerifier {
	return &FirebaseVerifier{
		projectID:     strings.TrimSpace(projectID),
		webAPIKey:     strings.TrimSpace(webAPIKey),
		certsURL:      defaultGoogleCertsURL,
		httpClient:    client,
		nowFunc:       time.Now,
		fallbackCache: make(map[string]cachedUID),
	}
}

// VerifyRequest extracts the Bearer token from Authorization and returns uid.
func (v *FirebaseVerifier) VerifyRequest(r *http.Request) (string, error) {
	hdr := r.Header.Get("Authorization")
	if len(hdr) < 7 || !strings.EqualFold(hdr[:7], "bearer ") {
		return "", errors.New("missing bearer token")
	}
	token := strings.TrimSpace(hdr[7:])
	if token == "" {
		return "", errors.New("empty bearer token")
	}
	return v.VerifyToken(r.Context(), token)
}

// VerifyToken verifies a Firebase ID token locally first, falling back to
// Identity Toolkit only if local cert fetch fails.
func (v *FirebaseVerifier) VerifyToken(ctx context.Context, token string) (string, error) {
	uid, localErr := v.verifyLocally(ctx, token)
	if localErr == nil && uid != "" {
		return uid, nil
	}

	// Only fall back to Identity Toolkit when certs couldn't be fetched (e.g.
	// transient network error), NOT when a token failed cryptographic/claim checks.
	if errors.Is(localErr, errCertFetchFailed) && v.webAPIKey != "" {
		return v.verifyWithIdentityToolkit(ctx, token)
	}
	return "", localErr
}

var errCertFetchFailed = errors.New("failed to fetch Google x509 certs")

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type jwtClaims struct {
	Iss string `json:"iss"`
	Aud string `json:"aud"`
	Sub string `json:"sub"`
	Exp int64  `json:"exp"`
	Iat int64  `json:"iat"`
}

func (v *FirebaseVerifier) verifyLocally(ctx context.Context, token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("malformed jwt")
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("invalid jwt header: %w", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return "", fmt.Errorf("invalid jwt header json: %w", err)
	}
	if hdr.Alg != "RS256" || hdr.Kid == "" {
		return "", errors.New("unsupported jwt alg or missing kid")
	}

	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("invalid jwt claims: %w", err)
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimBytes, &claims); err != nil {
		return "", fmt.Errorf("invalid jwt claims json: %w", err)
	}

	now := v.nowFunc().Unix()
	if claims.Sub == "" {
		return "", errors.New("missing sub")
	}
	if claims.Aud != v.projectID {
		return "", errors.New("invalid aud")
	}
	if claims.Iss != "https://securetoken.google.com/"+v.projectID {
		return "", errors.New("invalid iss")
	}
	if claims.Exp <= now {
		return "", errors.New("token expired")
	}
	if claims.Iat > now+300 {
		return "", errors.New("token issued in future")
	}

	pubKey, err := v.publicKeyForKid(ctx, hdr.Kid)
	if err != nil {
		return "", err
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("invalid jwt signature encoding: %w", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		return "", errors.New("invalid jwt signature")
	}

	return claims.Sub, nil
}

func (v *FirebaseVerifier) publicKeyForKid(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	now := v.nowFunc()
	v.certMu.RLock()
	if len(v.certs) > 0 && now.Before(v.certsExpireAt) {
		if k, ok := v.certs[kid]; ok {
			v.certMu.RUnlock()
			return k, nil
		}
	}
	v.certMu.RUnlock()

	if err := v.refreshCerts(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", errCertFetchFailed, err)
	}

	v.certMu.RLock()
	k := v.certs[kid]
	v.certMu.RUnlock()
	if k == nil {
		return nil, errors.New("unknown jwt kid")
	}
	return k, nil
}

func (v *FirebaseVerifier) refreshCerts(ctx context.Context) error {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, v.certsURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("certs endpoint returned %d", resp.StatusCode)
	}

	var rawMap map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&rawMap); err != nil {
		return err
	}
	parsed := make(map[string]*rsa.PublicKey, len(rawMap))
	for kid, pemStr := range rawMap {
		block, _ := pem.Decode([]byte(pemStr))
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if pub, ok := cert.PublicKey.(*rsa.PublicKey); ok {
			parsed[kid] = pub
		}
	}
	if len(parsed) == 0 {
		return errors.New("no valid RSA certificates parsed")
	}

	ttl := 1 * time.Hour
	if cc := resp.Header.Get("Cache-Control"); cc != "" {
		if m := maxAgeRe.FindStringSubmatch(cc); len(m) == 2 {
			if secs, err := strconv.Atoi(m[1]); err == nil && secs > 0 {
				ttl = time.Duration(secs) * time.Second
			}
		}
	}

	v.certMu.Lock()
	v.certs = parsed
	v.certsExpireAt = v.nowFunc().Add(ttl)
	v.certMu.Unlock()
	return nil
}

func (v *FirebaseVerifier) verifyWithIdentityToolkit(ctx context.Context, token string) (string, error) {
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])

	now := v.nowFunc()
	v.fallbackMu.Lock()
	if entry, ok := v.fallbackCache[hash]; ok && now.Before(entry.expiresAt) {
		v.fallbackMu.Unlock()
		return entry.uid, nil
	}
	v.fallbackMu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"idToken": token})
	endpoint := "https://identitytoolkit.googleapis.com/v1/accounts:lookup?key=" + v.webAPIKey
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("identitytoolkit status %d", resp.StatusCode)
	}

	var decoded struct {
		Users []struct {
			LocalID string `json:"localId"`
		} `json:"users"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return "", err
	}
	if len(decoded.Users) == 0 || decoded.Users[0].LocalID == "" {
		return "", errors.New("no user in identitytoolkit response")
	}

	uid := decoded.Users[0].LocalID
	v.fallbackMu.Lock()
	if len(v.fallbackCache) >= 1000 {
		for k, e := range v.fallbackCache {
			if now.After(e.expiresAt) {
				delete(v.fallbackCache, k)
			}
		}
		if len(v.fallbackCache) >= 1000 {
			for k := range v.fallbackCache {
				delete(v.fallbackCache, k)
				break
			}
		}
	}
	v.fallbackCache[hash] = cachedUID{uid: uid, expiresAt: now.Add(5 * time.Minute)}
	v.fallbackMu.Unlock()
	return uid, nil
}

// LookupAccounts fetches displayName / photoUrl metadata by Firebase UIDs
// (used by Wave 3 /api/v1/bff/radio/presenters).
func (v *FirebaseVerifier) LookupAccounts(ctx context.Context, uids []string) map[string]map[string]any {
	out := make(map[string]map[string]any)
	if v.webAPIKey == "" || len(uids) == 0 {
		return out
	}
	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"localId": uids})
	endpoint := "https://identitytoolkit.googleapis.com/v1/accounts:lookup?key=" + v.webAPIKey
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return out
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out
	}
	var decoded struct {
		Users []map[string]any `json:"users"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return out
	}
	for _, u := range decoded.Users {
		if id, ok := u["localId"].(string); ok && id != "" {
			out[id] = u
		}
	}
	return out
}
