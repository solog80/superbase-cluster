package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"salt-bff/internal/cache"
)

var defaultNewsPurgeURLs = []string{
	"https://edge.solofx.net/api/v1/bff/news/articles?limit=5&offset=0",
	"https://edge.solofx.net/api/v1/bff/news/articles?limit=10&offset=0",
	"https://edge.solofx.net/api/v1/bff/news/articles?limit=20&offset=0",
	"https://edge.solofx.net/api/v1/bff/news/menu",
}

func (s *Server) handleNewsArticles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := q.Get("limit")
	if limit == "" {
		limit = "5"
	}
	offset := q.Get("offset")
	if offset == "" {
		offset = "0"
	}
	category := q.Get("category")
	search := q.Get("search")
	cacheKey := fmt.Sprintf("articles:%s:%s:%s:%s", limit, offset, category, search)

	query := url.Values{
		"limit":  {limit},
		"offset": {offset},
		"state":  {"1"},
	}
	if category != "" {
		query.Set("category", category)
	}
	if search != "" {
		query.Set("search", search)
	}

	if entry, fresh := s.newsCache.Get(cacheKey); entry != nil {
		if !fresh {
			go func() {
				_, _ = s.newsCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
					p, _, err := s.fetchNewsEndpoint(context.Background(), "getNewsArticles", query)
					return p, err
				})
			}()
		}
		tag := "BFF-RAM-STALE"
		if fresh {
			tag = "BFF-RAM-HIT"
		}
		entry.WriteJSON(w, r, http.StatusOK, tag)
		return
	}

	var cacheTag string
	entry, err := s.newsCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
		p, tag, err := s.fetchNewsEndpoint(r.Context(), "getNewsArticles", query)
		cacheTag = tag
		return p, err
	})
	if err != nil || entry == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to fetch news articles"})
		return
	}
	if cacheTag == "" {
		cacheTag = "BFF-RAM-MISS"
	}
	entry.WriteJSON(w, r, http.StatusOK, cacheTag)
}

func (s *Server) handleNewsArticle(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Article id is required"})
		return
	}
	cacheKey := "article:" + id
	query := url.Values{"id": {id}}

	if entry, fresh := s.newsCache.Get(cacheKey); entry != nil {
		if !fresh {
			go func() {
				_, _ = s.newsCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
					p, _, err := s.fetchNewsEndpoint(context.Background(), "getNewsArticle", query)
					return p, err
				})
			}()
		}
		tag := "BFF-RAM-STALE"
		if fresh {
			tag = "BFF-RAM-HIT"
		}
		entry.WriteJSON(w, r, http.StatusOK, tag)
		return
	}

	var cacheTag string
	entry, err := s.newsCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
		p, tag, err := s.fetchNewsEndpoint(r.Context(), "getNewsArticle", query)
		cacheTag = tag
		return p, err
	})
	if err != nil || entry == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Article not found"})
		return
	}
	if cacheTag == "" {
		cacheTag = "BFF-RAM-MISS"
	}
	entry.WriteJSON(w, r, http.StatusOK, cacheTag)
}

