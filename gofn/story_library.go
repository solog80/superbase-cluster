package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// Digital-library archive.
//
// On daily audit close, the day's stories are copied into a deterministic tree
// on the QNAP MinIO bucket:
//
//   library/<YYYY>/<MM>/<DD>/<tv|radio|tv-radio>/<reporter>/<slug>__<shortid>/
//     metadata.json
//     script.html
//     media/<video|audio|image|document>/<original-filename>
//
// story_media.storage_key is repointed at the archive object, so previews and
// downloads keep working. The original staging object is deleted after a
// successful copy + DB update.

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteRune('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "story"
	}
	if len(out) > 60 {
		out = strings.Trim(out[:60], "-")
	}
	return out
}

func shortID(id string) string {
	id = strings.ReplaceAll(id, "-", "")
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" {
		return "unknown"
	}
	return id
}

func platformLabel(filings []any) string {
	seen := map[string]bool{}
	for _, raw := range filings {
		f, _ := raw.(map[string]any)
		p := toStr(f["platform"])
		if validPlatform(p) {
			seen[p] = true
		}
	}
	order := []string{"tv", "live_tv", "radio", "live_radio", "website", "social"}
	present := make([]string, 0, len(order))
	for _, p := range order {
		if seen[p] {
			present = append(present, p)
		}
	}
	if len(present) == 0 {
		return "unfiled"
	}
	return strings.Join(present, "-")
}

func reporterSlug(story map[string]any) string {
	if rep, ok := story["reporters"].(map[string]any); ok {
		if name := strings.TrimSpace(toStr(rep["full_name"])); name != "" {
			return slugify(name)
		}
		if email := strings.TrimSpace(toStr(rep["email"])); email != "" {
			if i := strings.Index(email, "@"); i > 0 {
				email = email[:i]
			}
			return slugify(email)
		}
	}
	return slugify(toStr(story["reporter_id"]))
}

func dateParts(date string) (year, month, day string) {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		t = time.Now().In(eastAfrica)
	}
	return t.Format("2006"), t.Format("01"), t.Format("02")
}

func archiveStoryBase(story map[string]any) string {
	year, month, day := dateParts(toStr(story["story_date"]))
	filings, _ := story["story_filings"].([]any)
	slug := strings.TrimSpace(toStr(story["slug"]))
	if slug == "" {
		slug = slugify(toStr(story["title"]))
	}
	return fmt.Sprintf("library/%s/%s/%s/%s/%s/%s__%s",
		year, month, day,
		platformLabel(filings),
		reporterSlug(story),
		slug,
		shortID(toStr(story["id"])),
	)
}

