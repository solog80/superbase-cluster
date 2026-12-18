package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestWhatsAppFilePitchCommand(t *testing.T) {
	for _, msg := range []string{"FILE", "file", "  START ", "@file", "#start"} {
		if !isWhatsAppFilePitchCommand(msg) {
			t.Fatalf("expected %q to match file pitch command", msg)
		}
	}
	for _, msg := range []string{"file this later", "starting now", "@story", "hello"} {
		if isWhatsAppFilePitchCommand(msg) {
			t.Fatalf("did not expect %q to match file pitch command", msg)
		}
	}
}

func TestIsConvertiblePitchStatus(t *testing.T) {
	for _, st := range []string{"approved", "assigned", "accepted", " APPROVED "} {
		if !isConvertiblePitchStatus(st) {
			t.Fatalf("expected status %q to be convertible", st)
		}
	}
	for _, st := range []string{"pending", "rejected", "converted", "cancelled", ""} {
		if isConvertiblePitchStatus(st) {
			t.Fatalf("did not expect status %q to be convertible", st)
		}
	}
}

func TestFormatWhatsAppPitchPickerAndOptions(t *testing.T) {
	opts := []whatsAppPitchOption{
		{ID: "p1", Title: "Wakiso Road Works", Platforms: []string{"tv", "radio"}},
		{ID: "p2", Title: "Kampala Market Update", Platforms: []string{"website"}},
	}
	msg := formatWhatsAppPitchPicker(opts, true)
	for _, want := range []string{
		"Salt Media News Desk",
		"1. Wakiso Road Works (TV, Radio)",
		"2. Kampala Market Update (Website)",
		"0. New story (not from a pitch)",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("picker missing %q in:\n%s", want, msg)
		}
	}

	parsed := parseWhatsAppPitchOptions([]any{
		map[string]any{"id": "p1", "title": "Wakiso Road Works", "platforms": []any{"tv", "radio"}},
	})
	if len(parsed) != 1 || parsed[0].ID != "p1" || len(parsed[0].Platforms) != 2 {
		t.Fatalf("unexpected parsed options: %+v", parsed)
	}
}

func TestExtractWhatsAppMediaURLs(t *testing.T) {
	urls := extractWhatsAppMediaURLs("Here is the clip: https://drive.google.com/file/d/abc123/view?usp=sharing, thanks!")
	if len(urls) != 1 || urls[0] != "https://drive.google.com/file/d/abc123/view?usp=sharing" {
		t.Fatalf("unexpected urls: %+v", urls)
	}
	smashURLs := extractWhatsAppMediaURLs("https://fromsmash.com/ZHDFaKQn6e-dt")
	if len(smashURLs) != 1 || smashURLs[0] != "https://fromsmash.com/ZHDFaKQn6e-dt" {
		t.Fatalf("unexpected smash urls: %+v", smashURLs)
	}
	if got := extractWhatsAppMediaURLs("DONE"); len(got) != 0 {
		t.Fatalf("expected no urls for plain text, got %+v", got)
	}
}

func TestDetectStoryProviderFromSmash(t *testing.T) {
	if got := detectStoryProvider("https://fromsmash.com/ZHDFaKQn6e-dt"); got != "fromsmash" {
		t.Fatalf("expected fromsmash provider, got %q", got)
	}
	if got := storyProviderLabel("fromsmash"); got != "Smash" {
		t.Fatalf("expected Smash label, got %q", got)
	}
}

func TestFormatWhatsAppProgress(t *testing.T) {
	if got := formatWhatsAppProgressBar(0); got != "[░░░░░░░░░░] 0%" {
		t.Fatalf("unexpected 0%% bar: %q", got)
	}
	if got := formatWhatsAppProgressBar(42); got != "[████░░░░░░] 42%" {
		t.Fatalf("unexpected 42%% bar: %q", got)
	}
	if got := formatWhatsAppProgressBar(100); got != "[██████████] 100%" {
		t.Fatalf("unexpected 100%% bar: %q", got)
	}
	status := formatWhatsAppTransferStatus("Downloading from Smash", 128<<20, 305<<20)
	if !strings.Contains(status, "Downloading from Smash") || !strings.Contains(status, "128.0 MB / 305.0 MB") || !strings.Contains(status, "41%") {
		t.Fatalf("unexpected status: %q", status)
	}
	unknown := formatWhatsAppTransferStatus("Downloading from Smash", 45<<20, 0)
	if unknown != "⏳ Downloading from Smash... 45.0 MB" {
		t.Fatalf("unexpected unknown-total status: %q", unknown)
	}
}

