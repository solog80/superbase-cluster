package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrStorageUnavailable = errors.New("session storage unavailable")

type memItem struct {
	val       string
	expiresAt time.Time
}

// Store persists short-lived auth sessions (TV device login & Email OTP) in
// Upstash Redis REST when configured, with an automatic thread-safe in-memory
// TTL fallback for local dev or single-node deployments.
type Store struct {
	httpClient *http.Client
	redisURL   string
	redisToken string

	mu  sync.Mutex
	mem map[string]memItem
}

func NewStore(client *http.Client, redisURL, redisToken string) *Store {
	return &Store{
		httpClient: client,
		redisURL:   strings.TrimRight(strings.TrimSpace(redisURL), "/"),
		redisToken: strings.TrimSpace(redisToken),
		mem:        make(map[string]memItem),
	}
}

func (s *Store) UsesRedis() bool {
	return s.redisURL != "" && s.redisToken != ""
}

func (s *Store) Get(ctx context.Context, key string) (string, bool, error) {
	if !s.UsesRedis() {
		s.mu.Lock()
		defer s.mu.Unlock()
		item, ok := s.mem[key]
		if !ok {
			return "", false, nil
		}
		if time.Now().After(item.expiresAt) {
			delete(s.mem, key)
			return "", false, nil
		}
		return item.val, true, nil
	}

	respMap, err := s.redis(ctx, "get", key, nil, "")
	if err != nil {
		return "", false, err
	}
	if str, ok := respMap["result"].(string); ok {
		return str, true, nil
	}
	return "", false, nil
}

func (s *Store) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = time.Second
	}
	if !s.UsesRedis() {
		now := time.Now()
		s.mu.Lock()
		for k, v := range s.mem {
			if now.After(v.expiresAt) {
				delete(s.mem, k)
			}
		}
		s.mem[key] = memItem{val: value, expiresAt: now.Add(ttl)}
		s.mu.Unlock()
		return nil
	}

	secs := int(ttl.Seconds())
	if secs < 1 {
		secs = 1
	}
	_, err := s.redis(ctx, "set", key, url.Values{"ex": {strconv.Itoa(secs)}}, value)
	return err
}

func (s *Store) Delete(ctx context.Context, key string) {
	s.mu.Lock()
	delete(s.mem, key)
	s.mu.Unlock()

	if !s.UsesRedis() {
		return
	}
	_, _ = s.redis(ctx, "del", key, nil, "")
}

func (s *Store) redis(ctx context.Context, cmd, key string, query url.Values, body string) (map[string]any, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	u, err := url.Parse(s.redisURL + "/" + cmd + "/" + url.PathEscape(key))
	if err != nil {
		return nil, ErrStorageUnavailable
	}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}

	method := http.MethodGet
	var bodyReader *strings.Reader
	if cmd == "set" {
		method = http.MethodPost
		bodyReader = strings.NewReader(body)
	}

	var req *http.Request
	if bodyReader != nil {
		req, err = http.NewRequestWithContext(reqCtx, method, u.String(), bodyReader)
	} else {
		req, err = http.NewRequestWithContext(reqCtx, method, u.String(), nil)
	}
	if err != nil {
		return nil, ErrStorageUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+s.redisToken)
	req.Header.Set("Accept", "application/json")
	if cmd == "set" {
		req.Header.Set("Content-Type", "text/plain")
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, ErrStorageUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: status %d", ErrStorageUnavailable, resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return map[string]any{}, nil
	}
	return decoded, nil
}
