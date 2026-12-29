package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SignSFX computes the expiring HMAC-SHA256 media signature matching Dart's
// /api/v1/bff/sfx/sign contract: HMAC-SHA256(secret, "<path>:<expiresAt>").
func SignSFX(secret, path string, expirySeconds int64, now time.Time) (signedURL, signature string, expiresAt int64) {
	if expirySeconds <= 0 {
		expirySeconds = 3600
	}
	expiresAt = now.Unix() + expirySeconds
	payload := fmt.Sprintf("%s:%d", path, expiresAt)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	signature = hex.EncodeToString(mac.Sum(nil))
	signedURL = fmt.Sprintf("%s?st=%s&exp=%d", path, signature, expiresAt)
	return signedURL, signature, expiresAt
}

// InternalHandshakeMiddleware mirrors Dart's HmacSecurityHandshake middleware,
// attaching X-Internal-Signature, X-Internal-Timestamp, and X-User-ID onto the
// incoming request headers for downstream internal handlers (e.g. /streams/{id}).
func InternalHandshakeMiddleware(sharedSecret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID := extractUserID(r.Header.Get("Authorization"))
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			// Match Dart shelf request.url.path (no leading slash).
			cleanPath := strings.TrimPrefix(r.URL.Path, "/")
			payload := fmt.Sprintf("%s:%s:%s:%s", r.Method, cleanPath, ts, userID)

			mac := hmac.New(sha256.New, []byte(sharedSecret))
			_, _ = mac.Write([]byte(payload))
			sig := hex.EncodeToString(mac.Sum(nil))

			r.Header.Set("X-Internal-Signature", sig)
			r.Header.Set("X-Internal-Timestamp", ts)
			r.Header.Set("X-User-ID", userID)
			next.ServeHTTP(w, r)
		})
	}
}

func extractUserID(authHeader string) string {
	if strings.HasPrefix(authHeader, "Bearer ") {
		tok := strings.TrimSpace(authHeader[7:])
		if tok != "" {
			return "uid_" + tok
		}
	}
	return "anonymous_user"
}
