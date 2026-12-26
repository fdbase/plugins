#!/usr/bin/env python3
"""Deterministic packaging, Ed25519 signing, and Gold conformance tests for scripts/package-trusted-esm.sh."""

from __future__ import annotations

import base64
import hashlib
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
SCRIPT_PATH = SCRIPTS_DIR / "package-trusted-esm.sh"
sys.path.insert(0, str(SCRIPTS_DIR))

import validate_manifests as vm  # noqa: E402


def generate_ed25519_keypair() -> dict[str, str]:
    """Generate an ephemeral Ed25519 keypair + canonical 16-hex key_id via built-in Node crypto."""
    code = """
const crypto = require("node:crypto");
const { privateKey, publicKey } = crypto.generateKeyPairSync("ed25519");
const privPem = privateKey.export({ format: "pem", type: "pkcs8" });
const pubPem = publicKey.export({ format: "pem", type: "spki" });
const spki = publicKey.export({ format: "der", type: "spki" });
const raw32 = spki.subarray(spki.length - 32);
const keyId = crypto.createHash("sha256").update(raw32).digest("hex").slice(0, 16);
process.stdout.write(JSON.stringify({ privPem, pubPem, keyId }));
"""
    res = subprocess.run(["node", "-e", code], capture_output=True, text=True, check=True)
    return json.loads(res.stdout)


def verify_ed25519_sig(pub_pem: str, payload: bytes, sig_b64: str) -> bool:
    code = """
const crypto = require("node:crypto");
const input = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
const pub = crypto.createPublicKey(input.pubPem);
const ok = crypto.verify(null, Buffer.from(input.payloadB64, "base64"), pub, Buffer.from(input.sigB64, "base64"));
process.stdout.write(ok ? "OK" : "FAIL");
"""
    inp = json.dumps({
        "pubPem": pub_pem,
        "payloadB64": base64.b64encode(payload).decode("ascii"),
        "sigB64": sig_b64,
    })
    res = subprocess.run(["node", "-e", code], input=inp, capture_output=True, text=True, check=True)
    return res.stdout.strip() == "OK"


