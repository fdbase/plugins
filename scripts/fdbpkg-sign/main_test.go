package main

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

func TestKeygenSignAndVerifyFormats(t *testing.T) {
	kp, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generateKeyPair: %v", err)
	}
	payload := []byte("{\"fdbase-extension.json\":\"deadbeef\"}\n")

	// Support 64-byte raw base64, 32-byte seed base64, PKCS#8 PEM, and base64-encoded PEM.
	raw64, err := base64.StdEncoding.DecodeString(kp.PrivateKeyB64)
	if err != nil || len(raw64) != 64 {
		t.Fatalf("expected 64-byte raw private key, got len=%d err=%v", len(raw64), err)
	}
	seed32B64 := base64.StdEncoding.EncodeToString(raw64[:32])
	pemB64 := base64.StdEncoding.EncodeToString([]byte(kp.PrivateKeyPEM))

	pub, err := parseEd25519PublicKey([]byte(kp.PublicKeyPEM))
	if err != nil {
		t.Fatalf("parseEd25519PublicKey PEM: %v", err)
	}
	pubFromB64, err := parseEd25519PublicKey([]byte(kp.PublicKeyB64))
	if err != nil {
		t.Fatalf("parseEd25519PublicKey b64: %v", err)
	}
	if string(pub) != string(pubFromB64) {
		t.Fatalf("public key mismatch between PEM and b64")
	}

	var firstSig []byte
	for name, rawKey := range map[string]string{
		"raw64_b64": kp.PrivateKeyB64,
		"seed32_b64": seed32B64,
		"pkcs8_pem": kp.PrivateKeyPEM,
		"pem_b64":   pemB64,
	} {
		priv, err := parseEd25519PrivateKey([]byte(rawKey))
		if err != nil {
			t.Fatalf("%s: parseEd25519PrivateKey: %v", name, err)
		}
		sigRaw, doc, err := signChecksumsDeterministic(payload, priv, "", time.Time{}, pub)
		if err != nil {
			t.Fatalf("%s: signChecksumsDeterministic: %v", name, err)
		}
		if doc.KeyID != kp.KeyID {
			t.Fatalf("%s: key_id=%q want %q", name, doc.KeyID, kp.KeyID)
		}
		if doc.SignedAt != "1970-01-01T00:00:00Z" {
			t.Fatalf("%s: signed_at=%q want epoch", name, doc.SignedAt)
		}
		if firstSig == nil {
			firstSig = sigRaw
		} else if string(firstSig) != string(sigRaw) {
			t.Fatalf("%s: signature output not deterministic across key encodings", name)
		}

		verifiedDoc, err := verifyChecksumsSignature(payload, sigRaw, pub)
		if err != nil {
			t.Fatalf("%s: verifyChecksumsSignature: %v", name, err)
		}
		if verifiedDoc.KeyID != kp.KeyID {
			t.Fatalf("%s: verified key_id=%q want %q", name, verifiedDoc.KeyID, kp.KeyID)
		}
	}

	// Tampered payload must fail verification.
	if _, err := verifyChecksumsSignature([]byte("{\"tampered\":\"1\"}\n"), firstSig, pub); err == nil {
		t.Fatalf("expected tampered payload to fail signature verification")
	}

	// Wrong public key must fail verification.
	other, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generate other keypair: %v", err)
	}
	otherPub, _ := parseEd25519PublicKey([]byte(other.PublicKeyB64))
	if _, err := verifyChecksumsSignature(payload, firstSig, otherPub); err == nil {
		t.Fatalf("expected wrong public key to fail signature verification")
	}

	// Verify canonical JSON shape matches fitout.SignatureDocument.
	var parsed map[string]string
	if err := json.Unmarshal(firstSig, &parsed); err != nil {
		t.Fatalf("unmarshal signature json: %v", err)
	}
	if parsed["algorithm"] != "ed25519" || parsed["key_id"] != kp.KeyID {
		t.Fatalf("unexpected signature document: %+v", parsed)
	}
}
