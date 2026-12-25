package main

import (
	"bytes"
	"crypto/ed25519"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	DeviceCardSchemaV1      = "fdbase.device-card/v1"
	DeviceCardTier1         = "tier1_declarative"
	DeviceCardCanonicalAlgo = "fdbase-canonical-json/v1"
	DeviceCardSigAlgo       = "ed25519"
	maxDeviceCardBytes      = 256 * 1024
)

//go:embed devices/*.json
var embeddedDeviceCardsFS embed.FS

var (
	uuidRe           = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	cardIDRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	forbiddenCardKey = map[string]bool{
		"firmware":        true,
		"firmware_bin":    true,
		"firmware_base64": true,
		"binary":          true,
		"executable":      true,
		"ota_image":       true,
		"private_key":     true,
		"signing_key":     true,
	}
)

// DeviceCard represents a Tier 1 pure declarative JSON hardware descriptor (zero firmware code).
type DeviceCard struct {
	SchemaVersion string               `json:"schema_version"`
	CardID        string               `json:"card_id"`
	Tier          string               `json:"tier"`
	License       string               `json:"license"`
	Vendor        string               `json:"vendor"`
	Model         string               `json:"model"`
	SourceType    string               `json:"source_type"`
	Description   map[string]string    `json:"description,omitempty"`
	BLE           *DeviceCardBLE       `json:"ble,omitempty"`
	Audio         DeviceCardAudio      `json:"audio"`
	Webhook       DeviceCardWebhook    `json:"webhook"`
	Signature     *DeviceCardSignature `json:"signature,omitempty"`
}

// DeviceCardBLE declares standard BLE GATT service and characteristic UUIDs.
type DeviceCardBLE struct {
	ServiceUUID                   string `json:"service_uuid"`
	AudioDataCharacteristicUUID   string `json:"audio_data_characteristic_uuid"`
	AudioCodecCharacteristicUUID  string `json:"audio_codec_characteristic_uuid"`
	BatteryServiceUUID            string `json:"battery_service_uuid,omitempty"`
	BatteryLevelCharacteristicUUID string `json:"battery_level_characteristic_uuid,omitempty"`
	PacketHeaderBytes             int    `json:"packet_header_bytes,omitempty"`
	MTUPreferred                  int    `json:"mtu_preferred,omitempty"`
}

// DeviceCardAudio declares supported audio codecs and envelope fingerprint format.
type DeviceCardAudio struct {
	DefaultCodec      string                `json:"default_codec"`
	ChannelLayout     string                `json:"channel_layout"`
	FingerprintFormat string                `json:"fingerprint_format,omitempty"`
	Codecs            []DeviceCardAudioSpec `json:"codecs"`
}

// DeviceCardAudioSpec declares one supported codec profile (e.g., Opus or PCM16).
type DeviceCardAudioSpec struct {
	ID              string `json:"id"`
	CodecID         int    `json:"codec_id"`
	Encoding        string `json:"encoding"`
	SampleRateHz    int    `json:"sample_rate_hz"`
	Channels        int    `json:"channels"`
	BitDepth        int    `json:"bit_depth,omitempty"`
	FrameDurationMS int    `json:"frame_duration_ms,omitempty"`
	BitrateBPS      int    `json:"bitrate_bps,omitempty"`
}

// DeviceCardWebhook declares webhook endpoints, security headers, and JSON field mappings.
type DeviceCardWebhook struct {
	MemoryEndpoint      string            `json:"memory_endpoint,omitempty"`
	TranscriptEndpoint  string            `json:"transcript_endpoint,omitempty"`
	AudioEndpoint       string            `json:"audio_endpoint,omitempty"`
	AuthModes           []string          `json:"auth_modes,omitempty"`
	SignatureHeaders    []string          `json:"signature_headers,omitempty"`
	TimestampHeader     string            `json:"timestamp_header,omitempty"`
	ReplayWindowSeconds int               `json:"replay_window_seconds,omitempty"`
	FieldMapping        map[string]string `json:"field_mapping"`
}