func (s *Server) fetchNewsEndpoint(ctx context.Context, fnName string, query url.Values) (*cache.EncodedPayload, string, error) {
	bases := []struct {
		url string
		tag string
	}{
		{url: s.cfg.GoAPIURL, tag: "BFF-RAM-MISS"},
	}
	if s.cfg.GoAPIURL != edgeGoAPIBase {
		bases = append(bases, struct {
			url string
			tag string
		}{url: edgeGoAPIBase, tag: "BFF-RAM-MISS-EDGE"})
	}

	var lastErr error
	for _, b := range bases {
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		u, err := url.Parse(b.url + "/" + fnName)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		u.RawQuery = query.Encode()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		req.Header.Set("apikey", defaultAnonKey)
		req.Header.Set("Authorization", "Bearer "+defaultAnonKey)
		req.Header.Set("Accept", "application/json")

		resp, err := s.http.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusOK && len(body) > 0 {
			return cache.NewEncodedPayload(body, nil), b.tag, nil
		}
		lastErr = fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil, "", lastErr
}

func (s *Server) handleNewsMenu(w http.ResponseWriter, r *http.Request) {
	const cacheKey = "news_menu_dynamic"

	if entry, fresh := s.newsCache.Get(cacheKey); entry != nil {
		if !fresh {
			go func() {
				_, _ = s.newsCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
					return s.fetchNewsMenu(context.Background())
				})
			}()
		}
		tag := "BFF-RAM-STALE"
		if fresh {
			tag = "BFF-RAM-HIT"
		}
		entry.WriteJSON(w, r, http.StatusOK, tag)
		return
	}

	entry, err := s.newsCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
		return s.fetchNewsMenu(r.Context())
	})
	if err == nil && entry != nil {
		entry.WriteJSON(w, r, http.StatusOK, "BFF-RAM-MISS")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"source":  "bff-fallback",
		"data": []map[string]any{
			{
				"id":   "13",
				"type": "menu-items",
				"attributes": map[string]any{
					"title":     "Local News",
					"alias":     "local",
					"link":      "index.php?option=com_content&view=category&id=13",
					"level":     1,
					"published": 1,
					"parent_id": 0,
				},
			},
		},
	})
}

func (s *Server) fetchNewsMenu(ctx context.Context) (*cache.EncodedPayload, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://saltmedia.ug/api/index.php/v1/content/categories", nil)
	if err != nil {
		return nil, err
	}
	joomlaAuth := base64.StdEncoding.EncodeToString([]byte("saltapi:Vv!qT9xL#m2Kp8zW"))
	req.Header.Set("Authorization", "Basic "+joomlaAuth)
	req.Header.Set("Accept", "application/vnd.api+json")

	resp, err := s.http.Do(req)
	if err != nil {
		log.Printf("[BFF News Menu] Joomla categories error: %v", err)
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("joomla status %d", resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}
	rawCats, _ := decoded["data"].([]any)
	menuItems := make([]map[string]any, 0, len(rawCats))
	for _, item := range rawCats {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := fmt.Sprintf("%v", m["id"])
		attrs, _ := m["attributes"].(map[string]any)
		if attrs == nil {
			continue
		}
		pub := false
		switch p := attrs["published"].(type) {
		case float64:
			pub = p == 1
		case bool:
			pub = p
		}
		if !pub {
			continue
		}

		level := 1
		switch lv := attrs["level"].(type) {
		case float64:
			level = int(lv)
		case string:
			if n, err := strconv.Atoi(lv); err == nil {
				level = n
			}
		}

		parentID := 0
		parentStr := fmt.Sprintf("%v", attrs["parent_id"])
		if parentStr != "" && parentStr != "1" && parentStr != "<nil>" {
			if n, err := strconv.Atoi(parentStr); err == nil {
				parentID = n
			}
		}

		menuItems = append(menuItems, map[string]any{
			"id":   id,
			"type": "menu-items",
			"attributes": map[string]any{
				"title":     stringField(attrs, "title"),
				"alias":     stringField(attrs, "alias"),
				"link":      "index.php?option=com_content&view=category&id=" + id,
				"level":     level,
				"published": 1,
				"parent_id": parentID,
			},
		})
	}
	if len(menuItems) == 0 {
		return nil, errors.New("no published joomla categories")
	}

	raw, err := json.Marshal(map[string]any{
		"success": true,
		"source":  "bff-joomla-live",
		"data":    menuItems,
	})
	if err != nil {
		return nil, err
	}
	return cache.NewEncodedPayload(raw, nil), nil
}

func (s *Server) handleNewsPurge(w http.ResponseWriter, r *http.Request) {
	s.newsCache.Clear()
	urls := append(
		append([]string(nil), defaultNewsPurgeURLs...),
		s.purger.RememberedContaining("api/v1/bff/news/")...,
	)
	s.purger.PurgeURLs(r.Context(), urls)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"message":   "BFF News RAM cache purged successfully",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}
