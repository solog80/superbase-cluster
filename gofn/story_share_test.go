package main

import (
	"testing"
	"time"
)

func TestStoryMediaAccessTokens(t *testing.T) {
	s := &server{serviceKey: "test-secret-key"}
	future := time.Now().Add(time.Hour)

	tok, err := s.createStoryShareToken("media-123", future)
	if err != nil {
		t.Fatalf("createStoryShareToken: %v", err)
	}
	id, allowDL, err := s.verifyStoryShareToken(tok)
	if err != nil || id != "media-123" || !allowDL {
		t.Fatalf("expected (media-123, true, nil), got (%q, %v, %v)", id, allowDL, err)
	}

	previewTok, err := s.createStoryMediaAccessToken("media-456", future, false)
	if err != nil {
		t.Fatalf("createStoryMediaAccessToken: %v", err)
	}
	id, allowDL, err = s.verifyStoryShareToken(previewTok)
	if err != nil || id != "media-456" || allowDL {
		t.Fatalf("expected (media-456, false, nil), got (%q, %v, %v)", id, allowDL, err)
	}

	expiredTok, err := s.createStoryShareToken("media-789", time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("expired token create: %v", err)
	}
	if _, _, err := s.verifyStoryShareToken(expiredTok); err == nil {
		t.Fatalf("expected expired token error")
	}
}

func TestStoryUploadTokens(t *testing.T) {
	s := &server{serviceKey: "test-secret-key"}
	future := time.Now().Add(time.Hour)

	tok, err := s.createStoryUploadToken("upload-abc", "reporter-1", future)
	if err != nil {
		t.Fatalf("createStoryUploadToken: %v", err)
	}
	rep, err := s.verifyStoryUploadToken(tok, "upload-abc")
	if err != nil || rep != "reporter-1" {
		t.Fatalf("expected (reporter-1, nil), got (%q, %v)", rep, err)
	}
	if _, err := s.verifyStoryUploadToken(tok, "upload-other"); err == nil {
		t.Fatalf("expected error for mismatched uploadId")
	}
	if _, _, err := s.verifyStoryShareToken(tok); err == nil {
		t.Fatalf("upload token must not verify as share token")
	}
	shareTok, _ := s.createStoryShareToken("upload-abc", future)
	if _, err := s.verifyStoryUploadToken(shareTok, "upload-abc"); err == nil {
		t.Fatalf("share token must not verify as upload token")
	}
}
