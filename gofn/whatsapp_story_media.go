package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (s *server) startWhatsAppStoryMedia(ctx context.Context) {
	if s.wa == nil {
		return
	}
	interval := time.Duration(getenvInt64("WHATSAPP_STORY_MEDIA_INTERVAL_SECONDS", 5)) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	go func() {
		time.Sleep(2 * time.Second)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				workCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
				s.processWhatsAppStoryMedia(workCtx)
				cancel()
			}
		}
	}()
	log.Printf("[whatsapp-story] media worker started interval=%s", interval)
}

func (s *server) processWhatsAppStoryMedia(ctx context.Context) {
	if s.wa == nil || !s.whatsappStoryMediaMu.TryLock() {
		return
	}
	defer s.whatsappStoryMediaMu.Unlock()
	body, _, err := s.doRest(ctx, "whatsapp_story_media_jobs", url.Values{
		"select": {"*"},
		"status": {"eq.queued"},
		"order":  {"created_at.asc"},
		"limit":  {"3"},
	})
	if err != nil {
		return
	}
	var jobs []map[string]any
	if json.Unmarshal(body, &jobs) != nil {
		return
	}
	for _, job := range jobs {
		s.processWhatsAppStoryMediaJob(ctx, job)
	}
}

func (s *server) processWhatsAppStoryMediaJob(ctx context.Context, job map[string]any) {
	jobID := toStr(job["id"])
	mediaID := toStr(job["media_id"])
	storyID := toStr(job["story_id"])
	chatID := toStr(job["chat_id"])
	messageID := toStr(job["message_id"])
	if jobID == "" || mediaID == "" || messageID == "" {
		return
	}
	attempts := int(toFloat(job["attempts"])) + 1
	if err := s.restPatch(ctx, "whatsapp_story_media_jobs", "id=eq."+url.QueryEscape(jobID), map[string]any{
		"status": "downloading", "attempts": attempts,
	}); err != nil {
		return
	}
	mediaBody, _, err := s.doRest(ctx, "story_media", url.Values{
		"select": {"id,story_id,storage_key,original_filename,whatsapp_message_id"},
		"id":     {"eq." + mediaID},
		"limit":  {"1"},
	})
	if err != nil {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, "media row missing")
		return
	}
	var mediaRows []map[string]any
	if json.Unmarshal(mediaBody, &mediaRows) != nil || len(mediaRows) == 0 {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, "media row missing")
		return
	}
	media := mediaRows[0]
	key := toStr(media["storage_key"])
	original := toStr(media["original_filename"])
	if key == "" {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, "storage key missing")
		return
	}
	prog := s.getWhatsAppProgress("wa:" + mediaID)
	kindHint := "media"
	if k, ok := storyKindForMime(strings.TrimSpace(toStr(job["mimetype"]))); ok {
		kindHint = whatsAppMediaKindLabel(k)
	}
	prog.update(ctx, fmt.Sprintf("⏳ Downloading %s from WhatsApp...", kindHint), true)
	tmp, mimeFromOpenWA, size, err := s.wa.downloadMediaWithProgress(ctx, chatID, messageID, func(downloaded, total int64) {
		prog.update(ctx, formatWhatsAppTransferStatus("Downloading "+kindHint+" from WhatsApp", downloaded, total), false)
	})
	if err != nil {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, err.Error())
		return
	}
	defer os.Remove(tmp)
	mimeType := strings.TrimSpace(toStr(job["mimetype"]))
	if mimeFromOpenWA != "" && mimeFromOpenWA != "application/octet-stream" {
		mimeType = mimeFromOpenWA
	}
	if i := strings.Index(mimeType, ";"); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	kind, ok := storyKindForMime(mimeType)
	if !ok {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, "unsupported media type "+mimeType)
		return
	}
	kindLabel := whatsAppMediaKindLabel(kind)
	if storyVideoNeedsMoov(mimeType) {
		f, err := os.Open(tmp)
		if err != nil {
			s.failWhatsAppStoryMedia(ctx, jobID, mediaID, err.Error())
			return
		}
		ok := storyMP4HasMoovReader(f)
		_ = f.Close()
		if !ok {
			s.failWhatsAppStoryMedia(ctx, jobID, mediaID, "video is incomplete or corrupted (missing moov atom)")
			return
		}
	}
	_ = s.restPatch(ctx, "whatsapp_story_media_jobs", "id=eq."+url.QueryEscape(jobID), map[string]any{"status": "storing"})
	prog.update(ctx, fmt.Sprintf("⏳ Saving %s (%s) to newsroom storage...", kindLabel, formatWhatsAppBytes(size)), true)
	provider, err := s.storeStoryObjectWithProgress(ctx, key, mimeType, []string{tmp}, size, func(uploaded, total int64) {
		prog.update(ctx, formatWhatsAppTransferStatus("Saving "+kindLabel+" to storage", uploaded, total), false)
	})
	if err != nil {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, "storage failed: "+err.Error())
		return
	}
	if original == "" {
		original = filepath.Base(key)
	}
	if _, err := s.restPatchCount(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID), map[string]any{
		"kind": kind, "provider": provider, "mime_type": mimeType, "size_bytes": size,
		"status": "ready", "original_filename": original, "upload_error": nil,
	}); err != nil {
		s.failWhatsAppStoryMedia(ctx, jobID, mediaID, err.Error())
		return
	}
	_ = s.restPatch(ctx, "whatsapp_story_media_jobs", "id=eq."+url.QueryEscape(jobID), map[string]any{
		"status": "ready", "finished_at": time.Now().UTC().Format(time.RFC3339), "last_error": nil,
	})
	log.Printf("[whatsapp-story] media ready story=%s media=%s %s %d bytes via %s", storyID, mediaID, mimeType, size, provider)
	if prog != nil {
		prog.finish(ctx,
			fmt.Sprintf("✅ %s attached (%s).\n\nSend more files/links, or reply DONE to review and submit.", kindLabel, formatWhatsAppBytes(size)),
			"story-wa-media-ready:"+mediaID, map[string]any{"step": "media", "story_id": storyID, "media_id": mediaID})
		s.clearWhatsAppProgress("wa:" + mediaID)
	}
}

