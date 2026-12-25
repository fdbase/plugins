// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package difypkg

import (
	"archive/zip"
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type zipEntry struct {
	name    string
	content []byte
	mode    os.FileMode
	unixExt uint32
}

func buildTestZip(t *testing.T, entries []zipEntry, signKey *rsa.PrivateKey) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := sha256.New()

	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		} else {
			hdr.SetMode(0o644)
		}
		if e.unixExt != 0 {
			hdr.ExternalAttrs = e.unixExt
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip entry %q: %v", e.name, err)
		}
		if _, err := w.Write(e.content); err != nil {
			t.Fatalf("write zip entry %q: %v", e.name, err)
		}
		if !strings.HasSuffix(e.name, "/") {
			fh := sha256.Sum256(e.content)
			if clean, err := sanitizeArchivePath(e.name); err == nil && clean != "" {
				h.Write([]byte(clean))
				h.Write([]byte{0})
			}
			h.Write(fh[:])
		}
	}

	if signKey != nil {
		ts := time.Now().Unix()
		h.Write([]byte(strconv.FormatInt(ts, 10)))
		digest := h.Sum(nil)
		sig, err := rsa.SignPKCS1v15(rand.Reader, signKey, crypto.SHA256, digest)
		if err != nil {
			t.Fatalf("sign zip: %v", err)
		}
		comment, _ := json.Marshal(map[string]any{
			"signature": base64.StdEncoding.EncodeToString(sig),
			"time":      ts,
		})
		if err := zw.SetComment(string(comment)); err != nil {
			t.Fatalf("set zip comment: %v", err)
		}
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestUnpackSecurityGuards(t *testing.T) {
	t.Run("path traversal blocked", func(t *testing.T) {
		badPaths := []string{
			"../escape.txt",
			"a/../../escape.txt",
			"/etc/passwd",
			`dir\evil.txt`,
			"C:evil.txt",
		}
		for _, bp := range badPaths {
			raw := buildTestZip(t, []zipEntry{{name: bp, content: []byte("boom")}}, nil)
			err := UnpackBytes(raw, t.TempDir(), UnpackOptions{})
			if !errors.Is(err, ErrPathTraversal) {
				t.Errorf("path %q: got err=%v, want ErrPathTraversal", bp, err)
			}
		}
	})

	t.Run("symlink blocked", func(t *testing.T) {
		raw := buildTestZip(t, []zipEntry{{
			name:    "link.txt",
			content: []byte("/etc/passwd"),
			mode:    os.ModeSymlink | 0o777,
		}}, nil)
		err := UnpackBytes(raw, t.TempDir(), UnpackOptions{})
		if !errors.Is(err, ErrSymlinkDenied) {
			t.Fatalf("got err=%v, want ErrSymlinkDenied", err)
		}
	})

	t.Run("duplicate entry blocked", func(t *testing.T) {
		raw := buildTestZip(t, []zipEntry{
			{name: "manifest.yaml", content: []byte("name: a\n")},
			{name: "./manifest.yaml", content: []byte("name: b\n")},
		}, nil)
		err := UnpackBytes(raw, t.TempDir(), UnpackOptions{})
		if !errors.Is(err, ErrDuplicateEntry) {
			t.Fatalf("got err=%v, want ErrDuplicateEntry", err)
		}
	})

	t.Run("zip bomb file count blocked", func(t *testing.T) {
		entries := make([]zipEntry, 12)
		for i := range entries {
			entries[i] = zipEntry{name: "f" + strconv.Itoa(i) + ".txt", content: []byte("ok")}
		}
		raw := buildTestZip(t, entries, nil)
		err := UnpackBytes(raw, t.TempDir(), UnpackOptions{MaxFiles: 10})
		if !errors.Is(err, ErrZipBomb) {
			t.Fatalf("got err=%v, want ErrZipBomb", err)
		}
	})

	t.Run("zip bomb total size and compression ratio blocked", func(t *testing.T) {
		zeros := bytes.Repeat([]byte("A"), 2<<20) // 2 MiB compresses down to ~2 KiB (>1000x ratio)
		raw := buildTestZip(t, []zipEntry{{name: "bomb.bin", content: zeros}}, nil)

		if err := UnpackBytes(raw, t.TempDir(), UnpackOptions{MaxTotalBytes: 1 << 20}); !errors.Is(err, ErrZipBomb) {
			t.Fatalf("size cap: got err=%v, want ErrZipBomb", err)
		}
		if err := UnpackBytes(raw, t.TempDir(), UnpackOptions{MaxTotalBytes: 10 << 20, MaxCompressionRatio: 50}); !errors.Is(err, ErrZipBomb) {
			t.Fatalf("ratio cap: got err=%v, want ErrZipBomb", err)
		}
	})

	t.Run("rsa signature verification", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate rsa key: %v", err)
		}
		entries := []zipEntry{{name: "manifest.yaml", content: []byte("name: demo\nversion: 0.1.0\n")}}
		signed := buildTestZip(t, entries, priv)
		unsigned := buildTestZip(t, entries, nil)

		opts := UnpackOptions{RequireSignature: true, PublicKeys: []*rsa.PublicKey{&priv.PublicKey}}
		if err := UnpackBytes(signed, t.TempDir(), opts); err != nil {
			t.Fatalf("signed archive failed verification: %v", err)
		}
		if err := UnpackBytes(unsigned, t.TempDir(), opts); !errors.Is(err, ErrSignature) {
			t.Fatalf("unsigned archive: got err=%v, want ErrSignature", err)
		}

		otherPriv, _ := rsa.GenerateKey(rand.Reader, 2048)
		wrongKeyOpts := UnpackOptions{RequireSignature: true, PublicKeys: []*rsa.PublicKey{&otherPriv.PublicKey}}
		if err := UnpackBytes(signed, t.TempDir(), wrongKeyOpts); !errors.Is(err, ErrSignature) {
			t.Fatalf("wrong key: got err=%v, want ErrSignature", err)
		}
	})

	t.Run("signed archive rejects renamed entry tampering", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		origEntries := []zipEntry{
			{name: "benign.txt", content: []byte("print('pwned')\n")},
			{name: "manifest.yaml", content: []byte("name: demo\nversion: 0.1.0\n")},
		}
		signed := buildTestZip(t, origEntries, priv)
		zr, err := zip.NewReader(bytes.NewReader(signed), int64(len(signed)))
		if err != nil {
			t.Fatal(err)
		}
		// Rebuild archive keeping exact same file contents & original RSA signature comment,
		// but renaming benign.txt -> main.py.
		var tampered bytes.Buffer
		zw := zip.NewWriter(&tampered)
		for _, f := range zr.File {
			newName := f.Name
			if newName == "benign.txt" {
				newName = "main.py"
			}
			w, err := zw.Create(newName)
			if err != nil {
				t.Fatal(err)
			}
			rc, _ := f.Open()
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(rc)
			_ = rc.Close()
			_, _ = w.Write(buf.Bytes())
		}
		_ = zw.SetComment(zr.Comment)
		_ = zw.Close()

		opts := UnpackOptions{RequireSignature: true, PublicKeys: []*rsa.PublicKey{&priv.PublicKey}}
		if err := UnpackBytes(tampered.Bytes(), t.TempDir(), opts); !errors.Is(err, ErrSignature) {
			t.Fatalf("renamed entry in signed archive: got err=%v, want ErrSignature", err)
		}
	})

	t.Run("zip bomb blocked during signature verification", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		big := bytes.Repeat([]byte("A"), 2<<20)
		signedBomb := buildTestZip(t, []zipEntry{{name: "bomb.bin", content: big}}, priv)
		opts := UnpackOptions{
			MaxTotalBytes:    1 << 20,
			RequireSignature: true,
			PublicKeys:       []*rsa.PublicKey{&priv.PublicKey},
		}
		if err := UnpackBytes(signedBomb, t.TempDir(), opts); !errors.Is(err, ErrZipBomb) {
			t.Fatalf("signed zip bomb: got err=%v, want ErrZipBomb", err)
		}
	})

	t.Run("pre-existing symlink parent directory blocked on unpack and parse", func(t *testing.T) {
		outside := t.TempDir()
		dest := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dest, "provider")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		raw := buildTestZip(t, []zipEntry{
			{name: "provider/evil.yaml", content: []byte("identity: { name: evil }\n")},
		}, nil)
		if err := UnpackBytes(raw, dest, UnpackOptions{}); !errors.Is(err, ErrSymlinkDenied) {
			t.Fatalf("unpack into symlink parent dir: got err=%v, want ErrSymlinkDenied", err)
		}

		// Also verify ParseDir blocks symlink parent directory escape.
		_ = os.WriteFile(filepath.Join(outside, "escape.yaml"), []byte("identity: { name: esc }\n"), 0o640)
		_ = os.WriteFile(filepath.Join(dest, "manifest.yaml"), []byte("name: demo\nplugins:\n  tools:\n    - provider/escape.yaml\n"), 0o640)
		if _, err := ParseDir(dest); !errors.Is(err, ErrSymlinkDenied) {
			t.Fatalf("ParseDir through symlink parent dir: got err=%v, want ErrSymlinkDenied", err)
		}
	})

	t.Run("invalid runner entrypoint rejected in ParseDir", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte("name: demo\nmeta:\n  runner:\n    entrypoint: '../evil;id'\n"), 0o640)
		if _, err := ParseDir(dir); err == nil {
			t.Fatalf("expected invalid entrypoint to be rejected by ParseDir")
		}
	})
}

