package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"salt-bff/internal/cache"
)

func (s *Server) handleBibleChapter(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	version := q.Get("version")
	if version == "" {
		version = "en-kjv"
	}
	book := q.Get("book")
	if book == "" {
		book = "john"
	}
	chapter, err := strconv.Atoi(q.Get("chapter"))
	if err != nil || chapter <= 0 {
		chapter = 1
	}

	verses, err := s.fetchBibleChapter(r.Context(), version, book, chapter)
	if err != nil || len(verses) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false,
			"error":   "Chapter not found",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"version": version,
		"book":    book,
		"chapter": chapter,
		"data":    verses,
	})
}

func (s *Server) handleBibleCompare(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	version1 := q.Get("version1")
	if version1 == "" {
		version1 = "lg-olcb"
	}
	version2 := q.Get("version2")
	if version2 == "" {
		version2 = "en-kjv"
	}
	book := q.Get("book")
	if book == "" {
		book = "john"
	}
	book1 := q.Get("book1")
	if book1 == "" {
		book1 = book
	}
	book2 := q.Get("book2")
	if book2 == "" {
		book2 = book
	}
	chapter, err := strconv.Atoi(q.Get("chapter"))
	if err != nil || chapter <= 0 {
		chapter = 1
	}

	var (
		verses1, verses2 []map[string]any
		wg               sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		verses1, _ = s.fetchBibleChapter(r.Context(), version1, book1, chapter)
	}()
	go func() {
		defer wg.Done()
		verses2, _ = s.fetchBibleChapter(r.Context(), version2, book2, chapter)
	}()
	wg.Wait()

	map1 := make(map[int]string, len(verses1))
	for _, v := range verses1 {
		if n := verseNum(v["verse"]); n > 0 {
			map1[n] = fmt.Sprintf("%v", v["text"])
		}
	}
	map2 := make(map[int]string, len(verses2))
	for _, v := range verses2 {
		if n := verseNum(v["verse"]); n > 0 {
			map2[n] = fmt.Sprintf("%v", v["text"])
		}
	}

	numSet := make(map[int]struct{}, len(map1)+len(map2))
	for n := range map1 {
		numSet[n] = struct{}{}
	}
	for n := range map2 {
		numSet[n] = struct{}{}
	}
	allNums := make([]int, 0, len(numSet))
	for n := range numSet {
		allNums = append(allNums, n)
	}
	sort.Ints(allNums)

	paired := make([]map[string]any, 0, len(allNums))
	for _, n := range allNums {
		paired = append(paired, map[string]any{
			"verse": n,
			"text1": map1[n],
			"text2": map2[n],
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"version1": version1,
		"version2": version2,
		"book":     book,
		"chapter":  chapter,
		"verses":   paired,
	})
}

func (s *Server) fetchBibleChapter(ctx context.Context, version, book string, chapter int) ([]map[string]any, error) {
	cacheKey := fmt.Sprintf("%s:%s:%d", version, book, chapter)
	if entry, fresh := s.bibleCache.Get(cacheKey); entry != nil && fresh {
		if verses, ok := entry.Meta.([]map[string]any); ok {
			return verses, nil
		}
	}

	entry, err := s.bibleCache.Revalidate(cacheKey, func() (*cache.EncodedPayload, error) {
		// 1. Try Go Mesh OpenSearch via GO_API_URL
		if verses, err := s.fetchBibleFromGoAPI(ctx, version, book, chapter); err == nil && len(verses) > 0 {
			cleaned := dedupeAndSortVerses(verses)
			raw, _ := json.Marshal(map[string]any{"data": cleaned})
			return cache.NewEncodedPayload(raw, cleaned), nil
		}

		// 2. Fallback to jsDelivr CDN
		if verses, err := s.fetchBibleFromCDN(ctx, version, book, chapter); err == nil && len(verses) > 0 {
			cleaned := dedupeAndSortVerses(verses)
			raw, _ := json.Marshal(map[string]any{"data": cleaned})
			return cache.NewEncodedPayload(raw, cleaned), nil
		}

		return nil, errors.New("chapter not found")
	})
	if err != nil || entry == nil {
		return nil, err
	}
	verses, _ := entry.Meta.([]map[string]any)
	return verses, nil
}

func (s *Server) fetchBibleFromGoAPI(ctx context.Context, version, book string, chapter int) ([]map[string]any, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	u, err := url.Parse(s.cfg.GoAPIURL + "/searchBible")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("version", version)
	q.Set("book", book)
	q.Set("chapter", strconv.Itoa(chapter))
	q.Set("limit", "250")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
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
	var rawList []any
	switch d := decoded["data"].(type) {
	case map[string]any:
		rawList, _ = d["verses"].([]any)
	case []any:
		rawList = d
	}
	return toMapSlice(rawList), nil
}

func (s *Server) fetchBibleFromCDN(ctx context.Context, version, book string, chapter int) ([]map[string]any, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cdnURL := fmt.Sprintf("https://cdn.jsdelivr.net/gh/wldeh/bible-api/bibles/%s/books/%s/chapters/%d.json", version, book, chapter)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cdnURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdn status %d", resp.StatusCode)
	}
	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}
	rawList, _ := decoded["data"].([]any)
	return toMapSlice(rawList), nil
}

func toMapSlice(raw []any) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func dedupeAndSortVerses(raw []map[string]any) []map[string]any {
	seen := make(map[string]string, len(raw))
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		vKey := fmt.Sprintf("%v", item["verse"])
		if vKey == "" || vKey == "<nil>" {
			continue
		}
		text := fmt.Sprintf("%v", item["text"])
		if prev, exists := seen[vKey]; !exists || prev != text {
			seen[vKey] = text
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return verseNum(out[i]["verse"]) < verseNum(out[j]["verse"])
	})
	return out
}

func verseNum(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		i, _ := strconv.Atoi(n)
		return i
	default:
		i, _ := strconv.Atoi(fmt.Sprintf("%v", v))
		return i
	}
}
