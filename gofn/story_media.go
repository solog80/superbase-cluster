package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Resumable story media uploads.
//
// The dashboard splits a file into small chunks and posts them through its own
// API route (so Vercel body limits are not hit). Chunks are staged under
// STORIES_UPLOAD_DIR; on completion the assembled object is written to MinIO on
// the QNAP (or falls back to mesh Supabase Storage if STORIES_S3_* is unset).
//
// No signed URLs are used: access is gated by the dashboard session, and Go
// streams QNAP objects back through /api/v1/getStoryMedia (HTTP Range aware).

const storyUploadChunkDefault = 3 << 20 // 3 MiB, safely under Vercel's body limit

type storyUploadMeta struct {
	UploadID   string `json:"uploadId"`
	MediaID    string `json:"mediaId"`
	StoryID    string `json:"storyId"`
	ReporterID string `json:"reporterId"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mimeType"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	Key        string `json:"key"`
}

func storyChunkSize() int {
	n := atoiDefault(getenv("STORIES_CHUNK_BYTES", ""), storyUploadChunkDefault)
	if n < 256*1024 {
		n = 256 * 1024
	}
	return n
}

func storyMaxBytes() int64 {
	n := int64(atoiDefault(getenv("STORIES_MAX_BYTES", ""), 2<<30))
	if n < 1<<20 {
		n = 2 << 30
	}
	return n
}

func storyUploadRoot() string {
	root := getenv("STORIES_UPLOAD_DIR", "/var/lib/salt-gofn/story-uploads")
	if err := os.MkdirAll(root, 0750); err == nil {
		return root
	}
	root = filepath.Join(os.TempDir(), "salt-story-uploads")
	_ = os.MkdirAll(root, 0750)
	return root
}

func storyKindForMime(m string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "video/mp4", "video/quicktime", "video/webm", "video/x-m4v":
		return "video", true
	case "audio/mpeg", "audio/mp3", "audio/wav", "audio/x-wav", "audio/mp4",
		"audio/x-m4a", "audio/m4a", "audio/aac", "audio/ogg":
		return "audio", true
	case "image/jpeg", "image/png", "image/webp":
		return "image", true
	}
	return "", false
}

func sanitizeStoryFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == ".." {
		return "upload"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		out = "upload"
	}
	if len(out) > 120 {
		ext := filepath.Ext(out)
		out = out[:120-len(ext)] + ext
	}
	return out
}

func writeJSONFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func readStoryUploadMeta(root, uploadID string) (*storyUploadMeta, error) {
	if uploadID == "" || strings.ContainsAny(uploadID, `/\`) {
		return nil, fmt.Errorf("invalid upload id")
	}
	b, err := os.ReadFile(filepath.Join(root, uploadID, "meta.json"))
	if err != nil {
		return nil, fmt.Errorf("upload session not found")
	}
	var m storyUploadMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("invalid upload session")
	}
	return &m, nil
}

func partPath(root, uploadID string, part int) string {
	return filepath.Join(root, uploadID, fmt.Sprintf("part-%06d", part))
}

// ─────────────────────────── Upload API ─────────────────────────────

type storyUploadInitInput struct {
	StoryID  string `json:"storyId"`
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	Size     int64  `json:"size"`
}

func (s *server) handleStoryUploadInit(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	var in storyUploadInitInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.StoryID = strings.TrimSpace(in.StoryID)
	in.Filename = strings.TrimSpace(in.Filename)
	if in.StoryID == "" || in.Filename == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "storyId and filename are required"})
		return
	}
	if in.Size <= 0 || in.Size > storyMaxBytes() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("file size must be between 1 and %d bytes", storyMaxBytes())})
		return
	}
	mt := strings.ToLower(strings.TrimSpace(in.MimeType))
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	if mt == "" || mt == "application/octet-stream" {
		if byExt := strings.ToLower(strings.TrimSpace(mime.TypeByExtension(filepath.Ext(in.Filename)))); byExt != "" {
			mt = byExt
		}
	}
	kind, ok := storyKindForMime(mt)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported file type (use mp4, mp3, wav, m4a, webm, jpg, png or webp)"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	story, err := s.storyByID(ctx, in.StoryID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(story["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your story"})
		return
	}
	st := toStr(story["status"])
	if !isEditableStoryStatus(st) && !storyHasUnsubmittedFilings(story) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "media can only be added while a platform is still awaiting submission"})
		return
	}

	uploadID, err := randomHex(16)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	root := storyUploadRoot()
	dir := filepath.Join(root, uploadID)
	if err := os.MkdirAll(dir, 0750); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not create upload session"})
		return
	}
	safeName := sanitizeStoryFilename(in.Filename)
	key := fmt.Sprintf("stories/%s/%s/%s/%s", actorID, in.StoryID, uploadID, safeName)
	mediaID := newUUID()
	meta := storyUploadMeta{
		UploadID:   uploadID,
		MediaID:    mediaID,
		StoryID:    in.StoryID,
		ReporterID: actorID,
		Filename:   safeName,
		MimeType:   mt,
		Kind:       kind,
		Size:       in.Size,
		Key:        key,
	}
	// Register the media immediately so an abandoned/power-cut upload is
	// visible as "uploading" and later becomes "failed" instead of vanishing.
	media := map[string]any{
		"id":                mediaID,
		"story_id":          in.StoryID,
		"kind":              kind,
		"provider":          "staging",
		"storage_key":       key,
		"mime_type":         mt,
		"size_bytes":        in.Size,
		"duration_s":        0,
		"status":            "uploading",
		"original_filename": safeName,
	}
	if err := s.restPostRow(ctx, "story_media", media); err != nil {
		_ = os.RemoveAll(dir)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if err := writeJSONFile(filepath.Join(dir, "meta.json"), meta); err != nil {
		_ = s.restDelete(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID))
		_ = os.RemoveAll(dir)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save upload session"})
		return
	}

	uploadToken, _ := s.createStoryUploadToken(uploadID, actorID, time.Now().UTC().Add(24*time.Hour))
	resp := map[string]any{
		"uploadId":  uploadID,
		"mediaId":   mediaID,
		"key":       key,
		"chunkSize": storyChunkSize(),
		"maxBytes":  storyMaxBytes(),
		"kind":      kind,
	}
	if uploadToken != "" {
		resp["uploadToken"] = uploadToken
		resp["partUrl"] = s.storyPublicAPIBase() + "/storyUploadPart"
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleStoryUploadPart(w http.ResponseWriter, r *http.Request) {
	root := storyUploadRoot()
	uploadID := strings.TrimSpace(r.URL.Query().Get("uploadId"))
	part := atoiDefault(r.URL.Query().Get("part"), -1)
	if part < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "part is required"})
		return
	}

	var actorID string
	if s.isServiceKey(r) {
		var role string
		actorID, role = s.storyActor(r)
		if !isStoryAuthorRole(role) || actorID == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
			return
		}
	} else {
		token := strings.TrimSpace(r.URL.Query().Get("token"))
		var err error
		actorID, err = s.verifyStoryUploadToken(token, uploadID)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": err.Error()})
			return
		}
	}

	meta, err := readStoryUploadMeta(root, uploadID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if meta.ReporterID != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your upload"})
		return
	}

	chunk := storyChunkSize()
	body := http.MaxBytesReader(w, r.Body, int64(chunk)+1)
	data, err := io.ReadAll(body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "chunk too large"})
		return
	}
	if len(data) > chunk {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "chunk too large"})
		return
	}
	if err := os.WriteFile(partPath(root, uploadID, part), data, 0600); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save chunk"})
		return
	}
	if meta.MediaID != "" {
		_ = s.restPatch(r.Context(), "story_media", "id=eq."+url.QueryEscape(meta.MediaID), map[string]any{
			"status":       "uploading",
			"upload_error": nil,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"uploadId": uploadID, "part": part, "bytes": len(data)})
}

func storyVideoNeedsMoov(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "video/mp4", "video/quicktime", "video/x-m4v":
		return true
	}
	return false
}

// storyMP4HasMoovReader walks top-level MP4/MOV atoms and requires a moov box.
// This catches truncated/interrupted recordings that still have an mdat payload
// but can never be played.
func storyMP4HasMoovReader(r io.Reader) bool {
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return false
		}
		size32 := binary.BigEndian.Uint32(hdr[:4])
		typ := string(hdr[4:8])
		boxSize := uint64(size32)
		headerSize := uint64(8)
		switch size32 {
		case 1:
			var ext [8]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return false
			}
			boxSize = binary.BigEndian.Uint64(ext[:])
			headerSize = 16
			if boxSize < headerSize {
				return false
			}
		case 0:
			return typ == "moov"
		default:
			if boxSize < headerSize {
				return false
			}
		}
		if typ == "moov" {
			return true
		}
		skip := boxSize - headerSize
		if skip > uint64(1<<62) {
			return false
		}
		if _, err := io.CopyN(io.Discard, r, int64(skip)); err != nil {
			return false
		}
	}
}

func (s *server) markStoryUploadFailed(ctx context.Context, mediaID, message string) {
	if mediaID == "" {
		return
	}
	_ = s.restPatch(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID), map[string]any{
		"status":       "failed",
		"upload_error": message,
	})
}

type storyUploadCompleteInput struct {
	UploadID        string  `json:"uploadId"`
	DurationSeconds float64 `json:"durationSeconds"`
}

func (s *server) handleStoryUploadComplete(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	var in storyUploadCompleteInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	root := storyUploadRoot()
	meta, err := readStoryUploadMeta(root, strings.TrimSpace(in.UploadID))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if meta.ReporterID != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your upload"})
		return
	}

	chunk := int64(storyChunkSize())
	expected := int((meta.Size + chunk - 1) / chunk)
	if expected < 1 {
		s.markStoryUploadFailed(r.Context(), meta.MediaID, "Upload is empty. Remove it and upload the file again.")
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "empty upload"})
		return
	}
	paths := make([]string, 0, expected)
	var total int64
	for i := 0; i < expected; i++ {
		p := partPath(root, meta.UploadID, i)
		st, err := os.Stat(p)
		if err != nil {
			s.markStoryUploadFailed(r.Context(), meta.MediaID, fmt.Sprintf("Upload did not finish (missing part %d). Remove it and upload the file again.", i))
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("missing chunk %d", i)})
			return
		}
		total += st.Size()
		paths = append(paths, p)
	}
	if total != meta.Size {
		s.markStoryUploadFailed(r.Context(), meta.MediaID, fmt.Sprintf("Upload did not finish (got %d of %d bytes). Remove it and upload the file again.", total, meta.Size))
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": fmt.Sprintf("upload incomplete: got %d of %d bytes", total, meta.Size),
		})
		return
	}

	// Finalizing a large upload writes to QNAP and can outlive the dashboard
	// request/proxy timeout. Preserve request values but detach cancellation so
	// a closed tab or Vercel timeout does not abort the store or the media row.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Minute)
	defer cancel()

	mediaID := meta.MediaID
	if mediaID == "" {
		if body, _, err := s.doRest(ctx, "story_media", url.Values{
			"select":      {"id"},
			"story_id":    {"eq." + meta.StoryID},
			"storage_key": {"eq." + meta.Key},
			"limit":       {"1"},
		}); err == nil {
			var rows []map[string]any
			if json.Unmarshal(body, &rows) == nil && len(rows) > 0 {
				mediaID = toStr(rows[0]["id"])
			}
		}
	}

	if storyVideoNeedsMoov(meta.MimeType) {
		r := newMultiFileReader(paths)
		ok := storyMP4HasMoovReader(r)
		_ = r.Close()
		if !ok {
			s.markStoryUploadFailed(ctx, meta.MediaID, "The uploaded video is incomplete or corrupted (missing moov atom). Re-export/re-upload the original video.")
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "uploaded video is incomplete or corrupted (missing moov atom); re-export and upload it again"})
			return
		}
	}

	provider, err := s.storeStoryObject(ctx, meta.Key, meta.MimeType, paths, meta.Size)
	if err != nil {
		log.Printf("[story-media] store failed key=%s: %v", meta.Key, err)
		s.markStoryUploadFailed(ctx, mediaID, "Upload did not complete: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	patch := map[string]any{
		"story_id":          meta.StoryID,
		"kind":              meta.Kind,
		"provider":          provider,
		"storage_key":       meta.Key,
		"mime_type":         meta.MimeType,
		"size_bytes":        meta.Size,
		"duration_s":        in.DurationSeconds,
		"status":            "ready",
		"upload_error":      nil,
		"original_filename": sanitizeStoryFilename(meta.Filename),
	}
	updated := 0
	if mediaID != "" {
		updated, err = s.restPatchCount(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID), patch)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
	}
	if mediaID == "" || updated == 0 {
		mediaID = newUUID()
		patch["id"] = mediaID
		if err := s.restPostRow(ctx, "story_media", patch); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
	}
	media := patch
	media["id"] = mediaID
	_ = os.RemoveAll(filepath.Join(root, meta.UploadID))
	log.Printf("[story-media] stored %s (%s, %d bytes) via %s", mediaID, meta.MimeType, meta.Size, provider)
	writeJSON(w, http.StatusCreated, map[string]any{"media": media})
}

// ─────────────────────────── Media read/delete ──────────────────────

func (s *server) storyMediaRow(ctx context.Context, id string) (map[string]any, error) {
	body, _, err := s.doRest(ctx, "story_media", url.Values{
		"select": {"*,stories(id,reporter_id,status,title,archived_at,story_filings(status,submitted_at))"},
		"id":     {"eq." + id},
	})
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("media not found")
	}
	return rows[0], nil
}

func mediaReporterID(row map[string]any) string {
	story, _ := row["stories"].(map[string]any)
	if story == nil {
		return ""
	}
	return toStr(story["reporter_id"])
}

func mediaStoryStatus(row map[string]any) string {
	story, _ := row["stories"].(map[string]any)
	if story == nil {
		return ""
	}
	return toStr(story["status"])
}

func mediaStoryTitle(row map[string]any) string {
	story, _ := row["stories"].(map[string]any)
	if story == nil {
		return ""
	}
	return toStr(story["title"])
}

func storyCanDownloadMedia(story map[string]any, role string) bool {
	if story == nil {
		return false
	}
	if role == "reporter" {
		return true
	}
	if toStr(story["archived_at"]) != "" {
		return true
	}
	switch toStr(story["status"]) {
	case "verified", "partially_verified":
		return true
	}
	if filings, ok := story["story_filings"].([]any); ok {
		for _, raw := range filings {
			f, _ := raw.(map[string]any)
			if toStr(f["status"]) == "verified" {
				return true
			}
		}
	}
	return false
}

func (s *server) handleGetStoryMedia(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()

	row, err := s.storyMediaRow(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if role == "reporter" && mediaReporterID(row) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your media"})
		return
	}
	if !isEditorRole(role) && role != "reporter" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}

	serveDownload := strings.TrimSpace(r.URL.Query().Get("download")) == "1"
	if serveDownload && isEditorRole(role) {
		story, _ := row["stories"].(map[string]any)
		if !storyCanDownloadMedia(story, role) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "media download is locked until the story has an approved filing"})
			return
		}
	}
	s.serveStoryMedia(w, r, row, serveDownload)
}

func (s *server) serveStoryMedia(w http.ResponseWriter, r *http.Request, row map[string]any, download bool) {
	key := toStr(row["storage_key"])
	provider := toStr(row["provider"])
	if download {
		name := path.Base(key)
		if title := strings.TrimSpace(mediaStoryTitle(row)); title != "" {
			base := sanitizeStoryFilename(title)
			base = strings.TrimSuffix(base, path.Ext(base))
			ext := path.Ext(key)
			if kind := strings.TrimSpace(toStr(row["kind"])); kind != "" {
				name = base + "_" + kind + ext
			} else {
				name = base + ext
			}
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	if provider == "supabase" {
		base := strings.TrimSuffix(getenv("PUBLIC_URL", "https://edge.solofx.net"), "/")
		publicURL := base + "/storage/v1/object/public/" + storyStorageBucket() + "/" + key
		if !download {
			http.Redirect(w, r, publicURL, http.StatusFound)
			return
		}
		resp, err := (&http.Client{Timeout: 15 * time.Minute}).Get(publicURL)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("storage read %d", resp.StatusCode)})
			return
		}
		for _, h := range []string{"Content-Type", "Content-Length"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	cfg := s.storyS3Config()
	if cfg == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "QNAP storage is not configured"})
		return
	}
	resp, err := s.s3GetObject(r.Context(), cfg, key, r.Header.Get("Range"))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *server) handleDeleteStoryMedia(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	row, err := s.storyMediaRow(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if mediaReporterID(row) != actorID && !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your media"})
		return
	}
	st := mediaStoryStatus(row)
	mediaStatus := toStr(row["status"])
	cleanupOnly := mediaStatus == "failed" || mediaStatus == "uploading"
	storyMap, _ := row["stories"].(map[string]any)
	if !isEditableStoryStatus(st) && !storyHasUnsubmittedFilings(storyMap) && !cleanupOnly {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "media can only be removed while a platform is still awaiting submission"})
		return
	}
	key := toStr(row["storage_key"])
	if toStr(row["provider"]) == "qnap_minio" {
		if cfg := s.storyS3Config(); cfg != nil {
			_ = s.s3DeleteObject(ctx, cfg, key)
		}
	}
	if toStr(row["provider"]) == "staging" {
		parts := strings.Split(key, "/")
		if len(parts) >= 4 {
			_ = os.RemoveAll(filepath.Join(storyUploadRoot(), parts[3]))
		}
	}
	if err := s.restDelete(ctx, "story_media", "id=eq."+url.QueryEscape(id)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// ─────────────────────────── Storage layer ──────────────────────────

func storyStorageBucket() string {
	return getenv("STORIES_STORAGE_BUCKET", newsImageBucketPath)
}

func (s *server) storeStoryObject(ctx context.Context, key, mimeType string, paths []string, size int64) (string, error) {
	return s.storeStoryObjectWithProgress(ctx, key, mimeType, paths, size, nil)
}

func (s *server) storeStoryObjectWithProgress(ctx context.Context, key, mimeType string, paths []string, size int64, onProgress func(int64, int64)) (string, error) {
	if cfg := s.storyS3Config(); cfg != nil {
		if err := s.s3PutObjectWithProgress(ctx, cfg, key, mimeType, paths, size, onProgress); err != nil {
			return "", err
		}
		return "qnap_minio", nil
	}
	r := newMultiFileReader(paths)
	defer r.Close()
	var body io.Reader = r
	if onProgress != nil {
		body = &storyProgressReader{r: r, total: size, cb: onProgress}
	}
	if _, err := s.storageUploadReader(ctx, storyStorageBucket(), key, mimeType, body, size); err != nil {
		return "", err
	}
	return "supabase", nil
}

type storyProgressReader struct {
	r     io.Reader
	n     int64
	total int64
	last  time.Time
	cb    func(int64, int64)
}

func (p *storyProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.n += int64(n)
		if p.cb != nil && (time.Since(p.last) >= 1500*time.Millisecond || (p.total > 0 && p.n >= p.total)) {
			p.last = time.Now()
			p.cb(p.n, p.total)
		}
	}
	return n, err
}

// storageUploadReader streams an object into mesh Supabase Storage without
// buffering the whole file (unlike storageUpload).
func (s *server) storageUploadReader(ctx context.Context, bucket, path, mimeType string, body io.Reader, size int64) (string, error) {
	storageURL := s.restURL
	if i := strings.Index(storageURL, "/rest/v1"); i >= 0 {
		storageURL = storageURL[:i]
	}
	u := storageURL + "/storage/v1/object/" + bucket + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = size
	req.Header.Set("apikey", s.serviceKey)
	req.Header.Set("Authorization", "Bearer "+s.serviceKey)
	req.Header.Set("Content-Type", mimeType)
	client := &http.Client{Timeout: 15 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("storage upload %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	base := strings.TrimSuffix(getenv("PUBLIC_URL", "https://edge.solofx.net"), "/")
	return fmt.Sprintf("%s/storage/v1/object/public/%s/%s", base, bucket, path), nil
}

// multiFileReader concatenates a set of part files, opening each lazily.
type multiFileReader struct {
	paths []string
	idx   int
	f     *os.File
}

func newMultiFileReader(paths []string) *multiFileReader {
	return &multiFileReader{paths: paths}
}

func (m *multiFileReader) Read(p []byte) (int, error) {
	for {
		if m.f == nil {
			if m.idx >= len(m.paths) {
				return 0, io.EOF
			}
			f, err := os.Open(m.paths[m.idx])
			if err != nil {
				return 0, err
			}
			m.f = f
			m.idx++
		}
		n, err := m.f.Read(p)
		if err == io.EOF {
			_ = m.f.Close()
			m.f = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (m *multiFileReader) Close() error {
	if m.f != nil {
		return m.f.Close()
	}
	return nil
}

// ─────────────────────────── S3 / MinIO ─────────────────────────────

type s3Config struct {
	endpoint  *url.URL
	bucket    string
	accessKey string
	secretKey string
	region    string
	client    *http.Client
}

func (s *server) storyS3Config() *s3Config {
	endpoint := strings.TrimSpace(os.Getenv("STORIES_S3_ENDPOINT"))
	bucket := strings.TrimSpace(os.Getenv("STORIES_S3_BUCKET"))
	access := strings.TrimSpace(os.Getenv("STORIES_S3_ACCESS_KEY"))
	secret := strings.TrimSpace(os.Getenv("STORIES_S3_SECRET_KEY"))
	if endpoint == "" || bucket == "" || access == "" || secret == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil
	}
	return &s3Config{
		endpoint:  u,
		bucket:    bucket,
		accessKey: access,
		secretKey: secret,
		region:    getenv("STORIES_S3_REGION", "us-east-1"),
		client:    &http.Client{Timeout: 15 * time.Minute},
	}
}

func (c *s3Config) objectURL(key string) *url.URL {
	u := *c.endpoint
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + c.bucket + "/" + key
	u.RawQuery = ""
	return &u
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write(data)
	return h.Sum(nil)
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256HexFiles(paths []string) (string, error) {
	h := sha256.New()
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *s3Config) sign(req *http.Request, payloadHash string) {
	c.signWith(req, payloadHash, nil)
}

// signWith signs the standard S3 headers plus any extra x-amz-* headers
// (e.g. x-amz-copy-source for server-side copies).
func (c *s3Config) signWith(req *http.Request, payloadHash string, extra map[string]string) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	headers := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	for k, v := range extra {
		k = strings.ToLower(k)
		headers[k] = v
		req.Header.Set(k, v)
	}

	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var canonicalHeaders strings.Builder
	for _, k := range keys {
		canonicalHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signedHeaders := strings.Join(keys, ";")

	canonicalRequest := req.Method + "\n" +
		req.URL.EscapedPath() + "\n" +
		req.URL.RawQuery + "\n" +
		canonicalHeaders.String() + "\n" +
		signedHeaders + "\n" +
		payloadHash

	scope := dateStamp + "/" + c.region + "/s3/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256HexBytes([]byte(canonicalRequest))

	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(c.region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.accessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
}

func (s *server) s3PutObject(ctx context.Context, cfg *s3Config, key, mimeType string, paths []string, size int64) error {
	return s.s3PutObjectWithProgress(ctx, cfg, key, mimeType, paths, size, nil)
}

func (s *server) s3PutObjectWithProgress(ctx context.Context, cfg *s3Config, key, mimeType string, paths []string, size int64, onProgress func(int64, int64)) error {
	payloadHash, err := sha256HexFiles(paths)
	if err != nil {
		return err
	}
	r := newMultiFileReader(paths)
	defer r.Close()
	var body io.Reader = r
	if onProgress != nil {
		body = &storyProgressReader{r: r, total: size, cb: onProgress}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, cfg.objectURL(key).String(), body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", mimeType)
	cfg.sign(req, payloadHash)
	resp, err := cfg.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("qnap upload %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (s *server) s3GetObject(ctx context.Context, cfg *s3Config, key, rangeHeader string) (*http.Response, error) {
	emptyHash := sha256HexBytes(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.objectURL(key).String(), nil)
	if err != nil {
		return nil, err
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	cfg.sign(req, emptyHash)
	resp, err := cfg.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("qnap read %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

func (s *server) s3DeleteObject(ctx context.Context, cfg *s3Config, key string) error {
	emptyHash := sha256HexBytes(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, cfg.objectURL(key).String(), nil)
	if err != nil {
		return err
	}
	cfg.sign(req, emptyHash)
	resp, err := cfg.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("qnap delete %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// escapeS3Path percent-encodes each path segment but keeps the "/" separators.
func escapeS3Path(p string) string {
	p = strings.TrimPrefix(p, "/")
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// s3CopyObject performs a server-side S3 copy (no bytes through Go).
func (s *server) s3CopyObject(ctx context.Context, cfg *s3Config, sourceKey, destKey string) error {
	emptyHash := sha256HexBytes(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, cfg.objectURL(destKey).String(), nil)
	if err != nil {
		return err
	}
	req.ContentLength = 0
	copySource := "/" + cfg.bucket + "/" + escapeS3Path(sourceKey)
	req.Header.Set("x-amz-copy-source", copySource)
	cfg.signWith(req, emptyHash, map[string]string{"x-amz-copy-source": copySource})
	resp, err := cfg.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("qnap copy %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// s3PutBytes writes a small in-memory object (script/metadata).
func (s *server) s3PutBytes(ctx context.Context, cfg *s3Config, key, contentType string, data []byte) error {
	payloadHash := sha256HexBytes(data)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, cfg.objectURL(key).String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", contentType)
	cfg.sign(req, payloadHash)
	resp, err := cfg.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("qnap write %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (s *server) startStoryUploadCleanup(ctx context.Context) {
	go func() {
		s.cleanupStaleStoryUploads(ctx)
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.cleanupStaleStoryUploads(ctx)
			}
		}
	}()
	log.Printf("[story-upload] stale-upload cleanup started")
}

func (s *server) cleanupStaleStoryUploads(ctx context.Context) {
	cutoff := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body, _, err := s.doRest(reqCtx, "story_media", url.Values{
		"select":     {"id,storage_key,provider"},
		"status":     {"eq.uploading"},
		"updated_at": {"lt." + cutoff},
		"limit":      {"100"},
	})
	if err != nil {
		return
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) == 0 {
		return
	}
	for _, row := range rows {
		id := toStr(row["id"])
		if id == "" {
			continue
		}
		if err := s.restPatch(reqCtx, "story_media", "id=eq."+url.QueryEscape(id), map[string]any{
			"status":       "failed",
			"upload_error": "Upload did not complete (connection lost or tab closed). Remove it and upload the file again.",
		}); err == nil {
			log.Printf("[story-upload] marked stale upload failed media=%s", id)
		}
	}
}

func (s *server) handleStoryUploadStatus(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	mediaID := strings.TrimSpace(r.URL.Query().Get("mediaId"))
	uploadID := strings.TrimSpace(r.URL.Query().Get("uploadId"))
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	if mediaID != "" {
		row, err := s.storyMediaRow(ctx, mediaID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		if mediaReporterID(row) != actorID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your media"})
			return
		}
		parts := strings.Split(toStr(row["storage_key"]), "/")
		if len(parts) >= 4 {
			uploadID = parts[3]
		}
	}
	if uploadID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mediaId or uploadId is required"})
		return
	}
	root := storyUploadRoot()
	meta, err := readStoryUploadMeta(root, uploadID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "upload session has expired; remove the failed media and upload again"})
		return
	}
	if meta.ReporterID != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your upload"})
		return
	}
	chunk := int64(storyChunkSize())
	expectedParts := int((meta.Size + chunk - 1) / chunk)
	if expectedParts < 1 {
		expectedParts = 1
	}
	uploaded := make([]map[string]any, 0, expectedParts)
	var uploadedBytes int64
	for i := 0; i < expectedParts; i++ {
		st, err := os.Stat(partPath(root, uploadID, i))
		if err != nil {
			continue
		}
		uploaded = append(uploaded, map[string]any{"part": i, "bytes": st.Size()})
		uploadedBytes += st.Size()
	}
	uploadToken, _ := s.createStoryUploadToken(uploadID, meta.ReporterID, time.Now().UTC().Add(24*time.Hour))
	resp := map[string]any{
		"uploadId":      uploadID,
		"mediaId":       meta.MediaID,
		"storyId":       meta.StoryID,
		"filename":      meta.Filename,
		"size":          meta.Size,
		"mimeType":      meta.MimeType,
		"kind":          meta.Kind,
		"chunkSize":     chunk,
		"expectedParts": expectedParts,
		"uploadedBytes": uploadedBytes,
		"uploadedParts": uploaded,
		"complete":      uploadedBytes == meta.Size,
	}
	if uploadToken != "" {
		resp["uploadToken"] = uploadToken
		resp["partUrl"] = s.storyPublicAPIBase() + "/storyUploadPart"
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) storageDeleteObject(ctx context.Context, bucket, path string) error {
	storageURL := s.restURL
	if i := strings.Index(storageURL, "/rest/v1"); i >= 0 {
		storageURL = storageURL[:i]
	}
	u := storageURL + "/storage/v1/object/" + bucket + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("apikey", s.serviceKey)
	req.Header.Set("Authorization", "Bearer "+s.serviceKey)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("storage delete %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