// archiveAuditDay copies a closed reporter/day into the digital library.
// It is idempotent: already-archived media is re-used, metadata is refreshed.
func (s *server) archiveAuditDay(ctx context.Context, reporterID, date string) error {
	cfg := s.storyS3Config()
	if cfg == nil {
		return fmt.Errorf("QNAP storage is not configured; cannot archive")
	}

	var audit any
	if body, _, err := s.doRest(ctx, "daily_audits", url.Values{
		"select":      {"*"},
		"reporter_id": {"eq." + reporterID},
		"audit_date":  {"eq." + date},
	}); err == nil {
		var rows []map[string]any
		_ = json.Unmarshal(body, &rows)
		if len(rows) > 0 {
			audit = rows[0]
		}
	}

	body, _, err := s.doRest(ctx, "stories", url.Values{
		"select":      {"*,reporters(full_name,email),story_filings(*),story_media(*)"},
		"reporter_id": {"eq." + reporterID},
		"story_date":  {"eq." + date},
		"status":      {"not.in.(draft,withdrawn)"},
		"order":       {"created_at.asc"},
	})
	if err != nil {
		return err
	}
	var stories []map[string]any
	if err := json.Unmarshal(body, &stories); err != nil {
		return err
	}
	if len(stories) == 0 {
		return nil
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for _, story := range stories {
		storyID := toStr(story["id"])
		base := archiveStoryBase(story)
		usedNames := map[string]bool{}
		archivedMedia := make([]map[string]any, 0)

		mediaRows, _ := story["story_media"].([]any)
		for _, raw := range mediaRows {
			m, _ := raw.(map[string]any)
			if m == nil {
				continue
			}
			mediaID := toStr(m["id"])
			storageKey := toStr(m["storage_key"])
			if storageKey == "" {
				continue
			}
			provider := toStr(m["provider"])
			kind := strings.TrimSpace(toStr(m["kind"]))
			if kind == "" {
				kind = "file"
			}
			filename := strings.TrimSpace(toStr(m["original_filename"]))
			if filename == "" {
				filename = path.Base(storageKey)
			}
			filename = sanitizeStoryFilename(filename)
			if usedNames[filename] {
				ext := path.Ext(filename)
				filename = sanitizeStoryFilename(strings.TrimSuffix(filename, ext) + "__" + shortID(mediaID) + ext)
			}
			usedNames[filename] = true

			destKey := base + "/media/" + kind + "/" + filename
			if storageKey != destKey {
				switch provider {
				case "qnap_minio", "":
					if err := s.s3CopyObject(ctx, cfg, storageKey, destKey); err != nil {
						return fmt.Errorf("archive %s: %w", mediaID, err)
					}
				case "supabase":
					if err := s.archiveSupabaseObject(ctx, cfg, storageKey, destKey, toStr(m["mime_type"])); err != nil {
						return fmt.Errorf("archive %s: %w", mediaID, err)
					}
				default:
					return fmt.Errorf("archive %s: unsupported provider %q", mediaID, provider)
				}
			}

			original := strings.TrimSpace(toStr(m["original_storage_key"]))
			if original == "" {
				original = storageKey
			}
			patch := map[string]any{
				"original_storage_key": original,
				"storage_key":          destKey,
				"archive_key":          destKey,
				"archived_at":          now,
			}
			if err := s.restPatch(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID), patch); err != nil {
				return fmt.Errorf("archive %s: update row: %w", mediaID, err)
			}
			if provider != "supabase" && storageKey != destKey && !strings.HasPrefix(storageKey, "library/") {
				if err := s.s3DeleteObject(ctx, cfg, storageKey); err != nil {
					// Non-fatal: the archive copy and DB row are already correct.
					fmt.Printf("[library] staging delete failed key=%s: %v\n", storageKey, err)
				}
			}

			copied := make(map[string]any, len(m)+len(patch))
			for k, v := range m {
				copied[k] = v
			}
			for k, v := range patch {
				copied[k] = v
			}
			archivedMedia = append(archivedMedia, copied)
		}

		script := toStr(story["script_html"])
		if strings.TrimSpace(script) == "" {
			script = toStr(story["web_article_html"])
		}
		if strings.TrimSpace(script) != "" {
			if err := s.s3PutBytes(ctx, cfg, base+"/script.html", "text/html; charset=utf-8", []byte(script)); err != nil {
				return err
			}
		}

		storyCopy := make(map[string]any, len(story))
		for k, v := range story {
			storyCopy[k] = v
		}
		storyCopy["story_media"] = archivedMedia
		meta := map[string]any{
			"schema":       1,
			"archived_at":  now,
			"archive_path": base,
			"story":        storyCopy,
			"reporter":     story["reporters"],
			"filings":      story["story_filings"],
			"media":        archivedMedia,
			"audit":        audit,
		}
		metaBytes, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return err
		}
		if err := s.s3PutBytes(ctx, cfg, base+"/metadata.json", "application/json", metaBytes); err != nil {
			return err
		}

		slug := strings.TrimSpace(toStr(story["slug"]))
		if slug == "" {
			slug = slugify(toStr(story["title"]))
		}
		if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{
			"slug":         slug,
			"archive_path": base,
			"archived_at":  now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// archiveSupabaseObject downloads a fallback-provider object and writes it to
// the QNAP archive (the live system uses provider=qnap_minio).
func (s *server) archiveSupabaseObject(ctx context.Context, cfg *s3Config, sourceKey, destKey, mimeType string) error {
	base := strings.TrimSuffix(getenv("PUBLIC_URL", "https://edge.solofx.net"), "/")
	src := base + "/storage/v1/object/public/" + storyStorageBucket() + "/" + sourceKey
	resp, err := (&http.Client{Timeout: 15 * time.Minute}).Get(src)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("supabase read %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", "story-archive-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	return s.s3PutObject(ctx, cfg, destKey, mimeType, []string{name}, info.Size())
}

func (s *server) handleListLibrary(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return
	}

	qv := r.URL.Query()
	limit := atoiDefault(qv.Get("limit"), 100)
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	vals := url.Values{
		"select": {"id,reporter_id,title,summary,story_date,program,status,slug,archive_path,archived_at," +
			"reporters(full_name,email)," +
			"story_filings(id,platform,weight,status,review_reason_code,rejection_state,reviewed_at)," +
			"story_media(id,kind,mime_type,size_bytes,duration_s,status,storage_key,archive_key,archived_at,original_filename,source_url,source_provider,download_error)"},
		"archived_at": {"not.is.null"},
		"order":       {"story_date.desc,archived_at.desc"},
		"limit":       {strconv.Itoa(limit)},
	}
	if from := strings.TrimSpace(qv.Get("from")); from != "" {
		vals.Set("story_date", "gte."+from)
	}
	if to := strings.TrimSpace(qv.Get("to")); to != "" {
		if from := vals.Get("story_date"); from != "" {
			vals.Del("story_date")
			vals.Set("and", fmt.Sprintf("(story_date.gte.%s,story_date.lte.%s)", strings.TrimPrefix(from, "gte."), to))
		} else {
			vals.Set("story_date", "lte."+to)
		}
	}
	if reporterID := strings.TrimSpace(qv.Get("reporterId")); reporterID != "" {
		vals.Set("reporter_id", "eq."+reporterID)
	}
	if q := strings.TrimSpace(qv.Get("q")); q != "" {
		vals.Set("title", "ilike.*"+q+"*")
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "stories", vals)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": rows})
}
