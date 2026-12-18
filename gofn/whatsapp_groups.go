package main

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"strings"
	"time"
)

type whatsAppGroupRoute struct {
	ID               string   `json:"id"`
	GroupJID         string   `json:"group_jid"`
	GroupName        string   `json:"group_name"`
	Platforms        []string `json:"platforms"`
	SendPitches      bool     `json:"send_pitches"`
	SendStories      bool     `json:"send_stories"`
	ReplaceStaffDMs  bool     `json:"replace_staff_dms"`
	AllowGroupReview bool     `json:"allow_group_review"`
	Enabled          bool     `json:"enabled"`
}

// normalizeWhatsAppTarget accepts either a WhatsApp group JID ("120363...@g.us")
// or a phone number, returning the canonical stored target, OpenWA chatId,
// whether it is a group, and whether it is valid.
func normalizeWhatsAppTarget(raw string) (target, chatID string, isGroup bool, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false, false
	}
	low := strings.ToLower(s)
	if strings.HasSuffix(low, "@g.us") {
		local := s[:len(s)-len("@g.us")]
		if len(local) < 5 || len(local) > 64 {
			return "", "", false, false
		}
		for _, r := range local {
			if (r < '0' || r > '9') && r != '-' {
				return "", "", false, false
			}
		}
		jid := local + "@g.us"
		return jid, jid, true, true
	}
	if strings.HasSuffix(low, "@c.us") {
		s = s[:len(s)-len("@c.us")]
	}
	phone, valid := normalizeWhatsAppPhone(s)
	if !valid {
		return "", "", false, false
	}
	return phone, phone + "@c.us", false, true
}

func isWhatsAppGroupJID(raw string) bool {
	_, _, isGroup, ok := normalizeWhatsAppTarget(raw)
	return ok && isGroup
}

// whatsAppGroupSenderPhone extracts the individual participant's phone number
// from a group webhook payload, ignoring the @g.us group chat ID.
func whatsAppGroupSenderPhone(data map[string]any) string {
	for _, key := range []string{"senderPhone", "author", "participant"} {
		val := strings.TrimSpace(toStr(data[key]))
		if val == "" || strings.HasSuffix(strings.ToLower(val), "@g.us") {
			continue
		}
		if i := strings.Index(val, "@"); i > 0 {
			val = val[:i]
		}
		if phone, ok := normalizeWhatsAppPhone(val); ok {
			return phone
		}
	}
	if contact, ok := data["contact"].(map[string]any); ok {
		if phone, ok := normalizeWhatsAppPhone(toStr(contact["number"])); ok {
			return phone
		}
	}
	from := strings.TrimSpace(toStr(data["from"]))
	if from != "" && !strings.HasSuffix(strings.ToLower(from), "@g.us") {
		if i := strings.Index(from, "@"); i > 0 {
			from = from[:i]
		}
		if phone, ok := normalizeWhatsAppPhone(from); ok {
			return phone
		}
	}
	return ""
}

func (r whatsAppGroupRoute) matchesAnyPlatform(platforms []string) bool {
	if !r.Enabled || len(r.Platforms) == 0 || len(platforms) == 0 {
		return false
	}
	want := map[string]bool{}
	for _, p := range r.Platforms {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "*" {
			return true
		}
		if p != "" {
			want[p] = true
		}
	}
	for _, p := range platforms {
		if want[strings.ToLower(strings.TrimSpace(p))] {
			return true
		}
	}
	return false
}

func (r whatsAppGroupRoute) matchesPlatform(platform string) bool {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		return false
	}
	for _, p := range r.Platforms {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "*" || p == platform {
			return true
		}
	}
	return false
}

// filterGroupRoutes selects the enabled group routes that match the given kind
// ("pitch" or "story") and platforms, and reports whether individual staff DMs
// should be suppressed (true only when every platform is covered by a route
// with replace_staff_dms=true).
func filterGroupRoutes(routes []whatsAppGroupRoute, kind string, platforms []string) ([]whatsAppGroupRoute, bool) {
	if len(routes) == 0 || len(platforms) == 0 {
		return nil, false
	}
	var matched []whatsAppGroupRoute
	coveredForReplace := map[string]bool{}
	for _, r := range routes {
		if !r.Enabled || !isWhatsAppGroupJID(r.GroupJID) {
			continue
		}
		if kind == "pitch" && !r.SendPitches {
			continue
		}
		if kind == "story" && !r.SendStories {
			continue
		}
		if !r.matchesAnyPlatform(platforms) {
			continue
		}
		matched = append(matched, r)
		if r.ReplaceStaffDMs {
			for _, p := range platforms {
				pl := strings.ToLower(strings.TrimSpace(p))
				if r.matchesPlatform(pl) {
					coveredForReplace[pl] = true
				}
			}
		}
	}
	if len(matched) == 0 {
		return nil, false
	}
	suppressStaff := true
	for _, p := range platforms {
		pl := strings.ToLower(strings.TrimSpace(p))
		if pl != "" && !coveredForReplace[pl] {
			suppressStaff = false
			break
		}
	}
	return matched, suppressStaff
}

func (s *server) loadWhatsAppGroupRoutes(ctx context.Context) []whatsAppGroupRoute {
	body, _, err := s.doRest(ctx, "whatsapp_group_routes", url.Values{
		"select":  {"id,group_jid,group_name,platforms,send_pitches,send_stories,replace_staff_dms,allow_group_review,enabled"},
		"enabled": {"eq.true"},
	})
	if err != nil {
		log.Printf("[whatsapp-groups] route query failed: %v", err)
		return nil
	}
	var routes []whatsAppGroupRoute
	if err := json.Unmarshal(body, &routes); err != nil {
		log.Printf("[whatsapp-groups] route decode failed: %v", err)
		return nil
	}
	return routes
}

func (s *server) matchingWhatsAppGroupRoutes(ctx context.Context, kind string, platforms []string) ([]whatsAppGroupRoute, bool) {
	routes := s.loadWhatsAppGroupRoutes(ctx)
	return filterGroupRoutes(routes, kind, platforms)
}

func (s *server) whatsAppReviewGroupRoute(ctx context.Context, chatID string) *whatsAppGroupRoute {
	jid, _, isGroup, ok := normalizeWhatsAppTarget(chatID)
	if !ok || !isGroup {
		return nil
	}
	for _, r := range s.loadWhatsAppGroupRoutes(ctx) {
		if r.Enabled && r.AllowGroupReview && strings.EqualFold(strings.TrimSpace(r.GroupJID), jid) {
			cp := r
			return &cp
		}
	}
	return nil
}

// sendGroupReviewReply replies directly inside the group quoting the editor's
// command message, falling back to whatsapp_outbox if the immediate reply fails.
func (s *server) sendGroupReviewReply(ctx context.Context, groupJID, sourceID, template, body string) {
	if s.wa != nil && strings.TrimSpace(sourceID) != "" {
		replyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := s.wa.replyText(replyCtx, groupJID, sourceID, body)
		cancel()
		if err == nil {
			return
		}
		log.Printf("[whatsapp-groups] direct reply failed group=%s: %v (falling back to outbox)", groupJID, err)
	}
	dedupe := template + ":group:" + sourceID
	if strings.TrimSpace(sourceID) == "" {
		dedupe = template + ":group:" + newUUID()
	}
	s.insertWhatsAppOutbox(ctx, "group", groupJID, groupJID, template, body, dedupe, map[string]any{
		"source":    "whatsapp",
		"group_jid": groupJID,
	})
}
