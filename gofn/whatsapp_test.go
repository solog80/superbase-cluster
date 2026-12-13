package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestNormalizeWhatsAppPhone(t *testing.T) {
	cases := map[string]string{
		"+256 772 123456": "256772123456",
		"0772123456":      "256772123456",
		"256772123456":    "256772123456",
		"772123456":       "256772123456",
	}
	for in, want := range cases {
		got, ok := normalizeWhatsAppPhone(in)
		if !ok || got != want {
			t.Fatalf("normalize %q = %q,%v want %q,true", in, got, ok, want)
		}
	}
	if _, ok := normalizeWhatsAppPhone("123"); ok {
		t.Fatal("expected short number to be rejected")
	}
}

func TestWhatsAppRecipientReady(t *testing.T) {
	row := map[string]any{
		"phone":                 "+256772123456",
		"whatsapp_alerts":       true,
		"whatsapp_opted_out_at": nil,
	}
	if !whatsAppRecipientReady(row) {
		t.Fatal("expected opted-in recipient to be ready")
	}
	row["whatsapp_opted_out_at"] = "2026-12-12T00:00:00Z"
	if whatsAppRecipientReady(row) {
		t.Fatal("expected opted-out recipient to be skipped")
	}
	row["whatsapp_opted_out_at"] = nil
	row["whatsapp_alerts"] = false
	if whatsAppRecipientReady(row) {
		t.Fatal("expected disabled recipient to be skipped")
	}
}

func TestVerifyOpenWASignature(t *testing.T) {
	raw := []byte(`{"event":"message.ack"}`)
	secret := "test-secret"
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(raw)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !verifyOpenWASignature(raw, sig, secret) {
		t.Fatal("expected valid signature")
	}
	if verifyOpenWASignature(raw, sig, "wrong") {
		t.Fatal("expected wrong secret to fail")
	}
	if verifyOpenWASignature(raw, "sha256=bad", secret) {
		t.Fatal("expected malformed signature to fail")
	}
}