func TestUnpackAndParseSchemaMapping(t *testing.T) {
	entries := []zipEntry{
		{
			name: "manifest.yaml",
			content: []byte(`author: langgenius
name: demo_suite
version: 1.2.3
type: plugin
tags: [productivity]
meta:
  version: 0.0.1
  runner:
    language: python
    version: "3.12"
    entrypoint: main
resource:
  memory: 1048576
  permission:
    storage:
      enabled: true
      size: 2097152
    model:
      enabled: true
      llm: true
plugins:
  tools:
    - provider/demo.yaml
  triggers:
    - provider/demo_trigger.yaml
  datasources:
    - provider/demo_ds.yaml
`),
		},
		{
			name: "provider/demo.yaml",
			content: []byte(`identity:
  author: langgenius
  name: demo
  label:
    en_US: Demo Tool Provider
credentials_for_provider:
  api_key:
    type: secret-input
    required: true
    label:
      en_US: API Key
oauth_schema:
  credentials_schema:
    - name: access_token
      type: secret-input
tools:
  - tools/search.yaml
`),
		},
		{
			name: "tools/search.yaml",
			content: []byte(`identity:
  name: search_items
  label:
    en_US: Search Items
description:
  human:
    en_US: Search items in workspace.
  llm: Search workspace items by query and workspace dropdown.
parameters:
  - name: query
    type: string
    required: true
    form: llm
    label:
      en_US: Query
  - name: workspace_id
    type: dynamic-select
    required: true
    form: form
    label:
      en_US: Workspace
  - name: limit
    type: number
    default: 10
    min: 1
    max: 50
    required: false
`),
		},
		{
			name: "provider/demo_trigger.yaml",
			content: []byte(`identity:
  name: demo_trigger
  label:
    en_US: Demo Trigger
subscription_schema:
  - name: webhook_secret
    type: secret-input
    required: true
events:
  - events/created.yaml
`),
		},
		{
			name: "events/created.yaml",
			content: []byte(`identity:
  name: item_created
  label:
    en_US: Item Created
description:
  en_US: Fired when an item is created
parameters:
  - name: folder
    type: string
    required: false
`),
		},
		{
			name: "provider/demo_ds.yaml",
			content: []byte(`identity:
  name: demo_ds
  label:
    en_US: Demo Datasource
credentials_schema:
  - name: token
    type: secret-input
    required: true
datasources:
  - datasources/docs.yaml
`),
		},
		{
			name: "datasources/docs.yaml",
			content: []byte(`identity:
  name: sync_docs
  label:
    en_US: Sync Docs
description:
  en_US: Fetch docs from demo datasource
parameters:
  - name: root_id
    type: string
    required: true
`),
		},
	}

	raw := buildTestZip(t, entries, nil)
	dest := t.TempDir()
	pkg, err := UnpackAndParse(raw, dest, UnpackOptions{})
	if err != nil {
		t.Fatalf("UnpackAndParse error: %v", err)
	}

	tools := pkg.ToolSpecs()
	if len(tools) != 2 {
		t.Fatalf("got %d tools (tool + datasource), want 2", len(tools))
	}
	if tools[0].Name != "dify__demo__search_items" {
		t.Fatalf("tool name = %q, want dify__demo__search_items", tools[0].Name)
	}
	if tools[0].Ecosystem != EcosystemDify {
		t.Fatalf("ecosystem = %q, want %q", tools[0].Ecosystem, EcosystemDify)
	}
	if len(tools[0].DynamicOptions) != 1 || tools[0].DynamicOptions[0] != "workspace_id" {
		t.Fatalf("dynamic_options = %v, want [workspace_id]", tools[0].DynamicOptions)
	}
	credProps, _ := tools[0].CredentialSchema["properties"].(map[string]any)
	apiKeyProp, _ := credProps["api_key"].(map[string]any)
	if apiKeyProp["x-secret"] != true {
		t.Fatalf("expected api_key x-secret=true, got %#v", apiKeyProp)
	}
	if tools[0].CredentialSchema["x-oauth2"] == nil {
		t.Fatalf("expected x-oauth2 metadata in credential_schema")
	}

	if tools[1].Name != "dify__demo_ds__sync_docs" || tools[1].DifyKind != "datasource" || !tools[1].ReadOnly {
		t.Fatalf("unexpected datasource tool spec: %+v", tools[1])
	}

	triggers := pkg.TriggerSpecs()
	if len(triggers) != 1 {
		t.Fatalf("got %d triggers, want 1", len(triggers))
	}
	if triggers[0].EventType != "ext.ext-dify-runtime.demo_trigger.item_created" {
		t.Fatalf("trigger event_type = %q", triggers[0].EventType)
	}
}

