package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEmbeddedOmiDeviceCardSchemaAndZeroPrivateKey(t *testing.T) {
	reg, err := NewDeviceCardRegistry("", nil)
	if err != nil {
		t.Fatalf("NewDeviceCardRegistry failed: %v", err)
	}
	loaded, ok := reg.Get("omi-ble-v1")
	if !ok {
		t.Fatalf("expected embedded omi-ble-v1 device card to be loaded")
	}
	// Verify pure declarative Omi BLE GATT UUIDs, Opus/PCM16 codecs, and webhook mappings.
	if loaded.Card.SchemaVersion != DeviceCardSchemaV1 || loaded.Card.Tier != DeviceCardTier1 || loaded.Card.License != "Apache-2.0" {
		t.Fatalf("unexpected card header: %+v", loaded.Card)
	}
	if loaded.Card.BLE == nil || loaded.Card.BLE.ServiceUUID != "19b10000-e8f2-537e-4f6c-d104768a1214" {
		t.Fatalf("unexpected Omi BLE service UUID: %+v", loaded.Card.BLE)
	}
	if loaded.Card.BLE.AudioDataCharacteristicUUID != "19b10001-e8f2-537e-4f6c-d104768a1214" ||
		loaded.Card.BLE.AudioCodecCharacteristicUUID != "19b10002-e8f2-537e-4f6c-d104768a1214" {
		t.Fatalf("unexpected Omi BLE characteristic UUIDs: %+v", loaded.Card.BLE)
	}
	hasOpus, hasPCM16 := false, false
	for _, c := range loaded.Card.Audio.Codecs {
		if c.Encoding == "opus" {
			hasOpus = true
		}
		if c.Encoding == "pcm_s16le" {
			hasPCM16 = true
		}
	}
	if !hasOpus || !hasPCM16 {
		t.Fatalf("expected both opus and pcm_s16le codecs in omi-ble-v1, got %+v", loaded.Card.Audio.Codecs)
	}
	if loaded.Card.Webhook.MemoryEndpoint != "/webhooks/omi/memory" || loaded.Card.Webhook.TranscriptEndpoint != "/webhooks/omi/transcript" {
		t.Fatalf("unexpected webhook endpoints: %+v", loaded.Card.Webhook)
	}

	// Ensure repository card is unsigned and contains zero private key material.
	rawLower := strings.ToLower(string(loaded.RawJSON))
	if strings.Contains(rawLower, "begin private key") || strings.Contains(rawLower, "private_key") {
		t.Fatalf("device card must never contain private key material")
	}
	ver, err := reg.VerifyByID("omi-ble-v1", nil)
	if err != nil {
		t.Fatalf("VerifyByID failed: %v", err)
	}
	if !ver.SchemaValid || ver.Status != "unsigned" || len(ver.CanonicalSHA256) != 64 {
		t.Fatalf("unexpected verification for unsigned embedded card: %+v", ver)
	}
}