// DeviceCardSignature carries Ed25519 signature verification metadata (never private keys).
type DeviceCardSignature struct {
	Algorithm        string `json:"algorithm"`
	Canonicalization string `json:"canonicalization"`
	KeyID            string `json:"key_id"`
	PublicKey        string `json:"public_key,omitempty"`
	Value            string `json:"value,omitempty"`
	SignedAt         string `json:"signed_at,omitempty"`
	Note             string `json:"note,omitempty"`
}

// LoadedDeviceCard stores a parsed card along with its raw JSON and source origin.
type LoadedDeviceCard struct {
	Card       DeviceCard
	RawJSON    []byte
	Source     string
	CardDigest string
}

// DeviceCardVerification describes the schema and cryptographic verification result of a card.
type DeviceCardVerification struct {
	CardID          string   `json:"card_id"`
	SchemaVersion   string   `json:"schema_version"`
	SchemaValid     bool     `json:"schema_valid"`
	Signed          bool     `json:"signed"`
	SignatureValid  bool     `json:"signature_valid"`
	TrustedKey      bool     `json:"trusted_key"`
	Valid           bool     `json:"valid"`
	Status          string   `json:"status"` // "signed_verified" | "signed_untrusted_key" | "unsigned" | "invalid_signature" | "invalid_schema"
	CanonicalSHA256 string   `json:"canonical_sha256"`
	KeyID           string   `json:"key_id,omitempty"`
	PublicKeyHex    string   `json:"public_key_hex,omitempty"`
	Errors          []string `json:"errors,omitempty"`
}

