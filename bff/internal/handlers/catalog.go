package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"salt-bff/internal/cache"
)

const firebaseCatalogURL = "https://europe-west1-streaming-platform-f0d81.cloudfunctions.net/getPublicOnDemandData"

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if entry, fresh := s.catalogCache.Peek(); entry != nil {
		if !fresh {
			go func() {
				_, _ = s.revalidateCatalog(context.Background())
			}()
		}
		tag := "BFF-RAM-STALE"
		if fresh {
			tag = "BFF-RAM-HIT"
		}
		entry.WriteJSON(w, r, http.StatusOK, tag)
		return
	}

	entry, err := s.revalidateCatalog(r.Context())
	if err != nil || entry == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "Failed to fetch catalog across all providers (Supabase Mesh -> Redis -> Firebase)",
		})
		return
	}
	entry.WriteJSON(w, r, http.StatusOK, "BFF-RAM-MISS")
}

func (s *Server) revalidateCatalog(ctx context.Context) (*cache.EncodedPayload, error) {
	return s.catalogCache.Revalidate(func() (*cache.EncodedPayload, error) {
		// 1. PRIMARY: Self-Hosted Supabase PostgREST RPC get_on_demand_catalog
		if p, err := s.fetchCatalogFromSupabase(ctx); err == nil {
			log.Printf("[BFF Catalog] revalidated from Supabase Mesh")
			return p, nil
		} else {
			log.Printf("[BFF Catalog] Supabase Mesh error: %v", err)
		}

		// 2. SECONDARY: Upstash Redis key 'ondemand:published'
		if s.cfg.UpstashRedisToken != "" {
			if p, err := s.fetchCatalogFromUpstash(ctx); err == nil {
				log.Printf("[BFF Catalog] revalidated from Upstash Redis")
				return p, nil
			} else {
				log.Printf("[BFF Catalog] Upstash Redis error: %v", err)
			}
		}

		// 3. TERTIARY: Firebase Cloud Function getPublicOnDemandData
		if p, err := s.fetchCatalogFromFirebase(ctx); err == nil {
			log.Printf("[BFF Catalog] revalidated from Firebase")
			return p, nil
		} else {
			log.Printf("[BFF Catalog] Firebase error: %v", err)
		}

		return nil, errors.New("all catalog upstreams failed")
	})
}

func (s *Server) fetchCatalogFromSupabase(ctx context.Context) (*cache.EncodedPayload, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.SupabaseRPCURL("get_on_demand_catalog"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}

	var rawShows []any
	if data, ok := decoded["data"].(map[string]any); ok {
		rawShows, _ = data["shows"].([]any)
	}
	if len(rawShows) == 0 {
		rawShows, _ = decoded["shows"].([]any)
	}
	return buildCatalogPayload("bff-supabase-mesh", rawShows)
}

func (s *Server) fetchCatalogFromUpstash(ctx context.Context) (*cache.EncodedPayload, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.UpstashRedisURL+"/get/ondemand:published", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.UpstashRedisToken)
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}
	rawVal := decoded["result"]
	if rawVal == nil {
		return nil, errors.New("empty redis result")
	}
	if str, ok := rawVal.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(str), &parsed); err != nil {
			return nil, err
		}
		rawVal = parsed
	}

	var showList []any
	switch v := rawVal.(type) {
	case []any:
		showList = v
	case map[string]any:
		if data, ok := v["data"].(map[string]any); ok {
			showList, _ = data["shows"].([]any)
		}
		if len(showList) == 0 {
			showList, _ = v["shows"].([]any)
		}
	}
	return buildCatalogPayload("bff-redis", showList)
}

func (s *Server) fetchCatalogFromFirebase(ctx context.Context) (*cache.EncodedPayload, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, firebaseCatalogURL, bytes.NewReader([]byte(`{"data":{}}`)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}
	resultData, ok := decoded["result"].(map[string]any)
	if !ok {
		resultData = decoded
	}
	data, ok := resultData["data"].(map[string]any)
	if !ok {
		data = resultData
	}

	var rawShows []any
	for _, k := range []string{"shows", "playlists", "documents"} {
		if list, ok := data[k].([]any); ok && len(list) > 0 {
			rawShows = list
			break
		}
	}
	return buildCatalogPayload("bff-firebase", rawShows)
}

