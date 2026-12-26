package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const (
	checksumsFileName  = "checksums.json"
	signatureFileName  = "signature.ed25519"
	packageMetaFile    = "package.json"
	signatureAlgorithm = "ed25519"
)

// SignatureDocument matches fdbase/server/internal/ext/fitout.SignatureDocument byte-for-byte.
type SignatureDocument struct {
	Algorithm    string `json:"algorithm"`
	KeyID        string `json:"key_id"`
	SignatureB64 string `json:"signature_b64"`
	SignedAt     string `json:"signed_at"`
}

type keyPairOutput struct {
	KeyID         string `json:"key_id"`
	PublicKeyB64  string `json:"public_key_b64"`
	PrivateKeyB64 string `json:"private_key_b64"`
	PublicKeyPEM  string `json:"public_key_pem"`
	PrivateKeyPEM string `json:"private_key_pem"`
}

type packageMeta struct {
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Entrypoint string `json:"entrypoint"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "keygen":
		runKeygen()
	case "sign":
		runSign(os.Args[2:])
	case "verify":
		runVerify(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage:\n"+
		"  fdbpkg-sign keygen\n"+
		"  fdbpkg-sign sign -in checksums.json -out signature.ed25519 [-key-file path | -key-b64 b64] [-pubkey pub] [-key-id id] [-signed-at rfc3339]\n"+
		"  fdbpkg-sign verify -archive pkg.fdbpkg [-pubkey b64-or-pem-or-path] [-require-signature]\n")
}

func keyIDFromPublicKey(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

func generateKeyPair() (*keyPairOutput, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	spkiDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spkiDER})
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER})
	return &keyPairOutput{
		KeyID:         keyIDFromPublicKey(pub),
		PublicKeyB64:  base64.StdEncoding.EncodeToString(pub),
		PrivateKeyB64: base64.StdEncoding.EncodeToString(priv),
		PublicKeyPEM:  string(pubPEM),
		PrivateKeyPEM: string(privPEM),
	}, nil
}

func parseEd25519PrivateKey(raw []byte) (ed25519.PrivateKey, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, errors.New("empty private key")
	}
	// Normalize literal "\n" escapes from CI secrets.
	if strings.Contains(trimmed, "-----BEGIN ") {
		trimmed = strings.ReplaceAll(trimmed, `\n`, "\n")
	}
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS#8 PEM private key: %w", err)
		}
		priv, ok := parsed.(ed25519.PrivateKey)
		if !ok || len(priv) != ed25519.PrivateKeySize {
			return nil, errors.New("PEM key is not an Ed25519 private key")
		}
		return priv, nil
	}

	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("decode base64 private key: %w", err)
		}
	}
	// Support base64-encoded PKCS#8 PEM in CI secrets.
	if bytes.Contains(decoded, []byte("-----BEGIN ")) {
		return parseEd25519PrivateKey(decoded)
	}
	switch len(decoded) {
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(decoded), nil
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(decoded), nil
	default:
		if parsed, derErr := x509.ParsePKCS8PrivateKey(decoded); derErr == nil {
			if priv, ok := parsed.(ed25519.PrivateKey); ok && len(priv) == ed25519.PrivateKeySize {
				return priv, nil
			}
		}
		return nil, fmt.Errorf("ed25519 private key must be 32-byte seed, 64-byte key, or PKCS#8 PEM/DER (got %d bytes)", len(decoded))
	}
}

func parseEd25519PublicKey(raw []byte) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, errors.New("empty public key")
	}
	if strings.Contains(trimmed, "-----BEGIN ") {
		trimmed = strings.ReplaceAll(trimmed, `\n`, "\n")
	}
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse SPKI PEM public key: %w", err)
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok || len(pub) != ed25519.PublicKeySize {
			return nil, errors.New("PEM key is not an Ed25519 public key")
		}
		return pub, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("decode base64 public key: %w", err)
		}
	}
	if bytes.Contains(decoded, []byte("-----BEGIN ")) {
		return parseEd25519PublicKey(decoded)
	}
	if len(decoded) == ed25519.PublicKeySize {
		return ed25519.PublicKey(decoded), nil
	}
	if parsed, derErr := x509.ParsePKIXPublicKey(decoded); derErr == nil {
		if pub, ok := parsed.(ed25519.PublicKey); ok && len(pub) == ed25519.PublicKeySize {
			return pub, nil
		}
	}
	return nil, fmt.Errorf("ed25519 public key must be 32 bytes or SPKI PEM/DER (got %d bytes)", len(decoded))
}

func signChecksumsDeterministic(payload []byte, priv ed25519.PrivateKey, keyID string, signedAt time.Time, verifyPub ed25519.PublicKey) ([]byte, *SignatureDocument, error) {
	if len(payload) == 0 {
		return nil, nil, errors.New("payload is empty")
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, nil, errors.New("failed to derive Ed25519 public key")
	}
	if verifyPub == nil {
		verifyPub = pub
	}
	kid := strings.TrimSpace(keyID)
	if kid == "" {
		kid = keyIDFromPublicKey(pub)
	}
	if signedAt.IsZero() {
		signedAt = time.Unix(0, 0).UTC()
	}
	sig := ed25519.Sign(priv, payload)
	if !ed25519.Verify(verifyPub, payload, sig) {
		return nil, nil, errors.New("Ed25519 self-verification failed against public key")
	}
	doc := &SignatureDocument{
		Algorithm:    signatureAlgorithm,
		KeyID:        kid,
		SignatureB64: base64.StdEncoding.EncodeToString(sig),
		SignedAt:     signedAt.UTC().Format(time.RFC3339),
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	raw = append(raw, '\n')
	return raw, doc, nil
}

func verifyChecksumsSignature(payload, sigRaw []byte, pub ed25519.PublicKey) (*SignatureDocument, error) {
	if len(sigRaw) == 0 {
		return nil, errors.New("missing signature.ed25519")
	}
	var doc SignatureDocument
	if err := json.Unmarshal(sigRaw, &doc); err != nil {
		return nil, fmt.Errorf("parse signature.ed25519: %w", err)
	}
	if strings.ToLower(strings.TrimSpace(doc.Algorithm)) != signatureAlgorithm {
		return nil, fmt.Errorf("unsupported algorithm %q", doc.Algorithm)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(doc.SignatureB64))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, errors.New("malformed ed25519 signature bytes")
	}
	derivedID := keyIDFromPublicKey(pub)
	if doc.KeyID != "" && doc.KeyID != derivedID {
		return nil, fmt.Errorf("untrusted key_id %q (expected %q)", doc.KeyID, derivedID)
	}
	if !ed25519.Verify(pub, payload, sigBytes) {
		return nil, fmt.Errorf("ed25519 signature verification failed for key_id %q", doc.KeyID)
	}
	return &doc, nil
}

func parseChecksumsMap(raw []byte) (map[string]string, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || len(probe) == 0 {
		return nil, fmt.Errorf("parse checksums.json: %w", err)
	}
	if filesRaw, ok := probe["files"]; ok && bytes.HasPrefix(bytes.TrimSpace(filesRaw), []byte{'{'}) {
		var env struct {
			Algorithm string            `json:"algorithm"`
			Files     map[string]string `json:"files"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parse structured checksums.json: %w", err)
		}
		if env.Algorithm != "" && strings.ToLower(env.Algorithm) != "sha256" {
			return nil, fmt.Errorf("unsupported checksum algorithm %q", env.Algorithm)
		}
		if len(env.Files) == 0 {
			return nil, errors.New("checksums.json files map is empty")
		}
		return env.Files, nil
	}
	var flat map[string]string
	if err := json.Unmarshal(raw, &flat); err != nil || len(flat) == 0 {
		return nil, fmt.Errorf("parse flat checksums.json: %w", err)
	}
	return flat, nil
}

