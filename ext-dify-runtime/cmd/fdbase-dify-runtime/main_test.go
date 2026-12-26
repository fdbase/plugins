// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/venv"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/wirebridge"
)

func buildSignedDifyPkg(t *testing.T, destZip string, priv *rsa.PrivateKey, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	h := sha256.New()
	for _, name := range keys {
		content := files[name]
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
		fh := sha256.Sum256([]byte(content))
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(fh[:])
	}

	if priv != nil {
		ts := int64(1735689600)
		h.Write([]byte(strconv.FormatInt(ts, 10)))
		digest := h.Sum(nil)
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest)
		if err != nil {
			t.Fatalf("rsa sign: %v", err)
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
	if err := os.WriteFile(destZip, buf.Bytes(), 0o640); err != nil {
		t.Fatalf("write %s: %v", destZip, err)
	}
}

func sampleDifyPluginFiles(author, name string) map[string]string {
	return map[string]string{
		"manifest.yaml": `author: ` + author + `
name: ` + name + `
version: 0.1.0
type: plugin
meta:
  version: 0.0.1
  runner:
    language: python
    version: "3.12"
    entrypoint: main
plugins:
  tools:
    - provider/p.yaml
`,
		"provider/p.yaml": `identity:
  name: ` + name + `
  label: { en_US: Sample }
tools:
  - tools/ping.yaml
`,
		"tools/ping.yaml": `identity: { name: ping, label: { en_US: Ping } }
description: { llm: Ping tool }
parameters: []
`,
		"requirements.txt": "requests==2.32.3\n",
		"main.py":          "print('ok')\n",
	}
}

func TestLoadInstalledPluginsUnpacksSignedDifyPkgAndProvisionsOfflineVenv(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pubkey: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})

	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "trusted.pem")
	if err := os.WriteFile(keyPath, pubPEM, 0o640); err != nil {
		t.Fatal(err)
	}
	loadedKeys, err := loadRSAPublicKeys(keyPath)
	if err != nil || len(loadedKeys) != 1 {
		t.Fatalf("loadRSAPublicKeys failed: len=%d err=%v", len(loadedKeys), err)
	}

	dataDir := filepath.Join(tmp, "data")
	pluginsDir := filepath.Join(dataDir, "plugins")
	wheelhouseDir := filepath.Join(tmp, "wheelhouse")
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wheelhouseDir, 0o750); err != nil {
		t.Fatal(err)
	}

	// 1. Valid signed .difypkg -> must unpack, provision venv with --offline --find-links, and register.
	buildSignedDifyPkg(t, filepath.Join(pluginsDir, "good_pkg.difypkg"), priv, sampleDifyPluginFiles("acme", "good_pkg"))
	// 2. Unsigned .difypkg -> must be rejected when RequireSignature is true.
	buildSignedDifyPkg(t, filepath.Join(pluginsDir, "unsigned_pkg.difypkg"), nil, sampleDifyPluginFiles("acme", "unsigned_pkg"))

	var uvCalls [][]string
	venvMgr, err := venv.NewManager(venv.Config{
		DataDir:       dataDir,
		WheelhouseDir: wheelhouseDir,
		BlockURLDeps:  true,
		Executor: func(_ context.Context, dir string, _ []string, bin string, args ...string) ([]byte, error) {
			call := append([]string{bin}, args...)
			uvCalls = append(uvCalls, call)
			// Simulate uv creating .venv/bin/python
			pyPath := venv.VenvPythonPath(dir)
			if err := os.MkdirAll(filepath.Dir(pyPath), 0o750); err != nil {
				return nil, err
			}
			if err := os.WriteFile(pyPath, []byte("#!/bin/sh\n"), 0o750); err != nil {
				return nil, err
			}
			return []byte("ok"), nil
		},
	})
	if err != nil {
		t.Fatalf("venv.NewManager: %v", err)
	}

	pool := runner.NewPool(runner.PoolConfig{MaxWarmPlugins: 2})
	defer pool.Close()
	bridge := wirebridge.NewBridge(wirebridge.Config{
		Slug:              "ext-dify-runtime",
		Pool:              pool,
		HeartbeatInterval: -1,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	loaded, err := loadInstalledPlugins(context.Background(), pluginLoadOptions{
		DataDir:    dataDir,
		PluginsDir: pluginsDir,
		UnpackOptions: difypkg.UnpackOptions{
			RequireSignature: true,
			PublicKeys:       loadedKeys,
		},
		VenvManager:     venvMgr,
		AllowBarePython: false,
		Bridge:          bridge,
		Pool:            pool,
		Proxy: runner.ProxyConfig{
			HTTPProxy:    "http://127.0.0.1:3128",
			HTTPSProxy:   "http://127.0.0.1:3128",
			RequireProxy: true,
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("loadInstalledPlugins: %v", err)
	}
	if loaded != 1 {
		t.Fatalf("expected exactly 1 signed plugin loaded, got %d", loaded)
	}
	tools := bridge.ListTools()
	if len(tools) != 1 || tools[0].Name != "dify__good_pkg__ping" {
		t.Fatalf("unexpected registered tools: %+v", tools)
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "unsigned_pkg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsigned .difypkg must NOT be unpacked into plugins dir, stat err=%v", err)
	}

	// Verify uv was invoked with offline wheelhouse flags.
	sawOfflineFindLinks := false
	for _, call := range uvCalls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "--offline") && strings.Contains(joined, "--no-index") && strings.Contains(joined, "--find-links "+wheelhouseDir) {
			sawOfflineFindLinks = true
		}
	}
	if !sawOfflineFindLinks {
		t.Fatalf("expected uv invocation with --offline --no-index --find-links %s, got calls=%v", wheelhouseDir, uvCalls)
	}
}