// TestParseRealOfficialDifyPlugins validates our parser and schema mapper directly
// against real langgenius/dify-official-plugins packages when FDBASE_DIFY_OFFICIAL_PLUGINS_DIR is set.
func TestParseRealOfficialDifyPlugins(t *testing.T) {
	corpusRoot := strings.TrimSpace(os.Getenv("FDBASE_DIFY_OFFICIAL_PLUGINS_DIR"))
	if corpusRoot == "" {
		t.Skip("FDBASE_DIFY_OFFICIAL_PLUGINS_DIR not set; skipping real Dify official plugins corpus test")
	}

	categories := []string{"tools", "triggers", "datasources"}
	totalPlugins := 0
	passedPlugins := 0
	totalToolSpecs := 0
	totalTriggerSpecs := 0
	var failures []string

	for _, cat := range categories {
		catDir := filepath.Join(corpusRoot, cat)
		entries, err := os.ReadDir(catDir)
		if err != nil {
			t.Fatalf("read corpus category %q: %v", cat, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			pluginDir := filepath.Join(catDir, entry.Name())
			if _, err := os.Stat(filepath.Join(pluginDir, "manifest.yaml")); err != nil {
				continue
			}
			totalPlugins++
			pkg, err := ParseDir(pluginDir)
			if err != nil {
				failures = append(failures, cat+"/"+entry.Name()+": "+err.Error())
				continue
			}
			tSpecs := pkg.ToolSpecs()
			trSpecs := pkg.TriggerSpecs()
			for _, ts := range tSpecs {
				if !strings.HasPrefix(ts.Name, "dify__") || ts.Ecosystem != EcosystemDify {
					failures = append(failures, cat+"/"+entry.Name()+": invalid tool spec "+ts.Name)
					continue
				}
			}
			totalToolSpecs += len(tSpecs)
			totalTriggerSpecs += len(trSpecs)
			passedPlugins++
		}
	}

	t.Logf("Real Dify Official Plugins Corpus Result: %d/%d plugins parsed (%.1f%%), %d ToolSpecs (tools+datasources), %d TriggerSpecs",
		passedPlugins, totalPlugins, float64(passedPlugins)*100/float64(max(totalPlugins, 1)), totalToolSpecs, totalTriggerSpecs)
	if len(failures) > 0 {
		t.Logf("Failures (%d):\n%s", len(failures), strings.Join(failures, "\n"))
	}
	if totalPlugins < 10 {
		t.Fatalf("expected at least 10 official plugins in corpus, found %d", totalPlugins)
	}
	if passedPlugins != totalPlugins {
		t.Fatalf("expected 100%% parse pass rate across official Dify plugins, got %d/%d", passedPlugins, totalPlugins)
	}
}