class PackageTrustedESMTest(unittest.TestCase):
    def test_01_unsigned_double_pack_is_bit_for_bit_deterministic_and_flat(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            d1 = pathlib.Path(tmp) / "run1"
            d2 = pathlib.Path(tmp) / "run2"
            for out_dir in (d1, d2):
                res = subprocess.run(
                    [
                        "bash",
                        str(SCRIPT_PATH),
                        "--plugin",
                        "plugin-tables-pro",
                        "--out-dir",
                        str(out_dir),
                    ],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")

            pkg1 = d1 / "plugin-tables-pro-1.0.0-trusted-esm.fdbpkg"
            pkg2 = d2 / "plugin-tables-pro-1.0.0-trusted-esm.fdbpkg"
            self.assertTrue(pkg1.is_file())
            self.assertTrue(pkg2.is_file())
            self.assertEqual(pkg1.read_bytes(), pkg2.read_bytes(), "two runs must be bit-for-bit identical")
            self.assertEqual(
                (d1 / "SHA256SUMS").read_text(encoding="utf-8"),
                (d2 / "SHA256SUMS").read_text(encoding="utf-8"),
            )

            # Inspect tar structure: flat single-segment filenames, sorted, deterministic metadata.
            with tarfile.open(pkg1, "r:gz") as tf:
                members = tf.getmembers()
                names = [m.name for m in members]
                self.assertEqual(names, sorted(names), "tar members must be lexicographically sorted")
                for m in members:
                    self.assertNotIn("/", m.name, f"archive member {m.name!r} must be single-segment")
                    self.assertNotIn("\\", m.name)
                    self.assertNotIn("..", m.name)
                    self.assertEqual(m.mtime, 0)
                    self.assertEqual(m.uid, 0)
                    self.assertEqual(m.gid, 0)
                    self.assertEqual(m.uname, "")
                    self.assertEqual(m.gname, "")
                for req in ("fdbase-extension.json", "index.mjs", "icon.svg", "README.md", "checksums.json", "SHA256SUMS"):
                    self.assertIn(req, names)

                manifest = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                self.assertEqual(manifest["ui"]["renderMode"], "trusted_esm")
                self.assertEqual(manifest["ui"]["entry"], "index.mjs")
                self.assertIn("base.field.schema_changed", manifest["events"]["subscribes"])

                sums = json.loads(tf.extractfile("checksums.json").read().decode("utf-8"))
                self.assertEqual(sums["algorithm"], "sha256")
                self.assertIn("index.mjs", sums["files"])
                self.assertIn("fdbase-extension.json", sums["files"])

            # Compatible with repository-wide dist verifier.
            self.assertEqual(vm.verify_dist_packages(d1), [])

    def test_02_signed_double_pack_deterministic_and_verifies_ed25519(self) -> None:
        kp = generate_ed25519_keypair()
        other_kp = generate_ed25519_keypair()

        with tempfile.TemporaryDirectory() as tmp:
            d1 = pathlib.Path(tmp) / "signed1"
            d2 = pathlib.Path(tmp) / "signed2"
            env = os.environ.copy()
            env["FDBASE_TRUSTED_ESM_PRIVATE_KEY_PEM"] = kp["privPem"]
            env["FDBASE_TRUSTED_ESM_PUBLIC_KEY_PEM"] = kp["pubPem"]

            for out_dir in (d1, d2):
                res = subprocess.run(
                    [
                        "bash",
                        str(SCRIPT_PATH),
                        "--plugin",
                        "plugin-tables-pro",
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

            pkg1 = d1 / "plugin-tables-pro-1.0.0-trusted-esm.fdbpkg"
            pkg2 = d2 / "plugin-tables-pro-1.0.0-trusted-esm.fdbpkg"
            self.assertEqual(pkg1.read_bytes(), pkg2.read_bytes(), "signed archives must be bit-for-bit identical")
            self.assertEqual(
                (d1 / "signature.ed25519").read_bytes(),
                (d2 / "signature.ed25519").read_bytes(),
            )
            self.assertEqual(
                (d1 / "SHA256SUMS").read_text(encoding="utf-8"),
                (d2 / "SHA256SUMS").read_text(encoding="utf-8"),
            )

            with tarfile.open(pkg1, "r:gz") as tf:
                names = tf.getnames()
                self.assertIn("signature.ed25519", names)
                for name in names:
                    self.assertNotIn("/", name)
                sig_doc = json.loads(tf.extractfile("signature.ed25519").read().decode("utf-8"))
                checksums_bytes = tf.extractfile("checksums.json").read()

            self.assertEqual(sig_doc["algorithm"], "ed25519")
            self.assertEqual(sig_doc["key_id"], kp["keyId"])
            self.assertEqual(sig_doc["signed_at"], "1970-01-01T00:00:00Z")
            self.assertEqual(len(base64.b64decode(sig_doc["signature_b64"])), 64)
            self.assertTrue(verify_ed25519_sig(kp["pubPem"], checksums_bytes, sig_doc["signature_b64"]))
            self.assertFalse(verify_ed25519_sig(other_kp["pubPem"], checksums_bytes, sig_doc["signature_b64"]))

            # Mismatched public key must fail closed during self-verification.
            bad_env = env.copy()
            bad_env["FDBASE_TRUSTED_ESM_PUBLIC_KEY_PEM"] = other_kp["pubPem"]
            bad_res = subprocess.run(
                [
                    "bash",
                    str(SCRIPT_PATH),
                    "--plugin",
                    "plugin-tables-pro",
                    "--out-dir",
                    str(pathlib.Path(tmp) / "bad_pub"),
                ],
                cwd=REPO_ROOT,
                env=bad_env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(bad_res.returncode, 0, "mismatched public key must fail self-verification")

            # --require-signature without key must fail closed.
            no_key_env = {
                k: v for k, v in os.environ.items()
                if not k.startswith("FDBASE_TRUSTED_ESM_")
            }
            req_res = subprocess.run(
                [
                    "bash",
                    str(SCRIPT_PATH),
                    "--plugin",
                    "plugin-tables-pro",
                    "--out-dir",
                    str(pathlib.Path(tmp) / "no_key"),
                    "--require-signature",
                ],
                cwd=REPO_ROOT,
                env=no_key_env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(req_res.returncode, 0)

    def test_03_version_override_and_source_date_epoch_without_mutating_source(self) -> None:
        orig_manifest = (REPO_ROOT / "plugin-tables-pro" / "fdbase-extension.json").read_text(encoding="utf-8")
        kp = generate_ed25519_keypair()

        with tempfile.TemporaryDirectory() as tmp:
            key_file = pathlib.Path(tmp) / "ed25519.key"
            key_file.write_text(kp["privPem"], encoding="utf-8")
            out_dir = pathlib.Path(tmp) / "out"

            env = os.environ.copy()
            env["FDBASE_TRUSTED_ESM_PRIVATE_KEY_FILE"] = str(key_file)
            res = subprocess.run(
                [
                    "bash",
                    str(SCRIPT_PATH),
                    "--plugin",
                    "plugin-tables-pro",
                    "--version",
                    "v1.2.3-rc.1",
                    "--source-date-epoch",
                    "1700000000",
                    "--out-dir",
                    str(out_dir),
                ],
                cwd=REPO_ROOT,
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")

            pkg = out_dir / "plugin-tables-pro-1.2.3-rc.1-trusted-esm.fdbpkg"
            self.assertTrue(pkg.is_file())
            with tarfile.open(pkg, "r:gz") as tf:
                for m in tf.getmembers():
                    self.assertEqual(m.mtime, 1700000000)
                embedded = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                self.assertEqual(embedded["version"], "1.2.3-rc.1")
                sig_doc = json.loads(tf.extractfile("signature.ed25519").read().decode("utf-8"))
                self.assertEqual(sig_doc["signed_at"], "2023-11-14T22:13:20Z")

            # Verify SHA256SUMS matches actual files on disk.
            for line in (out_dir / "SHA256SUMS").read_text(encoding="utf-8").splitlines():
                expected_hash, fname = line.split("  ", 1)
                actual_hash = hashlib.sha256((out_dir / fname).read_bytes()).hexdigest()
                self.assertEqual(actual_hash, expected_hash)

            self.assertEqual(vm.verify_dist_packages(out_dir), [])

        self.assertEqual(
            (REPO_ROOT / "plugin-tables-pro" / "fdbase-extension.json").read_text(encoding="utf-8"),
            orig_manifest,
        )

    def test_04_packed_manifest_is_gold_conformance_compatible(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "dist"
            res = subprocess.run(
                [
                    "bash",
                    str(SCRIPT_PATH),
                    "--plugin",
                    "plugin-tables-pro",
                    "--out-dir",
                    str(out_dir),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)

            pkg = out_dir / "plugin-tables-pro-1.0.0-trusted-esm.fdbpkg"
            extracted_manifest = pathlib.Path(tmp) / "fdbase-extension.json"
            with tarfile.open(pkg, "r:gz") as tf:
                extracted_manifest.write_bytes(tf.extractfile("fdbase-extension.json").read())

            # Validate Gold 10/10 invariants on the packed manifest directly.
            m = json.loads(extracted_manifest.read_text(encoding="utf-8"))
            self.assertEqual(m["schemaVersion"], "fdbase.ext/v2")
            self.assertEqual(m["license"], "Apache-2.0")
            self.assertTrue(m["name"]["en"] and m["name"]["zh-CN"])
            self.assertTrue(m["description"]["en"] and m["description"]["zh-CN"])
            self.assertEqual(m["ui"]["renderMode"], "trusted_esm")
            self.assertEqual(m["ui"]["entry"], "index.mjs")
            self.assertIn("base.field.schema_changed", m["events"]["subscribes"])
            self.assertEqual(m["permissions"]["egressDomains"], [])

            # If a v2-capable fdbase-conformance binary is provided via env, run live Gold 10/10 gate.
            conf_bin = os.environ.get("FDBASE_CONFORMANCE_BIN", "").strip()
            if conf_bin and pathlib.Path(conf_bin).is_file():
                conf_res = subprocess.run(
                    [conf_bin, "manifest", str(extracted_manifest)],
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(conf_res.returncode, 0, f"conformance failed:\n{conf_res.stdout}\n{conf_res.stderr}")
                self.assertIn("Certification: Gold", conf_res.stdout)
                self.assertIn("10 passed | 0 failed", conf_res.stdout)

    def test_05_rejects_nested_entry_and_missing_schema_changed_contract(self) -> None:
        import shutil

        def run_with_mutated_manifest(mutator) -> subprocess.CompletedProcess[str]:
            with tempfile.TemporaryDirectory() as tmp:
                fake_root = pathlib.Path(tmp) / "repo"
                fake_root.mkdir()
                shutil.copyfile(REPO_ROOT / "LICENSE", fake_root / "LICENSE")
                dst_plugin = fake_root / "plugin-tables-pro"
                shutil.copytree(REPO_ROOT / "plugin-tables-pro", dst_plugin)
                m_path = dst_plugin / "fdbase-extension.json"
                data = json.loads(m_path.read_text(encoding="utf-8"))
                mutator(data)
                m_path.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")

                env = os.environ.copy()
                env["FDBASE_PLUGINS_ROOT"] = str(fake_root)
                return subprocess.run(
                    [
                        "bash",
                        str(SCRIPT_PATH),
                        "--plugin",
                        "plugin-tables-pro",
                        "--out-dir",
                        str(pathlib.Path(tmp) / "out"),
                    ],
                    cwd=REPO_ROOT,
                    env=env,
                    capture_output=True,
                    text=True,
                )

        # 1. Nested entry with '/' must be rejected.
        res_nested = run_with_mutated_manifest(lambda d: d["ui"].__setitem__("entry", "src/index.mjs"))
        self.assertNotEqual(res_nested.returncode, 0)
        self.assertIn("single-segment", res_nested.stderr)

        # 2. Missing base.field.schema_changed subscription must be rejected.
        res_evt = run_with_mutated_manifest(lambda d: d["events"].__setitem__("subscribes", ["base.record.upserted"]))
        self.assertNotEqual(res_evt.returncode, 0)
        self.assertIn("base.field.schema_changed", res_evt.stderr)

    def test_06_accepts_unified_fdbase_signing_private_key_b64_raw_seed(self) -> None:
        kp = generate_ed25519_keypair()
        # Extract raw 32-byte Ed25519 seed from PKCS#8 PEM to mirror unified FDBASE_SIGNING_PRIVATE_KEY_B64 secrets.
        code = """
const crypto = require("node:crypto");
const pem = require("node:fs").readFileSync(0, "utf8");
const der = crypto.createPrivateKey(pem).export({ format: "der", type: "pkcs8" });
process.stdout.write(der.subarray(der.length - 32).toString("base64"));
"""
        seed_b64 = subprocess.run(["node", "-e", code], input=kp["privPem"], capture_output=True, text=True, check=True).stdout.strip()

        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            env = {
                k: v for k, v in os.environ.items()
                if not k.startswith("FDBASE_TRUSTED_ESM_") and not k.startswith("FDBASE_SIGNING_")
            }
            env["FDBASE_SIGNING_PRIVATE_KEY_B64"] = seed_b64
            res = subprocess.run(
                [
                    "bash",
                    str(SCRIPT_PATH),
                    "--plugin",
                    "plugin-tables-pro",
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
            pkg = out_dir / "plugin-tables-pro-1.0.0-trusted-esm.fdbpkg"
            with tarfile.open(pkg, "r:gz") as tf:
                sig_doc = json.loads(tf.extractfile("signature.ed25519").read().decode("utf-8"))
                checksums_bytes = tf.extractfile("checksums.json").read()
            self.assertEqual(sig_doc["key_id"], kp["keyId"])
            self.assertTrue(verify_ed25519_sig(kp["pubPem"], checksums_bytes, sig_doc["signature_b64"]))


if __name__ == "__main__":
    unittest.main()