func buildCatalogPayload(source string, rawShows []any) (*cache.EncodedPayload, error) {
	normalized := make([]map[string]any, 0, len(rawShows))
	for _, raw := range rawShows {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if pub, ok := m["published"].(bool); ok && !pub {
			continue
		}
		normalized = append(normalized, normalizeCatalogShow(m))
	}
	if len(normalized) == 0 {
		return nil, errors.New("no published shows")
	}
	payload := map[string]any{
		"success": true,
		"source":  source,
		"data":    map[string]any{"shows": normalized},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return cache.NewEncodedPayload(encoded, normalized), nil
}

func normalizeCatalogShow(m map[string]any) map[string]any {
	id := stringField(m, "id")
	if id == "" {
		id = stringField(m, "guid")
	}
	title := stringField(m, "title")
	if title == "" {
		title = stringField(m, "name")
	}
	thumbnail := stringField(m, "thumbnail")

	previewImageUrls := make([]string, 0, 4)
	addUniqueImage := func(u string) {
		if u == "" {
			return
		}
		for _, existing := range previewImageUrls {
			if existing == u {
				return
			}
		}
		previewImageUrls = append(previewImageUrls, u)
	}
	addUniqueImage(thumbnail)
	addUniqueImage(stringField(m, "posterUrl16x9"))
	addUniqueImage(stringField(m, "posterUrl2x3"))
	if list, ok := m["previewImageUrls"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok {
				addUniqueImage(s)
			}
		}
	}

	previewVideoIds := make([]string, 0)
	switch pv := m["previewVideoIds"].(type) {
	case []any:
		for _, item := range pv {
			if s, ok := item.(string); ok && s != "" {
				previewVideoIds = append(previewVideoIds, s)
			}
		}
	case string:
		for _, part := range strings.Split(pv, ",") {
			if part != "" {
				previewVideoIds = append(previewVideoIds, part)
			}
		}
	}

	if len(previewVideoIds) == 0 {
		if seasons, ok := m["seasons"].([]any); ok {
			for _, rs := range seasons {
				season, ok := rs.(map[string]any)
				if !ok {
					continue
				}
				if pub, ok := season["published"].(bool); ok && !pub {
					continue
				}
				eps, _ := season["episodes"].([]any)
				for _, re := range eps {
					ep, ok := re.(map[string]any)
					if !ok {
						continue
					}
					if pub, ok := ep["published"].(bool); ok && !pub {
						continue
					}
					epID := stringField(ep, "id")
					if epID == "" {
						epID = stringField(ep, "videoUrl")
					}
					if epID != "" {
						previewVideoIds = append(previewVideoIds, epID)
					}
				}
			}
		}
	}

	guid := stringField(m, "bunnyGuid")
	if guid == "" {
		guid = id
	}
	showType := any("series")
	if v, ok := m["type"]; ok && v != nil {
		showType = v
	}
	desc := any("")
	if v, ok := m["description"]; ok && v != nil {
		desc = v
	}
	poster16x9 := stringField(m, "posterUrl16x9")
	if poster16x9 == "" && len(previewImageUrls) > 0 {
		poster16x9 = previewImageUrls[0]
	}
	poster2x3 := stringField(m, "posterUrl2x3")
	if poster2x3 == "" {
		if len(previewImageUrls) > 1 {
			poster2x3 = previewImageUrls[1]
		} else if len(previewImageUrls) > 0 {
			poster2x3 = previewImageUrls[0]
		}
	}
	published := any(true)
	if v, ok := m["published"]; ok && v != nil {
		published = v
	}
	seasons := any([]any{})
	if v, ok := m["seasons"]; ok && v != nil {
		seasons = v
	}

	return map[string]any{
		"guid":             guid,
		"id":               id,
		"name":             title,
		"title":            title,
		"type":             showType,
		"description":      desc,
		"thumbnail":        thumbnail,
		"previewVideoIds":  previewVideoIds,
		"previewImageUrls": previewImageUrls,
		"posterUrl16x9":    poster16x9,
		"posterUrl2x3":     poster2x3,
		"allVideoIds":      previewVideoIds,
		"videos":           []any{},
		"currentPage":      1,
		"hasMoreVideos":    false,
		"totalVideos":      len(previewVideoIds),
		"published":        published,
		"seasons":          seasons,
	}
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func (s *Server) purgeCatalog(ctx context.Context) {
	s.catalogCache.Purge()
	urls := append(
		[]string{s.cfg.PublicBFFURL + "/api/v1/bff/ondemand/catalog"},
		s.purger.RememberedContaining("api/v1/bff/ondemand/catalog")...,
	)
	s.purger.PurgeURLs(ctx, urls)
}

func (s *Server) handleCatalogPurgeLegacy(w http.ResponseWriter, r *http.Request) {
	if !s.purger.AllowLegacyCatalogPurge(r) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"success": false,
			"error":   "Too many purge requests",
		})
		return
	}
	s.purgeCatalog(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"message":   "BFF catalog RAM cache purged successfully",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func (s *Server) handleCatalogPurgeAdmin(w http.ResponseWriter, r *http.Request) {
	s.purgeCatalog(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"message":   "BFF catalog RAM cache purged successfully",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func (s *Server) handleShareShow(w http.ResponseWriter, r *http.Request) {
	showID := r.PathValue("showId")
	entry, _ := s.catalogCache.Peek()
	if entry == nil {
		var err error
		entry, err = s.revalidateCatalog(r.Context())
		if err != nil {
			entry = nil
		}
	}

	var found map[string]any
	if entry != nil {
		if shows, ok := entry.Meta.([]map[string]any); ok {
			for _, item := range shows {
				if stringField(item, "id") == showID || stringField(item, "guid") == showID {
					found = item
					break
				}
			}
		}
	}

	if found == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Show not found</title></head><body><h1>Show not found</h1><p><a href="https://saltmedia.ug">Salt Media</a></p></body></html>`)
		return
	}

	shareURL := s.cfg.PublicBFFURL + "/api/v1/bff/share/show/" + url.PathEscape(showID)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300, s-maxage=300")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, buildOnDemandShareHTML(showID, found, shareURL))
}

func shareImageURL(show map[string]any) string {
	candidates := make([]string, 0, 8)
	if seasons, ok := show["seasons"].([]any); ok {
		for _, rs := range seasons {
			season, ok := rs.(map[string]any)
			if !ok {
				continue
			}
			eps, _ := season["episodes"].([]any)
			for _, re := range eps {
				if ep, ok := re.(map[string]any); ok {
					if thumb, ok := ep["thumbnail"].(string); ok {
						candidates = append(candidates, thumb)
					}
				}
			}
		}
	}
	if thumb, ok := show["thumbnail"].(string); ok {
		candidates = append(candidates, thumb)
	}
	if imgs, ok := show["previewImageUrls"].([]string); ok {
		candidates = append(candidates, imgs...)
	} else if imgs, ok := show["previewImageUrls"].([]any); ok {
		for _, item := range imgs {
			if s, ok := item.(string); ok {
				candidates = append(candidates, s)
			}
		}
	}
	if p16, ok := show["posterUrl16x9"].(string); ok {
		candidates = append(candidates, p16)
	}
	if p23, ok := show["posterUrl2x3"].(string); ok {
		candidates = append(candidates, p23)
	}
	for _, c := range candidates {
		u := strings.TrimSpace(c)
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		if strings.HasSuffix(u, "/thumbnail") {
			u += ".jpg"
		}
		return u
	}
	return "https://saltmedia.ug/images/logo.png"
}

func buildOnDemandShareHTML(showID string, show map[string]any, shareURL string) string {
	title := strings.TrimSpace(stringField(show, "title"))
	if title == "" {
		title = strings.TrimSpace(stringField(show, "name"))
	}
	if title == "" {
		title = "Salt Media"
	}
	desc := strings.TrimSpace(stringField(show, "description"))
	if desc == "" {
		desc = "Watch " + title + " on Salt Media."
	}
	imgURL := shareImageURL(show)
	appLink := "saltmedia://show/" + url.PathEscape(showID)
	imgType := "image/jpeg"
	lower := strings.ToLower(imgURL)
	if strings.Contains(lower, ".png") {
		imgType = "image/png"
	} else if strings.Contains(lower, ".webp") {
		imgType = "image/webp"
	}

	esc := html.EscapeString
	return fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>%s | Salt Media</title>
  <meta name="description" content="%s">
  <link rel="canonical" href="%s">
  <meta property="og:type" content="video.tv_show">
  <meta property="og:site_name" content="Salt Media">
  <meta property="og:title" content="%s">
  <meta property="og:description" content="%s">
  <meta property="og:url" content="%s">
  <meta property="og:image" content="%s">
  <meta property="og:image:secure_url" content="%s">
  <meta property="og:image:type" content="%s">
  <meta property="og:image:alt" content="%s">
  <meta name="twitter:card" content="summary_large_image">
  <meta name="twitter:title" content="%s">
  <meta name="twitter:description" content="%s">
  <meta name="twitter:image" content="%s">
  <style>
    :root { color-scheme: dark; }
    body { margin: 0; background: #0b0b0f; color: #fff; font-family: system-ui, sans-serif; }
    main { max-width: 760px; margin: 0 auto; padding: 24px; }
    img { width: 100%%; border-radius: 18px; display: block; background: #191921; }
    h1 { margin: 22px 0 8px; font-size: 2rem; }
    p { color: #c9c9d4; line-height: 1.5; }
    a.button { display: inline-block; margin-top: 18px; padding: 14px 22px; border-radius: 999px; background: #ff1f2f; color: #fff; font-weight: 700; text-decoration: none; }
    small { display: block; margin-top: 22px; color: #8b8b99; }
  </style>
</head>
<body>
  <main>
    <img src="%s" alt="%s">
    <h1>%s</h1>
    <p>%s</p>
    <a class="button" href="%s">Open in Salt Media</a>
    <small>Salt Media · saltmedia.ug</small>
  </main>
</body>
</html>
`,
		esc(title), esc(desc), esc(shareURL),
		esc(title), esc(desc), esc(shareURL),
		esc(imgURL), esc(imgURL), esc(imgType), esc(title+" on Salt Media"),
		esc(title), esc(desc), esc(imgURL),
		esc(imgURL), esc(title), esc(title), esc(desc), esc(appLink),
	)
}