func TestDeviceCardEd25519SignVerifyAndTamperDetection(t *testing.T) {
	reg, err := NewDeviceCardRegistry("", nil)
	if err != nil {
		t.Fatalf("NewDeviceCardRegistry failed: %v", err)
	}
	loaded, _ := reg.Get("omi-ble-v1")

	// Generate an ephemeral test-only Ed25519 keypair (never committed to repo).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey failed: %v", err)
	}
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey other failed: %v", err)
	}

	signedJSON, err := SignDeviceCardJSON(loaded.RawJSON, priv, "test-key-v1", time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("SignDeviceCardJSON failed: %v", err)
	}

	// 1. Canonical JSON determinism: reformatting whitespace/key order must preserve identical canonical digest & valid sig.
	var reparsed map[string]any
	if err := json.Unmarshal(signedJSON, &reparsed); err != nil {
		t.Fatalf("unmarshal signedJSON: %v", err)
	}
	compactReencoded, err := json.Marshal(reparsed)
	if err != nil {
		t.Fatalf("marshal compact: %v", err)
	}
	can1, err := CanonicalizeDeviceCardJSON(signedJSON)
	if err != nil {
		t.Fatalf("canonicalize 1: %v", err)
	}
	can2, err := CanonicalizeDeviceCardJSON(compactReencoded)
	if err != nil {
		t.Fatalf("canonicalize 2: %v", err)
	}
	if !bytes.Equal(can1, can2) {
		t.Fatalf("canonical JSON must be invariant to formatting/key order")
	}

	// 2. Verify with trusted key -> signed_verified.
	verTrusted := VerifyDeviceCardJSON(compactReencoded, []ed25519.PublicKey{pub}, nil)
	if !verTrusted.Valid || !verTrusted.SignatureValid || !verTrusted.TrustedKey || verTrusted.Status != "signed_verified" {
		t.Fatalf("expected signed_verified with trusted key, got %+v", verTrusted)
	}

	// 3. Verify without trusted key -> signature mathematically valid, but flagged untrusted.
	verUntrusted := VerifyDeviceCardJSON(signedJSON, nil, nil)
	if verUntrusted.Valid || !verUntrusted.SignatureValid || verUntrusted.TrustedKey || verUntrusted.Status != "signed_untrusted_key" {
		t.Fatalf("expected signed_untrusted_key without trusted key list, got %+v", verUntrusted)
	}

	// 4. Verify with wrong explicit key -> invalid_signature.
	verWrongKey := VerifyDeviceCardJSON(signedJSON, nil, otherPub)
	if verWrongKey.Valid || verWrongKey.SignatureValid || verWrongKey.Status != "invalid_signature" {
		t.Fatalf("expected invalid_signature with wrong key, got %+v", verWrongKey)
	}

	// 5. Tamper detection: alter BLE UUID by 1 char -> MUST fail verification.
	tampered := bytes.Replace(signedJSON, []byte("19b10001-e8f2-537e-4f6c-d104768a1214"), []byte("19b10009-e8f2-537e-4f6c-d104768a1214"), 1)
	if bytes.Equal(tampered, signedJSON) {
		t.Fatal("failed to tamper test card")
	}
	verTampered := VerifyDeviceCardJSON(tampered, []ed25519.PublicKey{pub}, nil)
	if verTampered.Valid || verTampered.SignatureValid || verTampered.Status != "invalid_signature" {
		t.Fatalf("expected tampered card to fail verification, got %+v", verTampered)
	}

	// 6. Forbidden firmware / private_key field must be rejected by schema validation.
	forbiddenCard := bytes.Replace(loaded.RawJSON, []byte(`"license": "Apache-2.0",`), []byte(`"license": "Apache-2.0", "firmware_bin": "AAAA",`), 1)
	verForbidden := VerifyDeviceCardJSON(forbiddenCard, nil, nil)
	if verForbidden.SchemaValid || verForbidden.Status != "invalid_schema" {
		t.Fatalf("expected forbidden firmware_bin field to fail schema validation, got %+v", verForbidden)
	}

	// 7. Load signed card from external directory with trusted key configured.
	tmpDir := t.TempDir()
	customCard := bytes.Replace(loaded.RawJSON, []byte(`"omi-ble-v1"`), []byte(`"omi-custom-v1"`), 1)
	signedCustom, err := SignDeviceCardJSON(customCard, priv, "custom-key", time.Now().UTC())
	if err != nil {
		t.Fatalf("sign custom card: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "omi-custom-v1.json"), signedCustom, 0o600); err != nil {
		t.Fatalf("write custom card: %v", err)
	}
	reg2, err := NewDeviceCardRegistry(tmpDir, []string{hex.EncodeToString(pub)})
	if err != nil {
		t.Fatalf("NewDeviceCardRegistry with extraDir failed: %v", err)
	}
	if reg2.Count() != 2 {
		t.Fatalf("expected 2 device cards loaded, got %d", reg2.Count())
	}
	verCustom, err := reg2.VerifyByID("omi-custom-v1", nil)
	if err != nil || !verCustom.Valid || verCustom.Status != "signed_verified" {
		t.Fatalf("expected custom signed card verified, got ver=%+v err=%v", verCustom, err)
	}
}