func runKeygen() {
	kp, err := generateKeyPair()
	if err != nil {
		fatalf("keygen: %v", err)
	}
	raw, _ := json.MarshalIndent(kp, "", "  ")
	fmt.Println(string(raw))
}

func resolveEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func runSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	inPath := fs.String("in", "", "path to checksums.json")
	outPath := fs.String("out", "", "path to output signature.ed25519")
	keyFile := fs.String("key-file", "", "path to Ed25519 private key file")
	keyB64 := fs.String("key-b64", "", "base64/PEM Ed25519 private key")
	pubArg := fs.String("pubkey", "", "optional Ed25519 public key (b64, PEM, or path) for explicit self-verification")
	keyID := fs.String("key-id", "", "optional key_id override")
	signedAtRaw := fs.String("signed-at", "", "optional RFC3339 timestamp (default: 1970-01-01T00:00:00Z)")
	_ = fs.Parse(args)

	if strings.TrimSpace(*inPath) == "" || strings.TrimSpace(*outPath) == "" {
		fatalf("sign requires -in and -out")
	}

	var keyBytes []byte
	switch {
	case strings.TrimSpace(*keyFile) != "":
		b, err := os.ReadFile(strings.TrimSpace(*keyFile))
		if err != nil {
			fatalf("read -key-file: %v", err)
		}
		keyBytes = b
	case strings.TrimSpace(*keyB64) != "":
		keyBytes = []byte(strings.TrimSpace(*keyB64))
	case resolveEnv("FDBASE_SIGNING_PRIVATE_KEY_FILE", "FDBASE_SIGNING_KEY_FILE") != "":
		p := resolveEnv("FDBASE_SIGNING_PRIVATE_KEY_FILE", "FDBASE_SIGNING_KEY_FILE")
		b, err := os.ReadFile(p)
		if err != nil {
			fatalf("read signing key file %s: %v", p, err)
		}
		keyBytes = b
	case resolveEnv("FDBASE_SIGNING_PRIVATE_KEY_B64", "FDBASE_SIGNING_KEY_B64") != "":
		keyBytes = []byte(resolveEnv("FDBASE_SIGNING_PRIVATE_KEY_B64", "FDBASE_SIGNING_KEY_B64"))
	default:
		fatalf("sign requires -key-file, -key-b64, or FDBASE_SIGNING_PRIVATE_KEY_{B64,FILE}")
	}

	priv, err := parseEd25519PrivateKey(keyBytes)
	if err != nil {
		fatalf("parse signing key: %v", err)
	}

	var verifyPub ed25519.PublicKey
	pubSrc := strings.TrimSpace(*pubArg)
	if pubSrc == "" {
		pubSrc = resolveEnv("FDBASE_SIGNING_PUBLIC_KEY_FILE", "FDBASE_SIGNING_PUBLIC_KEY_B64")
	}
	if pubSrc != "" {
		rawPub := []byte(pubSrc)
		if info, statErr := os.Stat(pubSrc); statErr == nil && !info.IsDir() {
			b, readErr := os.ReadFile(pubSrc)
			if readErr != nil {
				fatalf("read public key file: %v", readErr)
			}
			rawPub = b
		}
		verifyPub, err = parseEd25519PublicKey(rawPub)
		if err != nil {
			fatalf("parse public key: %v", err)
		}
	}

	var signedAt time.Time
	if ts := strings.TrimSpace(*signedAtRaw); ts != "" {
		parsed, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			fatalf("parse -signed-at: %v", err)
		}
		signedAt = parsed.UTC()
	}

	payload, err := os.ReadFile(strings.TrimSpace(*inPath))
	if err != nil {
		fatalf("read input: %v", err)
	}
	sigRaw, doc, err := signChecksumsDeterministic(payload, priv, *keyID, signedAt, verifyPub)
	if err != nil {
		fatalf("sign: %v", err)
	}
	if err := os.WriteFile(strings.TrimSpace(*outPath), sigRaw, 0o644); err != nil {
		fatalf("write output: %v", err)
	}
	fmt.Printf("SIGNED %s (key_id=%s)\n", *outPath, doc.KeyID)
}

func runVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	archivePath := fs.String("archive", "", "path to .fdbpkg archive")
	pubKeyArg := fs.String("pubkey", "", "Ed25519 public key (base64, SPKI PEM, or file path)")
	requireSig := fs.Bool("require-signature", false, "require valid signature.ed25519")
	_ = fs.Parse(args)

	if strings.TrimSpace(*archivePath) == "" {
		fatalf("verify requires -archive")
	}
	f, err := os.Open(strings.TrimSpace(*archivePath))
	if err != nil {
		fatalf("open archive: %v", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		fatalf("open gzip: %v", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	files := make(map[string][]byte)
	var checksumsRaw, sigRaw []byte
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fatalf("read tar: %v", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			fatalf("read entry %s: %v", hdr.Name, err)
		}
		switch hdr.Name {
		case checksumsFileName:
			checksumsRaw = data
		case signatureFileName:
			sigRaw = data
		default:
			files[hdr.Name] = data
		}
	}

	if len(checksumsRaw) == 0 {
		fatalf("archive missing %s", checksumsFileName)
	}

	// Verify-Before-Parse: verify signature over raw checksums.json BEFORE parsing JSON.
	if *requireSig || strings.TrimSpace(*pubKeyArg) != "" {
		if len(sigRaw) == 0 {
			fatalf("archive missing required %s", signatureFileName)
		}
		rawPub := []byte(strings.TrimSpace(*pubKeyArg))
		if info, statErr := os.Stat(strings.TrimSpace(*pubKeyArg)); statErr == nil && !info.IsDir() {
			b, readErr := os.ReadFile(strings.TrimSpace(*pubKeyArg))
			if readErr != nil {
				fatalf("read -pubkey file: %v", readErr)
			}
			rawPub = b
		}
		pubKey, err := parseEd25519PublicKey(rawPub)
		if err != nil {
			fatalf("parse -pubkey: %v", err)
		}
		doc, err := verifyChecksumsSignature(checksumsRaw, sigRaw, pubKey)
		if err != nil {
			fatalf("verify signature: %v", err)
		}
		fmt.Printf("SIGNATURE_OK %s (key_id=%s)\n", *archivePath, doc.KeyID)
	}

	checksums, err := parseChecksumsMap(checksumsRaw)
	if err != nil {
		fatalf("%v", err)
	}
	for rel, data := range files {
		want, ok := checksums[rel]
		if !ok {
			fatalf("unlisted archive entry %q", rel)
		}
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != want {
			fatalf("checksum mismatch for %q: want %s got %s", rel, want, got)
		}
	}
	for rel := range checksums {
		if _, ok := files[rel]; !ok {
			fatalf("missing file %q listed in checksums.json", rel)
		}
	}
	if metaRaw, ok := files[packageMetaFile]; ok {
		var meta packageMeta
		if err := json.Unmarshal(metaRaw, &meta); err != nil {
			fatalf("invalid package.json: %v", err)
		}
		if strings.TrimSpace(meta.OS) == "" || strings.TrimSpace(meta.Arch) == "" || strings.TrimSpace(meta.Entrypoint) == "" {
			fatalf("package.json missing required os/arch/entrypoint fields")
		}
		if _, exists := files[meta.Entrypoint]; !exists {
			fatalf("package.json entrypoint %q missing from archive", meta.Entrypoint)
		}
	}
	fmt.Printf("ARCHIVE_OK %s (%d files verified)\n", *archivePath, len(files))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