// CanonicalizeDeviceCardJSON returns deterministic compact UTF-8 JSON with lexicographically sorted
// object keys and the top-level "signature" field omitted, suitable for Ed25519 signing/verification.
func CanonicalizeDeviceCardJSON(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(raw) > maxDeviceCardBytes {
		return nil, fmt.Errorf("device card size must be 1..%d bytes", maxDeviceCardBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("parse device card JSON: %w", err)
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return nil, errors.New("device card root must be a JSON object")
	}
	cleaned := make(map[string]any, len(obj))
	for k, v := range obj {
		if k == "signature" {
			continue
		}
		cleaned[k] = v
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, cleaned); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		s := strings.TrimSpace(val.String())
		if s == "" {
			return errors.New("empty JSON number")
		}
		buf.WriteString(s)
	case float64:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	case string:
		b, err := marshalJSONStringNoEscape(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, elem := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := marshalJSONStringNoEscape(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	}
	return nil
}

func marshalJSONStringNoEscape(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ValidateDeviceCardSchema validates that raw is a pure declarative Tier 1 device card
// containing zero firmware/binary blobs and valid BLE/audio/webhook metadata.
func ValidateDeviceCardSchema(raw []byte) (*DeviceCard, []string) {
	var errs []string
	if len(raw) == 0 || len(raw) > maxDeviceCardBytes {
		return nil, []string{fmt.Sprintf("device card size must be 1..%d bytes", maxDeviceCardBytes)}
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, []string{fmt.Sprintf("invalid JSON: %v", err)}
	}
	checkForbiddenCardKeys(generic, "", &errs)

	var card DeviceCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return nil, []string{fmt.Sprintf("decode device card: %v", err)}
	}
	if card.SchemaVersion != DeviceCardSchemaV1 {
		errs = append(errs, fmt.Sprintf("unsupported schema_version %q (want %q)", card.SchemaVersion, DeviceCardSchemaV1))
	}
	if !cardIDRe.MatchString(card.CardID) {
		errs = append(errs, fmt.Sprintf("invalid card_id %q", card.CardID))
	}
	if card.Tier != DeviceCardTier1 {
		errs = append(errs, fmt.Sprintf("tier must be %q, got %q", DeviceCardTier1, card.Tier))
	}
	if card.License != "Apache-2.0" {
		errs = append(errs, fmt.Sprintf("license must be Apache-2.0, got %q", card.License))
	}
	if strings.TrimSpace(card.Vendor) == "" {
		errs = append(errs, "vendor is required")
	}
	if strings.TrimSpace(card.Model) == "" {
		errs = append(errs, "model is required")
	}
	if card.SourceType != "omi_ble" && card.SourceType != "webhook" {
		errs = append(errs, fmt.Sprintf("source_type must be omi_ble or webhook, got %q", card.SourceType))
	}
	if card.BLE != nil {
		if !uuidRe.MatchString(card.BLE.ServiceUUID) {
			errs = append(errs, fmt.Sprintf("invalid ble.service_uuid %q", card.BLE.ServiceUUID))
		}
		if !uuidRe.MatchString(card.BLE.AudioDataCharacteristicUUID) {
			errs = append(errs, fmt.Sprintf("invalid ble.audio_data_characteristic_uuid %q", card.BLE.AudioDataCharacteristicUUID))
		}
		if !uuidRe.MatchString(card.BLE.AudioCodecCharacteristicUUID) {
			errs = append(errs, fmt.Sprintf("invalid ble.audio_codec_characteristic_uuid %q", card.BLE.AudioCodecCharacteristicUUID))
		}
		if card.BLE.BatteryServiceUUID != "" && !uuidRe.MatchString(card.BLE.BatteryServiceUUID) {
			errs = append(errs, fmt.Sprintf("invalid ble.battery_service_uuid %q", card.BLE.BatteryServiceUUID))
		}
		if card.BLE.BatteryLevelCharacteristicUUID != "" && !uuidRe.MatchString(card.BLE.BatteryLevelCharacteristicUUID) {
			errs = append(errs, fmt.Sprintf("invalid ble.battery_level_characteristic_uuid %q", card.BLE.BatteryLevelCharacteristicUUID))
		}
	}
	if len(card.Audio.Codecs) == 0 {
		errs = append(errs, "audio.codecs must declare at least one codec")
	} else {
		foundDefault := false
		for _, c := range card.Audio.Codecs {
			if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.Encoding) == "" {
				errs = append(errs, "every audio codec must have id and encoding")
			}
			if c.SampleRateHz < 8000 || c.SampleRateHz > 192000 {
				errs = append(errs, fmt.Sprintf("codec %q sample_rate_hz out of range: %d", c.ID, c.SampleRateHz))
			}
			if c.Channels < 1 || c.Channels > 8 {
				errs = append(errs, fmt.Sprintf("codec %q channels out of range: %d", c.ID, c.Channels))
			}
			if c.ID == card.Audio.DefaultCodec {
				foundDefault = true
			}
		}
		if !foundDefault {
			errs = append(errs, fmt.Sprintf("audio.default_codec %q not found in audio.codecs", card.Audio.DefaultCodec))
		}
	}
	if len(card.Webhook.FieldMapping) == 0 {
		errs = append(errs, "webhook.field_mapping must not be empty")
	}
	if card.Signature != nil {
		if card.Signature.Algorithm != "" && strings.ToLower(card.Signature.Algorithm) != DeviceCardSigAlgo {
			errs = append(errs, fmt.Sprintf("signature.algorithm must be %q, got %q", DeviceCardSigAlgo, card.Signature.Algorithm))
		}
		if card.Signature.Canonicalization != "" && card.Signature.Canonicalization != DeviceCardCanonicalAlgo {
			errs = append(errs, fmt.Sprintf("signature.canonicalization must be %q, got %q", DeviceCardCanonicalAlgo, card.Signature.Canonicalization))
		}
	}
	return &card, errs
}

func checkForbiddenCardKeys(obj map[string]any, prefix string, errs *[]string) {
	for k, v := range obj {
		lk := strings.ToLower(strings.TrimSpace(k))
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if forbiddenCardKey[lk] {
			*errs = append(*errs, fmt.Sprintf("forbidden Tier 1 device card field %q (zero firmware/private key redline)", path))
		}
		if sub, ok := v.(map[string]any); ok {
			checkForbiddenCardKeys(sub, path, errs)
		}
	}
}

// SignDeviceCardJSON signs a Tier 1 device card's canonical JSON using Ed25519 and returns the
// updated JSON document with the "signature" block populated.
func SignDeviceCardJSON(raw []byte, priv ed25519.PrivateKey, keyID string, signedAt time.Time) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid ed25519 private key length: got %d, want %d", len(priv), ed25519.PrivateKeySize)
	}
	if _, errs := ValidateDeviceCardSchema(raw); len(errs) > 0 {
		return nil, fmt.Errorf("cannot sign invalid device card: %s", strings.Join(errs, "; "))
	}
	canonical, err := CanonicalizeDeviceCardJSON(raw)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(priv, canonical)
	pub := priv.Public().(ed25519.PublicKey)

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if strings.TrimSpace(keyID) == "" {
		keyID = "fdbase-device-cards-v1"
	}
	if signedAt.IsZero() {
		signedAt = time.Now().UTC()
	}
	doc["signature"] = DeviceCardSignature{
		Algorithm:        DeviceCardSigAlgo,
		Canonicalization: DeviceCardCanonicalAlgo,
		KeyID:            keyID,
		PublicKey:        hex.EncodeToString(pub),
		Value:            base64.StdEncoding.EncodeToString(sig),
		SignedAt:         signedAt.UTC().Format(time.RFC3339),
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ParseEd25519PublicKey decodes a 32-byte Ed25519 public key from lowercase/uppercase hex or base64.
func ParseEd25519PublicKey(encoded string) (ed25519.PublicKey, error) {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return nil, errors.New("empty ed25519 public key")
	}
	if len(s) == ed25519.PublicKeySize*2 {
		if raw, err := hex.DecodeString(s); err == nil && len(raw) == ed25519.PublicKeySize {
			return ed25519.PublicKey(raw), nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if raw, err := enc.DecodeString(s); err == nil && len(raw) == ed25519.PublicKeySize {
			return ed25519.PublicKey(raw), nil
		}
	}
	return nil, errors.New("invalid ed25519 public key: expected 32-byte hex or base64")
}

// ParseEd25519Signature decodes a 64-byte Ed25519 signature from base64 or hex.
func ParseEd25519Signature(encoded string) ([]byte, error) {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return nil, errors.New("empty ed25519 signature")
	}
	if len(s) == ed25519.SignatureSize*2 {
		if raw, err := hex.DecodeString(s); err == nil && len(raw) == ed25519.SignatureSize {
			return raw, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if raw, err := enc.DecodeString(s); err == nil && len(raw) == ed25519.SignatureSize {
			return raw, nil
		}
	}
	return nil, errors.New("invalid ed25519 signature: expected 64-byte base64 or hex")
}

// VerifyDeviceCardJSON validates a Tier 1 device card's schema and verifies its Ed25519 signature
// over canonical JSON.
//
// When explicitPubKey is supplied, verification checks that key directly (and sets TrustedKey=true
// when explicitPubKey is non-empty or matches trustedKeys). When explicitPubKey is nil, the verifier
// checks trustedKeys first, then falls back to the card's embedded signature.public_key (setting
// TrustedKey=false if that key is not in trustedKeys).
func VerifyDeviceCardJSON(raw []byte, trustedKeys []ed25519.PublicKey, explicitPubKey ed25519.PublicKey) *DeviceCardVerification {
	res := &DeviceCardVerification{}
	card, schemaErrs := ValidateDeviceCardSchema(raw)
	if card != nil {
		res.CardID = card.CardID
		res.SchemaVersion = card.SchemaVersion
		if card.Signature != nil {
			res.KeyID = card.Signature.KeyID
		}
	}
	canonical, canErr := CanonicalizeDeviceCardJSON(raw)
	if canErr != nil {
		schemaErrs = append(schemaErrs, canErr.Error())
	} else {
		res.CanonicalSHA256 = ComputeSHA256Hex(canonical)
	}
	if len(schemaErrs) > 0 {
		res.Errors = schemaErrs
		res.Status = "invalid_schema"
		return res
	}
	res.SchemaValid = true

	if card.Signature == nil || strings.TrimSpace(card.Signature.Value) == "" {
		res.Status = "unsigned"
		return res
	}
	res.Signed = true

	sigBytes, err := ParseEd25519Signature(card.Signature.Value)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		res.Status = "invalid_signature"
		return res
	}

	// Determine candidate public key(s).
	if len(explicitPubKey) == ed25519.PublicKeySize {
		res.PublicKeyHex = hex.EncodeToString(explicitPubKey)
		if ed25519.Verify(explicitPubKey, canonical, sigBytes) {
			res.SignatureValid = true
			res.TrustedKey = true
			res.Valid = true
			res.Status = "signed_verified"
			return res
		}
		res.Errors = append(res.Errors, "ed25519 signature mismatch for supplied public key")
		res.Status = "invalid_signature"
		return res
	}

	var embeddedKey ed25519.PublicKey
	if strings.TrimSpace(card.Signature.PublicKey) != "" {
		k, parseErr := ParseEd25519PublicKey(card.Signature.PublicKey)
		if parseErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("signature.public_key: %v", parseErr))
			res.Status = "invalid_signature"
			return res
		}
		embeddedKey = k
		res.PublicKeyHex = hex.EncodeToString(embeddedKey)
	}

	for _, tk := range trustedKeys {
		if len(tk) != ed25519.PublicKeySize {
			continue
		}
		if ed25519.Verify(tk, canonical, sigBytes) {
			res.SignatureValid = true
			res.TrustedKey = true
			res.Valid = true
			res.PublicKeyHex = hex.EncodeToString(tk)
			res.Status = "signed_verified"
			return res
		}
	}

	if len(embeddedKey) == ed25519.PublicKeySize {
		if ed25519.Verify(embeddedKey, canonical, sigBytes) {
			res.SignatureValid = true
			res.TrustedKey = false
			res.Valid = false
			res.Status = "signed_untrusted_key"
			return res
		}
	}

	res.Errors = append(res.Errors, "ed25519 signature verification failed")
	res.Status = "invalid_signature"
	return res
}

