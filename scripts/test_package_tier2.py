#!/usr/bin/env python3
"""Unit and packaging tests for scripts/package-tier2.sh (versioning, package.json, flat checksums, Ed25519 signing)."""

from __future__ import annotations

import base64
import json
import os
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


def generate_ed25519_keypair() -> dict[str, str]:
    res = subprocess.run(
        ["go", "run", "./scripts/fdbpkg-sign", "keygen"],
        cwd=REPO_ROOT,
        capture_output=True,
        text=True,
        check=True,
    )
    return json.loads(res.stdout)


class PackageTier2Test(unittest.TestCase):
    def test_01_manifest_and_script_version_wiring_passes(self) -> None:
        self.assertEqual(vm.validate_package_tier2_version_wiring(REPO_ROOT), [])

    def test_02_default_mode_emits_package_json_flat_checksums_and_fixes_ext_local_asr(self) -> None:
        selected = ["ext-pm", "ext-office-refinery-pro", "ext-local-asr"]
        expected_versions = {
            slug: json.loads((REPO_ROOT / slug / "fdbase-extension.json").read_text(encoding="utf-8"))["version"]
            for slug in selected
        }
        self.assertGreaterEqual(len(set(expected_versions.values())), 2)

        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "dist"
            emit_dir = pathlib.Path(tmp) / "bins"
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
                    "--emit-binaries",
                    str(emit_dir),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")

            for slug, expected_ver in expected_versions.items():
                pkg = out_dir / f"{slug}-{expected_ver}-linux-amd64.fdbpkg"
                self.assertTrue(pkg.is_file(), f"expected archive {pkg.name} not found")
                with tarfile.open(pkg, "r:gz") as tf:
                    names = set(tf.getnames())
                    self.assertIn("package.json", names, f"{slug}: missing mandatory package.json")
                    pkg_meta = json.loads(tf.extractfile("package.json").read().decode("utf-8"))
                    self.assertEqual(pkg_meta["os"], "linux")
                    self.assertEqual(pkg_meta["arch"], "amd64")
                    self.assertEqual(pkg_meta["entrypoint"], f"sidecar/bin/{slug}")

                    embedded = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                    self.assertEqual(embedded["slug"], slug)
                    self.assertEqual(embedded["version"], expected_ver)

                    # Flat checksums.json (map[string]string) covering package.json and entrypoint.
                    sums = json.loads(tf.extractfile("checksums.json").read().decode("utf-8"))
                    self.assertIsInstance(sums, dict)
                    self.assertNotIn("algorithm", sums)
                    self.assertIn("package.json", sums)
                    self.assertIn(f"sidecar/bin/{slug}", sums)
                    self.assertTrue(all(isinstance(v, str) and len(v) == 64 for v in sums.values()))

            # Prebuilt binaries emitted for Go plugins (ext-pm, ext-office-refinery-pro) for zero-QEMU OCI assembly.
            self.assertTrue((emit_dir / "ext-pm" / "linux-amd64" / "fdbase-plugin").is_file())
            self.assertTrue((emit_dir / "ext-office-refinery-pro" / "linux-amd64" / "fdbase-plugin").is_file())

            self.assertEqual(vm.verify_dist_packages(out_dir), [])

    def test_03_signed_double_pack_is_deterministic_and_verifies_with_ed25519(self) -> None:
        kp = generate_ed25519_keypair()
        other_kp = generate_ed25519_keypair()
        orig_pm = (REPO_ROOT / "ext-pm" / "fdbase-extension.json").read_text(encoding="utf-8")

        with tempfile.TemporaryDirectory() as tmp:
            d1 = pathlib.Path(tmp) / "run1"
            d2 = pathlib.Path(tmp) / "run2"
            env = os.environ.copy()
            env["FDBASE_SIGNING_PRIVATE_KEY_B64"] = kp["private_key_b64"]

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
                        "--require-signature",
                    ],
                    cwd=REPO_ROOT,
                    env=env,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")

            self.assertEqual(
                (d1 / "SHA256SUMS.txt").read_text(encoding="utf-8"),
                (d2 / "SHA256SUMS.txt").read_text(encoding="utf-8"),
            )
            for slug in ("ext-pm", "ext-local-asr"):
                pkg1 = d1 / f"{slug}-0.0.0-ci-linux-amd64.fdbpkg"
                pkg2 = d2 / f"{slug}-0.0.0-ci-linux-amd64.fdbpkg"
                self.assertEqual(pkg1.read_bytes(), pkg2.read_bytes(), f"{slug} signed archive must be bit-for-bit identical")

                with tarfile.open(pkg1, "r:gz") as tf:
                    names = set(tf.getnames())
                    self.assertIn("signature.ed25519", names)
                    sig_doc = json.loads(tf.extractfile("signature.ed25519").read().decode("utf-8"))
                    self.assertEqual(sig_doc["algorithm"], "ed25519")
                    self.assertEqual(sig_doc["key_id"], kp["key_id"])
                    self.assertEqual(sig_doc["signed_at"], "1970-01-01T00:00:00Z")
                    self.assertEqual(len(base64.b64decode(sig_doc["signature_b64"])), 64)

                # Verify with matching pubkey passes.
                v_ok = subprocess.run(
                    [
                        "go",
                        "run",
                        "./scripts/fdbpkg-sign",
                        "verify",
                        "-archive",
                        str(pkg1),
                        "-pubkey",
                        kp["public_key_b64"],
                        "-require-signature",
                    ],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(v_ok.returncode, 0, f"verify failed: {v_ok.stderr}")

                # Verify with wrong pubkey must fail closed.
                v_bad = subprocess.run(
                    [
                        "go",
                        "run",
                        "./scripts/fdbpkg-sign",
                        "verify",
                        "-archive",
                        str(pkg1),
                        "-pubkey",
                        other_kp["public_key_b64"],
                        "-require-signature",
                    ],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                )
                self.assertNotEqual(v_bad.returncode, 0, "wrong pubkey must fail verification")

            self.assertEqual(vm.verify_dist_packages(d1, require_signature=True), [])

        # Source manifest must never be mutated by --version override.
        self.assertEqual((REPO_ROOT / "ext-pm" / "fdbase-extension.json").read_text(encoding="utf-8"), orig_pm)

    def test_04_require_signature_fails_closed_and_rejects_non_tier2_slugs(self) -> None:
        clean_env = {
            k: v
            for k, v in os.environ.items()
            if not k.startswith("FDBASE_SIGNING_")
        }
        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "dist"
            no_key = subprocess.run(
                [
                    "bash",
                    str(SCRIPTS_DIR / "package-tier2.sh"),
                    "--plugins",
                    "ext-local-asr",
                    "--targets",
                    "linux/amd64",
                    "--out-dir",
                    str(out_dir),
                    "--require-signature",
                ],
                cwd=REPO_ROOT,
                env=clean_env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(no_key.returncode, 0)
            self.assertIn("--require-signature", no_key.stderr)

            for non_tier2 in ("ext-dify-runtime", "ext-js-connectors", "plugin-tables-pro"):
                bad = subprocess.run(
                    [
                        "bash",
                        str(SCRIPTS_DIR / "package-tier2.sh"),
                        "--plugins",
                        non_tier2,
                        "--targets",
                        "linux/amd64",
                        "--out-dir",
                        str(out_dir),
                    ],
                    cwd=REPO_ROOT,
                    env=clean_env,
                    capture_output=True,
                    text=True,
                )
                self.assertNotEqual(bad.returncode, 0, f"{non_tier2} must be rejected by package-tier2.sh")

    def test_05_rejects_invalid_version_and_detects_archive_version_drift(self) -> None:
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

    def test_06_channel_plugins_package_standalone_binaries_and_v2_manifests(self) -> None:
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
                    self.assertIn("package.json", names)
                    self.assertNotIn("sidecar/bin/fdbase-channel-plugin", names)
                    embedded = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                    self.assertEqual(embedded["schemaVersion"], "fdbase.ext/v2")
                    self.assertEqual(embedded["runtime"]["endpoint"], "ws://127.0.0.1:8080/api/v1/ext/wire/ws")
            self.assertEqual(vm.verify_dist_packages(out_dir), [])


if __name__ == "__main__":
    unittest.main()
