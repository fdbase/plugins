// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package venv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestManagerOfflineAndOnlineCommands(t *testing.T) {
	t.Run("air-gapped offline uv sync with wheelhouse", func(t *testing.T) {
		dataDir := t.TempDir()
		wheelDir := t.TempDir()
		pluginDir := filepath.Join(dataDir, "plugins", "demo")
		if err := os.MkdirAll(pluginDir, 0o750); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(pluginDir, "pyproject.toml"), []byte("[project]\ndependencies = [\"httpx>=0.27\", \"pydantic==2.9.0\"]\n"), 0o640)
		_ = os.WriteFile(filepath.Join(pluginDir, "uv.lock"), []byte("version = 1\n"), 0o640)

		t.Setenv("FDBASE_MASTER_KEY", "do-not-leak-to-uv")
		t.Setenv("DATABASE_URL", "postgres://do-not-leak")

		var capturedArgs []string
		var capturedEnv []string
		mgr, err := NewManager(Config{
			DataDir:       dataDir,
			WheelhouseDir: wheelDir,
			Executor: func(_ context.Context, _ string, env []string, _ string, args ...string) ([]byte, error) {
				capturedArgs = append([]string(nil), args...)
				capturedEnv = append([]string(nil), env...)
				return []byte("synced"), nil
			},
		})
		if err != nil {
			t.Fatalf("NewManager error: %v", err)
		}
		if !mgr.IsOffline() {
			t.Fatal("expected offline mode when wheelhouse dir is configured")
		}

		pyPath, err := mgr.EnsureVenv(context.Background(), pluginDir)
		if err != nil {
			t.Fatalf("EnsureVenv error: %v", err)
		}
		if !strings.HasSuffix(pyPath, filepath.Join(".venv", "bin", "python")) {
			t.Fatalf("unexpected python path: %q", pyPath)
		}
		for _, want := range []string{"sync", "--no-dev", "--frozen", "--offline", "--no-index", "--find-links", wheelDir} {
			if !slices.Contains(capturedArgs, want) {
				t.Fatalf("missing expected offline uv arg %q in %v", want, capturedArgs)
			}
		}

		envJoined := strings.Join(capturedEnv, "\n")
		if strings.Contains(envJoined, "FDBASE_MASTER_KEY") || strings.Contains(envJoined, "DATABASE_URL") {
			t.Fatalf("sensitive host env leaked into uv environment: %s", envJoined)
		}
		if !strings.Contains(envJoined, "UV_CACHE_DIR="+filepath.Join(dataDir, "uv-cache")) {
			t.Fatalf("expected UV_CACHE_DIR under dataDir, got %s", envJoined)
		}
		if !strings.Contains(envJoined, "UV_OFFLINE=1") {
			t.Fatalf("expected UV_OFFLINE=1 in offline env")
		}
	})

	t.Run("online requirements.txt with mirror", func(t *testing.T) {
		dataDir := t.TempDir()
		pluginDir := filepath.Join(dataDir, "plugins", "reqonly")
		_ = os.MkdirAll(pluginDir, 0o750)
		_ = os.WriteFile(filepath.Join(pluginDir, "requirements.txt"), []byte("requests==2.32.3\n"), 0o640)

		var calls [][]string
		mgr, err := NewManager(Config{
			DataDir:      dataDir,
			PipMirrorURL: "https://pypi.internal.example/simple",
			Executor: func(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
				calls = append(calls, append([]string(nil), args...))
				return []byte("ok"), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.EnsureVenv(context.Background(), pluginDir); err != nil {
			t.Fatalf("EnsureVenv error: %v", err)
		}
		if len(calls) != 2 {
			t.Fatalf("expected 2 uv commands (venv + pip install), got %d: %v", len(calls), calls)
		}
		if !slices.Contains(calls[1], "--index-url") {
			t.Fatalf("expected --index-url in pip install args: %v", calls[1])
		}
	})
}

func TestManagerPackagePolicyAndDiskQuota(t *testing.T) {
	t.Run("package allowlist and url dependency blocking", func(t *testing.T) {
		dataDir := t.TempDir()
		pluginDir := filepath.Join(dataDir, "p1")
		_ = os.MkdirAll(pluginDir, 0o750)
		_ = os.WriteFile(filepath.Join(pluginDir, "requirements.txt"), []byte("requests==2.32.0\nevil-pkg==0.1\n"), 0o640)

		mgr, _ := NewManager(Config{
			DataDir:         dataDir,
			AllowedPackages: []string{"requests", "httpx"},
			Executor:        func(context.Context, string, []string, string, ...string) ([]byte, error) { return nil, nil },
		})
		if _, err := mgr.EnsureVenv(context.Background(), pluginDir); !errors.Is(err, ErrPackageBlocked) {
			t.Fatalf("got err=%v, want ErrPackageBlocked", err)
		}

		_ = os.WriteFile(filepath.Join(pluginDir, "requirements.txt"), []byte("git+https://attacker.example/pkg.git\n"), 0o640)
		mgrURL, _ := NewManager(Config{
			DataDir:      dataDir,
			BlockURLDeps: true,
			Executor:     func(context.Context, string, []string, string, ...string) ([]byte, error) { return nil, nil },
		})
		if _, err := mgrURL.EnsureVenv(context.Background(), pluginDir); !errors.Is(err, ErrPackageBlocked) {
			t.Fatalf("url dep: got err=%v, want ErrPackageBlocked", err)
		}
	})

	t.Run("disk quota cleans up oversized venv", func(t *testing.T) {
		dataDir := t.TempDir()
		pluginDir := filepath.Join(dataDir, "heavy")
		_ = os.MkdirAll(pluginDir, 0o750)
		_ = os.WriteFile(filepath.Join(pluginDir, "pyproject.toml"), []byte("[project]\ndependencies = []\n"), 0o640)

		mgr, _ := NewManager(Config{
			DataDir:            dataDir,
			MaxPluginDiskBytes: 1024,
			Executor: func(_ context.Context, dir string, _ []string, _ string, _ ...string) ([]byte, error) {
				venvPath := filepath.Join(dir, ".venv", "bin")
				_ = os.MkdirAll(venvPath, 0o750)
				_ = os.WriteFile(filepath.Join(venvPath, "blob"), make([]byte, 4096), 0o640)
				return nil, nil
			},
		})
		if _, err := mgr.EnsureVenv(context.Background(), pluginDir); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("got err=%v, want ErrQuotaExceeded", err)
		}
		if _, err := os.Stat(filepath.Join(pluginDir, ".venv")); !os.IsNotExist(err) {
			t.Fatalf("expected oversized .venv to be removed on quota error")
		}
	})
}

func TestManagerSecurityPolicyHardening(t *testing.T) {
	noopExec := func(context.Context, string, []string, string, ...string) ([]byte, error) {
		return []byte("ok"), nil
	}

	t.Run("requirements.txt pip flags unconditionally blocked", func(t *testing.T) {
		badReqs := []string{
			"-r hidden.txt\n",
			"-c constraints.txt\n",
			"-e git+https://evil.example/pkg.git\n",
			"--index-url https://evil.example/simple\nrequests==2.32.0\n",
			"--extra-index-url https://evil.example/simple\nrequests==2.32.0\n",
			"--find-links /tmp/evil\n",
			"--trusted-host evil.example\n",
			"\\\n--extra-index-url https://evil.example/simple\n",
		}
		for _, content := range badReqs {
			dataDir := t.TempDir()
			pluginDir := filepath.Join(dataDir, "p")
			_ = os.MkdirAll(pluginDir, 0o750)
			_ = os.WriteFile(filepath.Join(pluginDir, "requirements.txt"), []byte(content), 0o640)

			// Even with empty allow/deny lists and online mode, pip flags must be rejected.
			mgr, _ := NewManager(Config{DataDir: dataDir, Executor: noopExec})
			if err := mgr.CheckDependencyPolicy(pluginDir); !errors.Is(err, ErrPackageBlocked) {
				t.Errorf("requirements %q: got err=%v, want ErrPackageBlocked", content, err)
			}
		}
	})

	t.Run("strict mode blocks VCS, URL, and local path deps", func(t *testing.T) {
		badDeps := []string{
			"hg+https://evil.example/repo\n",
			"svn+https://evil.example/repo\n",
			"ssh://git@evil.example/repo.git\n",
			"./local_pkg\n",
			"../parent_pkg\n",
			"/abs/path/pkg\n",
			"pkg @ file:///tmp/evil\n",
		}
		for _, content := range badDeps {
			dataDir := t.TempDir()
			pluginDir := filepath.Join(dataDir, "p")
			_ = os.MkdirAll(pluginDir, 0o750)
			_ = os.WriteFile(filepath.Join(pluginDir, "requirements.txt"), []byte(content), 0o640)

			mgr, _ := NewManager(Config{DataDir: dataDir, BlockURLDeps: true, Executor: noopExec})
			if err := mgr.CheckDependencyPolicy(pluginDir); !errors.Is(err, ErrPackageBlocked) {
				t.Errorf("strict dep %q: got err=%v, want ErrPackageBlocked", content, err)
			}
		}
	})

	t.Run("pyproject.toml uv sources and direct source keys blocked in offline/strict mode", func(t *testing.T) {
		badPyprojects := []string{
			"[project]\ndependencies = [\"httpx\"]\n\n[tool.uv.sources]\nhttpx = { git = \"https://evil.example/httpx.git\" }\n",
			"[project]\ndependencies = [\"httpx\"]\n\n[[tool.uv.index]]\nurl = \"https://evil.example/simple\"\n",
			"[project]\ndependencies = [\"httpx\"]\n[tool.custom]\npkg = { path = \"../escape\" }\n",
		}
		for _, content := range badPyprojects {
			dataDir := t.TempDir()
			wheelDir := t.TempDir()
			pluginDir := filepath.Join(dataDir, "p")
			_ = os.MkdirAll(pluginDir, 0o750)
			_ = os.WriteFile(filepath.Join(pluginDir, "pyproject.toml"), []byte(content), 0o640)

			mgr, _ := NewManager(Config{DataDir: dataDir, WheelhouseDir: wheelDir, Executor: noopExec})
			if err := mgr.CheckDependencyPolicy(pluginDir); !errors.Is(err, ErrPackageBlocked) {
				t.Errorf("pyproject %q: got err=%v, want ErrPackageBlocked", content, err)
			}
		}
	})
}