// DeviceCardRegistry holds embedded official device cards and optional external JSON cards.
type DeviceCardRegistry struct {
	cards       map[string]*LoadedDeviceCard
	trustedKeys []ed25519.PublicKey
}

// NewDeviceCardRegistry loads embedded official device cards and any extra JSON files in extraDir.
func NewDeviceCardRegistry(extraDir string, trustedKeyStrings []string) (*DeviceCardRegistry, error) {
	reg := &DeviceCardRegistry{
		cards: make(map[string]*LoadedDeviceCard),
	}
	for _, rawKey := range trustedKeyStrings {
		if strings.TrimSpace(rawKey) == "" {
			continue
		}
		pk, err := ParseEd25519PublicKey(rawKey)
		if err != nil {
			return nil, fmt.Errorf("parse trusted device card public key: %w", err)
		}
		reg.trustedKeys = append(reg.trustedKeys, pk)
	}

	err := fs.WalkDir(embeddedDeviceCardsFS, "devices", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(p), ".json") {
			return walkErr
		}
		raw, err := embeddedDeviceCardsFS.ReadFile(p)
		if err != nil {
			return err
		}
		return reg.registerRaw(raw, "embedded:"+p)
	})
	if err != nil {
		return nil, fmt.Errorf("load embedded device cards: %w", err)
	}

	if dir := strings.TrimSpace(extraDir); dir != "" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read device_cards_dir %q: %w", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".json") {
				continue
			}
			full := filepath.Join(dir, ent.Name())
			info, statErr := ent.Info()
			if statErr != nil || info.Size() <= 0 || info.Size() > maxDeviceCardBytes {
				return nil, fmt.Errorf("device card %q exceeds max size (%d bytes)", ent.Name(), maxDeviceCardBytes)
			}
			raw, readErr := os.ReadFile(full)
			if readErr != nil {
				return nil, readErr
			}
			if err := reg.registerRaw(raw, "file:"+ent.Name()); err != nil {
				return nil, fmt.Errorf("load device card %q: %w", ent.Name(), err)
			}
		}
	}

	return reg, nil
}

