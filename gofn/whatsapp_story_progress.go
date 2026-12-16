package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

const (
	whatsAppProgressMinInterval = 4 * time.Second
	whatsAppEditWindowLimit     = 14 * time.Minute
)

// whatsAppProgressMessage manages a single WhatsApp message that is edited in
// place as a link download or media upload progresses, falling back to the
// normal WhatsApp outbox if sending or editing fails (or exceeds WhatsApp's
// 15-minute edit window).
type whatsAppProgressMessage struct {
	mu         sync.Mutex
	s          *server
	reporterID string
	storyID    string
	phone      string
	messageID  string
	sentAt     time.Time
	lastEditAt time.Time
	lastText   string
	editFailed bool
}

func formatWhatsAppBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.0f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatWhatsAppProgressBar(pct int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := pct / 10
	if filled > 10 {
		filled = 10
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", 10-filled) + fmt.Sprintf("] %d%%", pct)
}

func formatWhatsAppTransferStatus(action string, done, total int64) string {
	if total > 0 {
		pct := int(done * 100 / total)
		if pct > 99 && done < total {
			pct = 99
		}
		if pct > 100 {
			pct = 100
		}
		return fmt.Sprintf("⏳ %s...\n%s (%s / %s)", action, formatWhatsAppProgressBar(pct), formatWhatsAppBytes(done), formatWhatsAppBytes(total))
	}
	if done > 0 {
		return fmt.Sprintf("⏳ %s... %s", action, formatWhatsAppBytes(done))
	}
	return fmt.Sprintf("⏳ %s...", action)
}

func whatsAppMediaKindLabel(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "video":
		return "Video"
	case "audio":
		return "Audio"
	case "image":
		return "Image"
	default:
		return "Media"
	}
}

func (s *server) startWhatsAppProgress(ctx context.Context, key, reporterID, storyID, phone, initialText, idempotencyKey string) *whatsAppProgressMessage {
	if s.wa == nil || phone == "" || strings.TrimSpace(initialText) == "" {
		return nil
	}
	sendCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	msgID, err := s.wa.sendText(sendCtx, phone, initialText, idempotencyKey)
	if err != nil || msgID == "" {
		if err != nil {
			log.Printf("[whatsapp-progress] initial send key=%s failed: %v", key, err)
		}
		return nil
	}
	now := time.Now()
	p := &whatsAppProgressMessage{
		s:          s,
		reporterID: reporterID,
		storyID:    storyID,
		phone:      phone,
		messageID:  msgID,
		sentAt:     now,
		lastEditAt: now,
		lastText:   initialText,
	}
	s.waProgressMu.Lock()
	if s.waProgressMsgs == nil {
		s.waProgressMsgs = map[string]*whatsAppProgressMessage{}
	}
	// Prune any abandoned entries older than 45 minutes.
	for k, existing := range s.waProgressMsgs {
		if existing == nil || now.Sub(existing.sentAt) > 45*time.Minute {
			delete(s.waProgressMsgs, k)
		}
	}
	s.waProgressMsgs[key] = p
	s.waProgressMu.Unlock()
	return p
}

func (s *server) getWhatsAppProgress(key string) *whatsAppProgressMessage {
	s.waProgressMu.Lock()
	defer s.waProgressMu.Unlock()
	if s.waProgressMsgs == nil {
		return nil
	}
	return s.waProgressMsgs[key]
}

func (s *server) clearWhatsAppProgress(key string) {
	s.waProgressMu.Lock()
	defer s.waProgressMu.Unlock()
	delete(s.waProgressMsgs, key)
}

func (s *server) ensureWhatsAppProgressForStory(ctx context.Context, key, reporterID, storyID, initialText, idempotencyKey string) *whatsAppProgressMessage {
	if existing := s.getWhatsAppProgress(key); existing != nil {
		return existing
	}
	if s.wa == nil || reporterID == "" || storyID == "" {
		return nil
	}
	session := s.getWhatsAppStorySession(ctx, reporterID)
	if session == nil || toStr(session["story_id"]) != storyID {
		return nil
	}
	phone := toStr(session["phone"])
	if phone == "" {
		return nil
	}
	return s.startWhatsAppProgress(ctx, key, reporterID, storyID, phone, initialText, idempotencyKey)
}

func (p *whatsAppProgressMessage) update(ctx context.Context, text string, force bool) {
	if p == nil || p.s == nil || p.s.wa == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	p.mu.Lock()
	if p.messageID == "" || p.editFailed || time.Since(p.sentAt) >= whatsAppEditWindowLimit {
		p.mu.Unlock()
		return
	}
	if text == p.lastText {
		p.mu.Unlock()
		return
	}
	if !force && time.Since(p.lastEditAt) < whatsAppProgressMinInterval {
		p.mu.Unlock()
		return
	}
	phone := p.phone
	msgID := p.messageID
	p.lastEditAt = time.Now()
	p.lastText = text
	p.mu.Unlock()

	editCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := p.s.wa.editText(editCtx, phone, msgID, text); err != nil {
		log.Printf("[whatsapp-progress] edit failed msg=%s: %v", msgID, err)
		if e, ok := err.(*openWAError); ok && e.permanent() {
			p.mu.Lock()
			p.editFailed = true
			p.mu.Unlock()
		}
	}
}

// finish tries to edit the live progress message in place with finalText.
// If the edit fails or the edit window expired, it falls back to inserting an
// outbox message so the reporter always receives the final status.
func (p *whatsAppProgressMessage) finish(ctx context.Context, finalText, fallbackKey string, meta map[string]any) bool {
	if p == nil || p.s == nil || p.s.wa == nil {
		return false
	}
	finalText = strings.TrimSpace(finalText)
	if finalText == "" {
		return false
	}
	p.mu.Lock()
	phone := p.phone
	msgID := p.messageID
	reporterID := p.reporterID
	canEdit := msgID != "" && !p.editFailed && time.Since(p.sentAt) < whatsAppEditWindowLimit
	p.mu.Unlock()

	if canEdit {
		editCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := p.s.wa.editText(editCtx, phone, msgID, finalText)
		cancel()
		if err == nil {
			return true
		}
		log.Printf("[whatsapp-progress] final edit failed msg=%s (falling back to outbox): %v", msgID, err)
	}
	if reporterID != "" && phone != "" && fallbackKey != "" {
		p.s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow", finalText, fallbackKey, meta)
		return true
	}
	return false
}