func TestWhatsAppProgressEditFlow(t *testing.T) {
	var mu sync.Mutex
	var sends []map[string]any
	var edits []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/sessions/news/messages/send-text":
			sends = append(sends, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"messageId":"msg-123"}`))
		case "/sessions/news/messages/edit":
			edits = append(edits, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"messageId":"msg-123"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := &server{
		wa: &openWAClient{
			baseURL:   srv.URL,
			apiKey:    "test-key",
			sessionID: "news",
			client:    srv.Client(),
		},
	}
	ctx := context.Background()
	p := s.startWhatsAppProgress(ctx, "dl:job1", "rep1", "story1", "+256791115727", "⏳ Smash link queued", "key-1")
	if p == nil || p.messageID != "msg-123" {
		t.Fatalf("expected progress tracker with msg-123, got %+v", p)
	}
	// Non-forced update right away should be throttled.
	p.update(ctx, "⏳ Downloading... 10%", false)
	// Forced stage transition should edit immediately.
	p.update(ctx, "⏳ Saving to storage...", true)
	// Finish should edit in place.
	if !p.finish(ctx, "✅ Video attached!", "fallback-1", nil) {
		t.Fatalf("expected finish to succeed")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sends) != 1 {
		t.Fatalf("expected 1 send, got %d", len(sends))
	}
	if len(edits) != 2 {
		t.Fatalf("expected 2 edits (1 forced + 1 final, 1 throttled), got %d: %+v", len(edits), edits)
	}
	if edits[1]["chatId"] != "256791115727@c.us" || edits[1]["messageId"] != "msg-123" || edits[1]["body"] != "✅ Video attached!" {
		t.Fatalf("unexpected final edit payload: %+v", edits[1])
	}
}

func TestReviewAlertFormattingAndOpenWAActions(t *testing.T) {
	orig := "Salt Media News Desk\n\nNew pitch: Road Works\nStatus: Pending\n\nOpen: https://admin.saltmedia.ug/pitches\n\nReply APPROVED or DENIED to review.\nReply STOP to stop WhatsApp alerts."
	updated := formatReviewedPitchAlertBody(orig, "approved", "Solomon (Admin)", "", "19:22 EAT")
	if strings.Contains(updated, "Reply APPROVED or DENIED") || !strings.Contains(updated, "Status: Approved") || !strings.Contains(updated, "✅ Approved by Solomon (Admin) · 19:22 EAT") {
		t.Fatalf("unexpected pitch alert body:\n%s", updated)
	}
	// Re-formatting should not duplicate the Review status block.
	updated2 := formatReviewedPitchAlertBody(updated, "rejected", "Jane (Editor)", "Duplicate", "19:25 EAT")
	if strings.Count(updated2, "Review status:") != 1 || !strings.Contains(updated2, "❌ Denied by Jane (Editor)") {
		t.Fatalf("unexpected re-formatted pitch alert body:\n%s", updated2)
	}

	lines, emoji, remaining := formatStoryFilingStatusLines([]map[string]any{
		{"platform": "tv", "status": "verified", "submitted_at": "2026-12-16T10:00:00Z", "reviewed_by_name": "Solomon"},
		{"platform": "radio", "status": "pending", "submitted_at": "2026-12-16T10:00:00Z"},
	})
	if emoji != "👀" || len(lines) != 2 || len(remaining) != 1 || remaining[0] != "Radio" {
		t.Fatalf("unexpected partial story status: lines=%v emoji=%q remaining=%v", lines, emoji, remaining)
	}
	_, allEmoji, allRem := formatStoryFilingStatusLines([]map[string]any{
		{"platform": "tv", "status": "verified", "submitted_at": "2026-12-16T10:00:00Z", "reviewed_by_name": "Solomon"},
		{"platform": "radio", "status": "verified", "submitted_at": "2026-12-16T10:00:00Z", "reviewed_by_name": "Jane"},
	})
	if allEmoji != "✅" || len(allRem) != 0 {
		t.Fatalf("expected ✅ and 0 remaining, got %q / %v", allEmoji, allRem)
	}

	var mu sync.Mutex
	var gotReact, gotReply map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/sessions/news/messages/react":
			gotReact = body
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/sessions/news/messages/reply":
			gotReply = body
			_, _ = w.Write([]byte(`{"messageId":"reply-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wa := &openWAClient{baseURL: srv.URL, apiKey: "k", sessionID: "news", client: srv.Client()}
	if err := wa.reactMessage(context.Background(), "+256772000111", "alert-1", "✅"); err != nil {
		t.Fatalf("reactMessage failed: %v", err)
	}
	replyID, err := wa.replyText(context.Background(), "+256772000111", "alert-1", "✅ Approved by Solomon (Admin)")
	if err != nil || replyID != "reply-1" {
		t.Fatalf("replyText failed: id=%q err=%v", replyID, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotReact["chatId"] != "256772000111@c.us" || gotReact["messageId"] != "alert-1" || gotReact["emoji"] != "✅" {
		t.Fatalf("unexpected react payload: %+v", gotReact)
	}
	if gotReply["chatId"] != "256772000111@c.us" || gotReply["quotedMessageId"] != "alert-1" || gotReply["text"] != "✅ Approved by Solomon (Admin)" {
		t.Fatalf("unexpected reply payload: %+v", gotReply)
	}
}

func TestWhatsAppGroupTargetAndRouting(t *testing.T) {
	target, chatID, isGroup, ok := normalizeWhatsAppTarget("120363413615952129@g.us")
	if !ok || !isGroup || target != "120363413615952129@g.us" || chatID != "120363413615952129@g.us" {
		t.Fatalf("unexpected group target: target=%q chatID=%q isGroup=%v ok=%v", target, chatID, isGroup, ok)
	}
	target, chatID, isGroup, ok = normalizeWhatsAppTarget("+256772846163")
	if !ok || isGroup || target != "256772846163" || chatID != "256772846163@c.us" {
		t.Fatalf("unexpected phone target: target=%q chatID=%q isGroup=%v ok=%v", target, chatID, isGroup, ok)
	}
	if _, _, _, ok := normalizeWhatsAppTarget("bad group@g.us"); ok {
		t.Fatalf("expected invalid group JID to fail")
	}

	routes := []whatsAppGroupRoute{
		{
			GroupJID:         "120363413615952129@g.us",
			GroupName:        "SALT FM LIVE NEWS BROADCAST",
			Platforms:        []string{"live_radio"},
			SendPitches:      true,
			SendStories:      true,
			ReplaceStaffDMs:  false,
			AllowGroupReview: true,
			Enabled:          true,
		},
	}

	// Non-live_radio must NOT match.
	if m, sup := filterGroupRoutes(routes, "pitch", []string{"radio", "tv", "website"}); len(m) != 0 || sup {
		t.Fatalf("expected non-live_radio to not match, got %+v sup=%v", m, sup)
	}
	// live_radio MUST match, and with replace_staff_dms=false must keep DMs.
	if m, sup := filterGroupRoutes(routes, "pitch", []string{"live_radio"}); len(m) != 1 || sup {
		t.Fatalf("expected live_radio pitch to match without suppressing DMs, got %+v sup=%v", m, sup)
	}
	if m, sup := filterGroupRoutes(routes, "story", []string{"tv", "live_radio"}); len(m) != 1 || sup {
		t.Fatalf("expected tv+live_radio story to match group, got %+v sup=%v", m, sup)
	}

	// Verify openWAClient preserves @g.us chatId across sendText, editText, reactMessage, replyText.
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen[r.URL.Path] = toStr(body["chatId"])
		mu.Unlock()
		_, _ = w.Write([]byte(`{"messageId":"grp-msg-1"}`))
	}))
	defer srv.Close()

	wa := &openWAClient{baseURL: srv.URL, apiKey: "k", sessionID: "news", client: srv.Client()}
	gid := "120363413615952129@g.us"
	if _, err := wa.sendText(context.Background(), gid, "Live radio pitch", "k1"); err != nil {
		t.Fatalf("group sendText failed: %v", err)
	}
	if err := wa.editText(context.Background(), gid, "grp-msg-1", "Updated"); err != nil {
		t.Fatalf("group editText failed: %v", err)
	}
	if err := wa.reactMessage(context.Background(), gid, "grp-msg-1", "✅"); err != nil {
		t.Fatalf("group reactMessage failed: %v", err)
	}
	if _, err := wa.replyText(context.Background(), gid, "grp-msg-1", "Approved"); err != nil {
		t.Fatalf("group replyText failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{
		"/sessions/news/messages/send-text",
		"/sessions/news/messages/edit",
		"/sessions/news/messages/react",
		"/sessions/news/messages/reply",
	} {
		if seen[p] != gid {
			t.Fatalf("endpoint %s got chatId=%q want %q", p, seen[p], gid)
		}
	}

	// Group sender extraction should ignore @g.us and read author/senderPhone.
	if got := whatsAppGroupSenderPhone(map[string]any{"from": gid, "author": "256772111222@c.us"}); got != "256772111222" {
		t.Fatalf("unexpected group sender phone: %q", got)
	}
}