func (r *DeviceCardRegistry) registerRaw(raw []byte, source string) error {
	card, errs := ValidateDeviceCardSchema(raw)
	if len(errs) > 0 {
		return fmt.Errorf("invalid device card (%s): %s", source, strings.Join(errs, "; "))
	}
	canonical, err := CanonicalizeDeviceCardJSON(raw)
	if err != nil {
		return err
	}
	copied := make([]byte, len(raw))
	copy(copied, raw)
	r.cards[card.CardID] = &LoadedDeviceCard{
		Card:       *card,
		RawJSON:    copied,
		Source:     source,
		CardDigest: ComputeSHA256Hex(canonical),
	}
	return nil
}

// Get returns a loaded device card by card_id.
func (r *DeviceCardRegistry) Get(cardID string) (*LoadedDeviceCard, bool) {
	c, ok := r.cards[strings.TrimSpace(cardID)]
	return c, ok
}

// Count returns the number of loaded device cards.
func (r *DeviceCardRegistry) Count() int {
	return len(r.cards)
}

// DeviceCardSummary is the safe read-only summary returned by webhook_ingest.list_device_cards.
type DeviceCardSummary struct {
	CardID           string             `json:"card_id"`
	SchemaVersion    string             `json:"schema_version"`
	Tier             string             `json:"tier"`
	License          string             `json:"license"`
	Vendor           string             `json:"vendor"`
	Model            string             `json:"model"`
	SourceType       string             `json:"source_type"`
	Source           string             `json:"source"`
	CanonicalSHA256  string             `json:"canonical_sha256"`
	SignatureStatus  string             `json:"signature_status"`
	BLE              *DeviceCardBLE     `json:"ble,omitempty"`
	Audio            DeviceCardAudio    `json:"audio"`
	WebhookEndpoints map[string]string  `json:"webhook_endpoints"`
}

