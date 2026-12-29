package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	firebaseCustomTokenAud = "https://identitytoolkit.googleapis.com/google.identity.identitytoolkit.v1.IdentityToolkit"
	defaultGoogleTokenURI  = "https://oauth2.googleapis.com/token"
)

// ServiceAccount holds Firebase Admin service-account credentials for RS256
// custom token minting and Google OAuth2 server-to-server access tokens.
type ServiceAccount struct {
	ProjectID   string
	ClientEmail string
	TokenURI    string
	privateKey  *rsa.PrivateKey

	tokMu      sync.Mutex
	oauthToken string
	oauthExp   time.Time
}

// ParseServiceAccount loads credentials from either FIREBASE_SERVICE_ACCOUNT_JSON
// or FIREBASE_SERVICE_ACCOUNT_EMAIL + FIREBASE_SERVICE_ACCOUNT_PRIVATE_KEY.
// Returns nil (not configured) if credentials are absent.
func ParseServiceAccount(projectID, rawJSON, email, rawPrivateKey string) (*ServiceAccount, error) {
	sa := &ServiceAccount{
		ProjectID:   strings.TrimSpace(projectID),
		ClientEmail: strings.TrimSpace(email),
		TokenURI:    defaultGoogleTokenURI,
	}
	if sa.ProjectID == "" {
		sa.ProjectID = "salt-media-app1"
	}

	privStr := strings.TrimSpace(rawPrivateKey)
	if j := strings.TrimSpace(rawJSON); j != "" {
		var blob struct {
			ProjectID   string `json:"project_id"`
			ClientEmail string `json:"client_email"`
			PrivateKey  string `json:"private_key"`
			TokenURI    string `json:"token_uri"`
		}
		if err := json.Unmarshal([]byte(j), &blob); err == nil {
			if blob.ProjectID != "" {
				sa.ProjectID = blob.ProjectID
			}
			if blob.ClientEmail != "" {
				sa.ClientEmail = blob.ClientEmail
			}
			if blob.PrivateKey != "" {
				privStr = blob.PrivateKey
			}
			if strings.TrimSpace(blob.TokenURI) != "" {
				sa.TokenURI = strings.TrimSpace(blob.TokenURI)
			}
		}
	}

	if sa.ClientEmail == "" || privStr == "" {
		return nil, nil
	}

	privStr = strings.ReplaceAll(privStr, `\n`, "\n")
	key, err := parseRSAPrivateKeyPEM(privStr)
	if err != nil {
		return nil, fmt.Errorf("parse firebase service account private key: %w", err)
	}
	sa.privateKey = key
	return sa, nil
}

func parseRSAPrivateKeyPEM(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rsaKey, ok := k.(*rsa.PrivateKey); ok {
			return rsaKey, nil
		}
		return nil, errors.New("PKCS8 key is not RSA")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("unsupported RSA private key format")
}

// SignRS256 signs an arbitrary JWT claims map with the service account RSA key.
func (sa *ServiceAccount) SignRS256(claims map[string]any) (string, error) {
	if sa == nil || sa.privateKey == nil {
		return "", errors.New("service account not configured")
	}
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(claimBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, sa.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// MintCustomToken creates a 1-hour Firebase custom auth token for uid.
func (sa *ServiceAccount) MintCustomToken(uid string) (string, error) {
	if sa == nil || sa.privateKey == nil {
		return "", errors.New("service account not configured")
	}
	now := time.Now().Unix()
	return sa.SignRS256(map[string]any{
		"iss": sa.ClientEmail,
		"sub": sa.ClientEmail,
		"aud": firebaseCustomTokenAud,
		"iat": now,
		"exp": now + 3600,
		"uid": uid,
	})
}

// GoogleAccessToken fetches (and caches for ~50 min) a Google Cloud OAuth2
// access token for Firebase Admin REST API calls (e.g. email -> UID lookup).
func (sa *ServiceAccount) GoogleAccessToken(ctx context.Context, client *http.Client) (string, error) {
	if sa == nil || sa.privateKey == nil {
		return "", errors.New("service account not configured")
	}

	now := time.Now()
	sa.tokMu.Lock()
	if sa.oauthToken != "" && now.Before(sa.oauthExp) {
		tok := sa.oauthToken
		sa.tokMu.Unlock()
		return tok, nil
	}
	sa.tokMu.Unlock()

	iat := now.Unix()
	assertion, err := sa.SignRS256(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": "https://www.googleapis.com/auth/cloud-platform",
		"aud":   sa.TokenURI,
		"iat":   iat,
		"exp":   iat + 3600,
	})
	if err != nil {
		return "", err
	}

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, sa.TokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("google token endpoint returned %d", resp.StatusCode)
	}

	var decoded struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return "", err
	}
	if decoded.AccessToken == "" {
		return "", errors.New("empty access_token in google oauth response")
	}

	ttl := 50 * time.Minute
	if decoded.ExpiresIn > 120 {
		ttl = time.Duration(decoded.ExpiresIn-120) * time.Second
	}
	sa.tokMu.Lock()
	sa.oauthToken = decoded.AccessToken
	sa.oauthExp = time.Now().Add(ttl)
	sa.tokMu.Unlock()
	return decoded.AccessToken, nil
}