func (s *server) failWhatsAppStoryMedia(ctx context.Context, jobID, mediaID, message string) {
	message = truncateWhatsAppText(message, 500)
	_ = s.restPatch(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID), map[string]any{
		"status": "failed", "upload_error": message,
	})
	_ = s.restPatch(ctx, "whatsapp_story_media_jobs", "id=eq."+url.QueryEscape(jobID), map[string]any{
		"status": "failed", "finished_at": time.Now().UTC().Format(time.RFC3339), "last_error": message,
	})
	log.Printf("[whatsapp-story] media failed job=%s media=%s: %s", jobID, mediaID, message)
	if prog := s.getWhatsAppProgress("wa:" + mediaID); prog != nil {
		prog.finish(ctx,
			fmt.Sprintf("❌ Could not attach media (%s).\n\nTry sending it again or paste a public link.", truncateWhatsAppText(message, 200)),
			"story-wa-media-failed:"+mediaID, map[string]any{"step": "media", "media_id": mediaID})
		s.clearWhatsAppProgress("wa:" + mediaID)
	}
}

func (s *server) handleWhatsAppStoryMedia(ctx context.Context, data map[string]any, idempotencyKey string) bool {
	media, ok := data["media"].(map[string]any)
	if !ok || len(media) == 0 {
		return false
	}
	if b, _ := data["fromMe"].(bool); b {
		return false
	}
	if b, _ := data["isGroup"].(bool); b {
		return false
	}
	phone := whatsAppSenderPhone(data)
	if phone == "" {
		return false
	}
	reporter, err := s.reporterByWhatsAppPhone(ctx, phone)
	if err != nil {
		return false
	}
	reporterID := toStr(reporter["id"])
	session := s.getWhatsAppStorySession(ctx, reporterID)
	step := ""
	if session != nil {
		step = toStr(session["step"])
	}
	if session == nil || (step != "media" && step != "confirm") {
		return false
	}
	if step == "confirm" {
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "media"})
	}
	sourceID := strings.TrimSpace(toStr(data["id"]))
	if sourceID == "" {
		sourceID = strings.TrimSpace(idempotencyKey)
	}
	if !s.claimWhatsAppInbound(ctx, sourceID, reporterID) {
		return true
	}
	mimeType := strings.ToLower(strings.TrimSpace(toStr(media["mimetype"])))
	if i := strings.Index(mimeType, ";"); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	kind, ok := storyKindForMime(mimeType)
	if !ok {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, toStr(reporter["phone"]), "story_flow",
			"Unsupported media type. Send jpg/png/webp, mp4/mov/webm, or mp3/wav/m4a/ogg.",
			"story-flow-media-type:"+sourceID, map[string]any{"step": "media"})
		return true
	}
	size := int64(toFloat(media["sizeBytes"]))
	if size > whatsAppStoryMediaMaxBytes() {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, toStr(reporter["phone"]), "story_flow",
			fmt.Sprintf("That file is over the %d MB WhatsApp limit. Use the app or a public media link instead.", whatsAppStoryMediaMaxBytes()>>20),
			"story-flow-media-size:"+sourceID, map[string]any{"step": "media"})
		return true
	}
	filename := sanitizeStoryFilename(toStr(media["filename"]))
	if filename == "upload" {
		ext := ".bin"
		switch kind {
		case "image":
			ext = ".jpg"
		case "video":
			ext = ".mp4"
		case "audio":
			ext = ".mp3"
		}
		filename = kind + "-" + time.Now().UTC().Format("20060102-150405") + ext
	}
	storyID := toStr(session["story_id"])
	if storyID == "" {
		return true
	}
	mediaID := newUUID()
	key := fmt.Sprintf("stories/whatsapp/%s/%s/%s", storyID, mediaID, filename)
	mediaRow := map[string]any{
		"id": mediaID, "story_id": storyID, "kind": kind, "provider": "whatsapp",
		"storage_key": key, "mime_type": mimeType, "size_bytes": size, "status": "downloading",
		"original_filename": filename, "whatsapp_message_id": sourceID,
	}
	if err := s.restPostRow(ctx, "story_media", mediaRow); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			log.Printf("[whatsapp-story] media row failed: %v", err)
		}
		return true
	}
	job := map[string]any{
		"story_id": storyID, "media_id": mediaID, "chat_id": toStr(data["chatId"]),
		"message_id": sourceID, "mimetype": mimeType, "filename": filename, "size_bytes": size,
		"status": "queued",
	}
	if err := s.restPostRow(ctx, "whatsapp_story_media_jobs", job); err != nil {
		_ = s.restDelete(ctx, "story_media", "id=eq."+url.QueryEscape(mediaID))
		log.Printf("[whatsapp-story] media job failed: %v", err)
		return true
	}
	count := int(toFloat(session["media_count"])) + 1
	_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"media_count": count})
	reporterPhone := toStr(reporter["phone"])
	kindLabel := whatsAppMediaKindLabel(kind)
	if s.startWhatsAppProgress(ctx, "wa:"+mediaID, reporterID, storyID, reporterPhone,
		fmt.Sprintf("⏳ %s received (%d) — starting upload...", kindLabel, count),
		"story-flow-media:"+sourceID) == nil {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, reporterPhone, "story_flow",
			fmt.Sprintf("Media received (%d). Processing… Send more or reply DONE when finished.", count),
			"story-flow-media:"+sourceID, map[string]any{"step": "media", "media_id": mediaID})
	}
	return true
}
