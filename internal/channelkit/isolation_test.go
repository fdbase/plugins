package channelkit

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

var allChannelSlugs = []string{
	"channel-dingtalk",
	"channel-discord",
	"channel-email",
	"channel-feishu",
	"channel-slack",
	"channel-teams",
	"channel-telegram",
	"channel-wechat-clawbot",
	"channel-wecom",
	"channel-whatsapp-cloud",
}

func TestChannelPlugins_OneIntegrationOnePlugin_And_WireV2Only(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	fset := token.NewFileSet()

	forbiddenWireAliases := []string{
		`"channel.register"`,
		`"channel.ping"`,
		`"channel.health"`,
		`"fdbase.ext/v1"`,
	}

	// 1. Verify internal/channelkit non-test files contain zero legacy wire aliases or provider code.
	kitEntries, err := os.ReadDir(filepath.Join(repoRoot, "internal", "channelkit"))
	if err != nil {
		t.Fatalf("readdir internal/channelkit: %v", err)
	}
	for _, entry := range kitEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(repoRoot, "internal", "channelkit", entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		src := string(raw)
		for _, bad := range forbiddenWireAliases {
			if strings.Contains(src, bad) {
				t.Errorf("internal/channelkit/%s contains forbidden legacy reference %s", entry.Name(), bad)
			}
		}
	}
	// Verify BuildWSEndpoint strictly rejects legacy /api/v1/ext/channels/{slug}/ws URLs.
	for _, slug := range allChannelSlugs {
		if _, err := BuildWSEndpoint("ws://127.0.0.1:8080/api/v1/ext/channels/"+slug+"/ws", slug); err == nil {
			t.Errorf("BuildWSEndpoint unexpectedly accepted legacy /api/v1/ext/channels/%s/ws", slug)
		}
	}

	// 2. Verify every channel-* plugin is standalone, v2 manifest, zero cross-provider imports, zero legacy aliases.
	for _, slug := range allChannelSlugs {
		dir := filepath.Join(repoRoot, slug)

		// Manifest must be fdbase.ext/v2 targeting /api/v1/ext/wire/ws.
		manifestBytes, err := os.ReadFile(filepath.Join(dir, "fdbase-extension.json"))
		if err != nil {
			t.Fatalf("%s: read fdbase-extension.json: %v", slug, err)
		}
		m, err := extsdk.ParseManifestV2(manifestBytes)
		if err != nil {
			t.Fatalf("%s: ParseManifestV2: %v", slug, err)
		}
		if m.Slug != slug {
			t.Errorf("%s: manifest slug = %q, want %q", slug, m.Slug, slug)
		}
		if m.SchemaVersion != extsdk.SchemaVersionV2 {
			t.Errorf("%s: schemaVersion = %q, want %q", slug, m.SchemaVersion, extsdk.SchemaVersionV2)
		}
		if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
			t.Errorf("%s: runtime.endpoint = %q, want ws://127.0.0.1:8080/api/v1/ext/wire/ws", slug, m.Runtime.Endpoint)
		}

		// Required Extension Standard assets.
		for _, asset := range []string{"main.go", "icon.svg", "README.md", "README.zh-CN.md"} {
			if _, err := os.Stat(filepath.Join(dir, asset)); err != nil {
				t.Errorf("%s: missing required asset %s", slug, asset)
			}
		}

		// Inspect Go files for zero cross-provider imports and zero legacy wire aliases.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", slug, err)
		}
		hasTestFile := false
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
				continue
			}
			if strings.HasSuffix(entry.Name(), "_test.go") {
				hasTestFile = true
				continue
			}
			full := filepath.Join(dir, entry.Name())
			pf, err := parser.ParseFile(fset, full, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", full, err)
			}
			for _, imp := range pf.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				if strings.Contains(impPath, "/channel-") {
					t.Errorf("%s/%s must not import another channel package: %s", slug, entry.Name(), impPath)
				}
			}
			raw, err := os.ReadFile(full)
			if err != nil {
				t.Fatalf("read %s: %v", full, err)
			}
			src := string(raw)
			for _, bad := range []string{`"channel.register"`, `"channel.ping"`, `"channel.health"`, `/api/v1/ext/channels/`} {
				// Allow DingTalk's HTTP callback actionURL path (/api/v1/ext/channels/channel-dingtalk/callback),
				// but strictly forbid /ws endpoint paths and all legacy wire method aliases.
				if bad == `/api/v1/ext/channels/` {
					if strings.Contains(src, `/api/v1/ext/channels/`) && strings.Contains(src, `/ws`) {
						t.Errorf("%s/%s contains legacy channel ws endpoint", slug, entry.Name())
					}
					continue
				}
				if strings.Contains(src, bad) {
					t.Errorf("%s/%s contains forbidden legacy wire alias %s", slug, entry.Name(), bad)
				}
			}
		}
		if !hasTestFile {
			t.Errorf("%s: missing unit tests (*_test.go)", slug)
		}
	}

	// 3. Verify cmd/fdbase-channel-plugin deprecation shim bundles zero channel providers.
	shimDir := filepath.Join(repoRoot, "cmd", "fdbase-channel-plugin")
	shimEntries, err := os.ReadDir(shimDir)
	if err != nil {
		t.Fatalf("readdir cmd/fdbase-channel-plugin: %v", err)
	}
	for _, entry := range shimEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		full := filepath.Join(shimDir, entry.Name())
		pf, err := parser.ParseFile(fset, full, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse shim %s: %v", full, err)
		}
		for _, imp := range pf.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(impPath, "fdbase/plugins") {
				t.Errorf("cmd/fdbase-channel-plugin/%s must not bundle internal or channel packages: %s", entry.Name(), impPath)
			}
		}
	}
}