func TestLoadInstalledPluginsNoSilentBarePythonFallback(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	pluginsDir := filepath.Join(dataDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "broken_venv")
	if err := os.MkdirAll(plugDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for rel, content := range sampleDifyPluginFiles("acme", "broken_venv") {
		full := filepath.Join(plugDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	venvMgr, err := venv.NewManager(venv.Config{
		DataDir: dataDir,
		Executor: func(_ context.Context, _ string, _ []string, _ string, _ ...string) ([]byte, error) {
			return []byte("uv failed"), errors.New("uv exit status 1")
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	pool := runner.NewPool(runner.PoolConfig{MaxWarmPlugins: 2})
	defer pool.Close()
	bridge := wirebridge.NewBridge(wirebridge.Config{
		Slug:              "ext-dify-runtime",
		Pool:              pool,
		HeartbeatInterval: -1,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	loaded, err := loadInstalledPlugins(context.Background(), pluginLoadOptions{
		DataDir:         dataDir,
		PluginsDir:      pluginsDir,
		VenvManager:     venvMgr,
		AllowBarePython: false,
		Bridge:          bridge,
		Pool:            pool,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if loaded != 0 || len(bridge.ListTools()) != 0 {
		t.Fatalf("plugin with failed venv provisioning must NOT silently fall back to bare python3: loaded=%d tools=%d", loaded, len(bridge.ListTools()))
	}
}

func TestLoadInstalledPluginsFailClosedProxyEnforcement(t *testing.T) {
	pool := runner.NewPool(runner.PoolConfig{MaxWarmPlugins: 2})
	defer pool.Close()
	bridge := wirebridge.NewBridge(wirebridge.Config{
		Slug:              "ext-dify-runtime",
		Pool:              pool,
		HeartbeatInterval: -1,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	_, err := loadInstalledPlugins(context.Background(), pluginLoadOptions{
		DataDir:    t.TempDir(),
		PluginsDir: t.TempDir(),
		Bridge:     bridge,
		Pool:       pool,
		Proxy: runner.ProxyConfig{
			RequireProxy: true,
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if !errors.Is(err, runner.ErrInvalidProxyConfig) {
		t.Fatalf("expected ErrInvalidProxyConfig when RequireProxy=true and proxy empty, got %v", err)
	}
}
