#!/usr/bin/env python3
"""Unit and packaging tests for per-plugin versioning in scripts/package-tier2.sh."""

from __future__ import annotations

import json
import pathlib
import subprocess
import sys
import tarfile
import tempfile
import unittest

SCRIPTS_DIR = pathlib.Path(__file__).resolve().parent
REPO_ROOT = SCRIPTS_DIR.parent
sys.path.insert(0, str(SCRIPTS_DIR))

import validate_manifests as vm  # noqa: E402


class PackageTier2VersionTest(unittest.TestCase):
    def test_01_manifest_and_script_version_wiring_passes(self) -> None:
        self.assertEqual(vm.validate_package_tier2_version_wiring(REPO_ROOT), [])

    def test_02_default_mode_reads_per_plugin_manifest_version(self) -> None:
        selected = ["ext-pm", "ext-office-tools", "ext-local-asr"]
        expected_versions = {
            slug: json.loads((REPO_ROOT / slug / "fdbase-extension.json").read_text(encoding="utf-8"))["version"]
            for slug in selected
        }
        # Confirm we are actually exercising heterogeneous versions (e.g. 1.0.0, 0.10.0, 0.9.0).
        self.assertGreaterEqual(len(set(expected_versions.values())), 2)

        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "dist"
            res = subprocess.run(
                [
                    "bash",
                    str(SCRIPTS_DIR / "package-tier2.sh"),
                    "--plugins",
                    ",".join(selected),
                    "--targets",
                    "linux/amd64",
                    "--out-dir",
                    str(out_dir),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")

            for slug, expected_ver in expected_versions.items():
                pkg = out_dir / f"{slug}-{expected_ver}-linux-amd64.fdbpkg"
                self.assertTrue(pkg.is_file(), f"expected archive {pkg.name} not found in {[p.name for p in out_dir.iterdir()]}")
                with tarfile.open(pkg, "r:gz") as tf:
                    embedded = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                    self.assertEqual(embedded["slug"], slug)
                    self.assertEqual(embedded["version"], expected_ver)

            self.assertEqual(vm.verify_dist_packages(out_dir), [])

    def test_03_explicit_version_override_keeps_filename_and_manifest_consistent_and_deterministic(self) -> None:
        orig_pm = (REPO_ROOT / "ext-pm" / "fdbase-extension.json").read_text(encoding="utf-8")
        with tempfile.TemporaryDirectory() as tmp:
            d1 = pathlib.Path(tmp) / "run1"
            d2 = pathlib.Path(tmp) / "run2"
            for out_dir in (d1, d2):
                res = subprocess.run(
                    [
                        "bash",
                        str(SCRIPTS_DIR / "package-tier2.sh"),
                        "--plugins",
                        "ext-pm,ext-local-asr",
                        "--targets",
                        "linux/amd64",
                        "--version",
                        "v0.0.0-ci",
                        "--out-dir",
                        str(out_dir),
                    ],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")

            self.assertEqual(
                (d1 / "SHA256SUMS.txt").read_text(encoding="utf-8"),
                (d2 / "SHA256SUMS.txt").read_text(encoding="utf-8"),
            )
            for slug in ("ext-pm", "ext-local-asr"):
                pkg = d1 / f"{slug}-0.0.0-ci-linux-amd64.fdbpkg"
                self.assertTrue(pkg.is_file())
                with tarfile.open(pkg, "r:gz") as tf:
                    embedded = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                    self.assertEqual(embedded["version"], "0.0.0-ci")

            self.assertEqual(vm.verify_dist_packages(d1), [])

        # Source manifest must never be mutated by --version override.
        self.assertEqual((REPO_ROOT / "ext-pm" / "fdbase-extension.json").read_text(encoding="utf-8"), orig_pm)

    def test_04_rejects_invalid_version_and_detects_archive_version_drift(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "dist"
            bad = subprocess.run(
                [
                    "bash",
                    str(SCRIPTS_DIR / "package-tier2.sh"),
                    "--plugins",
                    "ext-local-asr",
                    "--targets",
                    "linux/amd64",
                    "--version",
                    "not-semver",
                    "--out-dir",
                    str(out_dir),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("invalid SemVer version", bad.stderr)

            # Build valid archive then rename to simulate version drift; verify_dist_packages must catch it.
            ok = subprocess.run(
                [
                    "bash",
                    str(SCRIPTS_DIR / "package-tier2.sh"),
                    "--plugins",
                    "ext-local-asr",
                    "--targets",
                    "linux/amd64",
                    "--out-dir",
                    str(out_dir),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
            )
            self.assertEqual(ok.returncode, 0, ok.stderr)
            src_pkg = next(out_dir.glob("ext-local-asr-*.fdbpkg"))
            drifted = out_dir / "ext-local-asr-9.9.9-linux-amd64.fdbpkg"
            src_pkg.rename(drifted)
            errs = vm.verify_dist_packages(out_dir)
            self.assertTrue(any("drifts from embedded manifest" in e for e in errs), f"got: {errs}")

    def test_05_channel_plugins_package_standalone_binaries_and_v2_manifests(self) -> None:
        selected = ["channel-slack", "channel-dingtalk", "channel-feishu"]
        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "dist"
            res = subprocess.run(
                [
                    "bash",
                    str(SCRIPTS_DIR / "package-tier2.sh"),
                    "--plugins",
                    ",".join(selected),
                    "--targets",
                    "linux/amd64",
                    "--version",
                    "0.0.0-ci",
                    "--out-dir",
                    str(out_dir),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")
            for slug in selected:
                pkg = out_dir / f"{slug}-0.0.0-ci-linux-amd64.fdbpkg"
                self.assertTrue(pkg.is_file(), f"expected {pkg.name}")
                with tarfile.open(pkg, "r:gz") as tf:
                    names = set(tf.getnames())
                    self.assertIn(f"sidecar/bin/{slug}", names)
                    self.assertNotIn("sidecar/bin/fdbase-channel-plugin", names)
                    embedded = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                    self.assertEqual(embedded["schemaVersion"], "fdbase.ext/v2")
                    self.assertEqual(embedded["runtime"]["endpoint"], "ws://127.0.0.1:8080/api/v1/ext/wire/ws")
            self.assertEqual(vm.verify_dist_packages(out_dir), [])


if __name__ == "__main__":
    unittest.main()