// List returns all loaded device cards sorted deterministically by card_id.
func (r *DeviceCardRegistry) List() []DeviceCardSummary {
	ids := make([]string, 0, len(r.cards))
	for id := range r.cards {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]DeviceCardSummary, 0, len(ids))
	for _, id := range ids {
		loaded := r.cards[id]
		ver := VerifyDeviceCardJSON(loaded.RawJSON, r.trustedKeys, nil)
		eps := map[string]string{}
		if loaded.Card.Webhook.MemoryEndpoint != "" {
			eps["memory"] = loaded.Card.Webhook.MemoryEndpoint
		}
		if loaded.Card.Webhook.TranscriptEndpoint != "" {
			eps["transcript"] = loaded.Card.Webhook.TranscriptEndpoint
		}
		if loaded.Card.Webhook.AudioEndpoint != "" {
			eps["audio"] = loaded.Card.Webhook.AudioEndpoint
		}
		out = append(out, DeviceCardSummary{
			CardID:           loaded.Card.CardID,
			SchemaVersion:    loaded.Card.SchemaVersion,
			Tier:             loaded.Card.Tier,
			License:          loaded.Card.License,
			Vendor:           loaded.Card.Vendor,
			Model:            loaded.Card.Model,
			SourceType:       loaded.Card.SourceType,
			Source:           loaded.Source,
			CanonicalSHA256:  loaded.CardDigest,
			SignatureStatus:  ver.Status,
			BLE:              loaded.Card.BLE,
			Audio:            loaded.Card.Audio,
			WebhookEndpoints: eps,
		})
	}
	return out
}

// VerifyByID verifies a loaded card by its card_id.
func (r *DeviceCardRegistry) VerifyByID(cardID string, explicitPubKey ed25519.PublicKey) (*DeviceCardVerification, error) {
	loaded, ok := r.Get(cardID)
	if !ok {
		return nil, fmt.Errorf("device card %q not found", cardID)
	}
	return VerifyDeviceCardJSON(loaded.RawJSON, r.trustedKeys, explicitPubKey), nil
}

// VerifyRaw verifies an arbitrary device card JSON document using registry trusted keys or an explicit key.
func (r *DeviceCardRegistry) VerifyRaw(raw []byte, explicitPubKey ed25519.PublicKey) *DeviceCardVerification {
	return VerifyDeviceCardJSON(raw, r.trustedKeys, explicitPubKey)
}
