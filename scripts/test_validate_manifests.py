#!/usr/bin/env python3
"""Unit tests for hardened manifest and hygiene checks in scripts/validate_manifests.py."""

from __future__ import annotations

import json
import pathlib
import sys
import tempfile
import unittest

SCRIPTS_DIR = pathlib.Path(__file__).resolve().parent
REPO_ROOT = SCRIPTS_DIR.parent
sys.path.insert(0, str(SCRIPTS_DIR))

import validate_manifests as vm  # noqa: E402


def _base_manifest(slug: str = "ext-sample") -> dict:
    return {
        "schemaVersion": "fdbase.ext/v2",
        "id": f"fdbase.{slug}",
        "slug": slug,
        "version": "1.0.0",
        "license": "Apache-2.0",
        "name": {"en": "Sample", "zh-CN": "示例"},
        "description": {"en": "Sample plugin", "zh-CN": "示例插件"},
        "runtime": {"tier": "sidecar", "transport": "unix_socket", "healthcheck": "/healthz"},
        "permissions": {"egressDomains": []},
    }


def _write_manifest(tmp: str, slug: str, data: dict) -> tuple[pathlib.Path, pathlib.Path]:
    root = pathlib.Path(tmp)
    pdir = root / slug
    pdir.mkdir(parents=True, exist_ok=True)
    mpath = pdir / "fdbase-extension.json"
    mpath.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")
    return root, mpath


class ValidateManifestsHardeningTest(unittest.TestCase):
    def test_01_universal_egress_domain_ssrf_checks_apply_to_non_kb_plugins(self) -> None:
        bad_domains = [
            "*",
            "*.*",
            "*.com",
            "169.254.169.254",
            "127.0.0.1",
            "localhost",
            "api.localhost",
            "metadata.google.internal",
            "metadata.goog",
            "https://api.example.com",
        ]
        for dom in bad_domains:
            with tempfile.TemporaryDirectory() as tmp:
                m = _base_manifest("ext-non-kb")
                m["provides"] = ["fdb.tool.provider"]
                m["permissions"]["egressDomains"] = [dom]
                root, mpath = _write_manifest(tmp, "ext-non-kb", m)
                errs = vm.validate_manifest(mpath, repo_root=root)
                self.assertTrue(errs, f"expected egress domain {dom!r} to be rejected on non-KB plugin")

    def test_02_recursive_x_secret_checks_properties_items_and_combinators(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            m = _base_manifest("ext-secret-check")
            m["configSchema"] = {
                "type": "object",
                "properties": {
                    "oauth": {
                        "type": "object",
                        "properties": {
                            "client_secret": {"type": "string"},
                        },
                    },
                    "accounts": {
                        "type": "array",
                        "items": {
                            "type": "object",
                            "properties": {
                                "api_token": {"type": "string"},
                            },
                        },
                    },
                    "auth": {
                        "oneOf": [
                            {
                                "type": "object",
                                "properties": {
                                    "private_key": {"type": "string"},
                                    "bad_secret_type": {"type": "integer", "x-secret": True},
                                },
                            }
                        ]
                    },
                },
            }
            root, mpath = _write_manifest(tmp, "ext-secret-check", m)
            errs = vm.validate_manifest(mpath, repo_root=root)
            joined = "\n".join(errs)
            self.assertIn("oauth.client_secret", joined)
            self.assertIn("accounts[].api_token", joined)
            self.assertIn("auth.private_key", joined)
            self.assertIn("must have type 'string'", joined)

    def test_03_v2_capabilities_cycles_scopes_pg_caps_uislots_and_storage(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            m = _base_manifest("ext-v2-check")
            m["provides"] = ["cap.sample/v1", "cap.sample/v1"]
            m["requires"] = ["cap.sample/v1", "ext-v2-check"]
            m["declaredScopes"] = ["BAD SCOPE", "space:read", "space:read"]
            m["pgCapabilities"] = ["not-pg-cap"]
            m["storage"] = {"pgIsolation": "app_schema", "schemaName": "app_other_plugin"}
            m["uiSlots"] = [{"id": "bad", "slot": "custom.nonstandard"}]
            root, mpath = _write_manifest(tmp, "ext-v2-check", m)
            errs = vm.validate_manifest(mpath, repo_root=root)
            joined = "\n".join(errs)
            self.assertIn("duplicates capability", joined)
            self.assertIn("self-dependency", joined)
            self.assertIn("invalid scope", joined)
            self.assertIn("pgCapabilities[0]", joined)
            self.assertIn("storage.schemaName", joined)
            self.assertIn("non-standard ui slot", joined)

    def test_04_scan_hygiene_catches_forbidden_host_internal_import(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            bad_go = root / "bad.go"
            bad_go.write_text(
                'package bad\nimport _ "github.com/fdbase/fdbase/server/internal/ext/wire"\n',
                encoding="utf-8",
            )
            errs = vm.scan_hygiene(root)
            self.assertTrue(any("forbidden host internal import" in e for e in errs), f"got: {errs}")

    def test_05_prebuilt_oci_preserves_executable_permissions(self) -> None:
        repo_root = pathlib.Path(__file__).resolve().parent.parent
        dockerfile = (repo_root / "Dockerfile").read_text(encoding="utf-8")
        self.assertIn(
            "COPY --chmod=0755 ${PREBUILT_DIR}/${PLUGIN_BIN}/${TARGETOS}-${TARGETARCH}/fdbase-plugin /usr/local/bin/fdbase-plugin",
            dockerfile,
        )
        release_yml = (repo_root / ".github" / "workflows" / "release.yml").read_text(encoding="utf-8")
        self.assertIn("find .prebuilt-oci -type f -name fdbase-plugin -exec chmod 0755 {} +", release_yml)

    def test_06_reserved_event_subscriptions_are_permanently_forbidden(self) -> None:
        forbidden = [
            "approval.created",
            "approval.decided",
            "approval.escalated",
            "core.host.shutdown",
            "system.audit.log",
        ]
        for ev in forbidden:
            with tempfile.TemporaryDirectory() as tmp:
                m = _base_manifest("ext-reserved-ev")
                m["events"] = {"subscribes": [ev, "conv.message.created"]}
                root, mpath = _write_manifest(tmp, "ext-reserved-ev", m)
                errs = vm.validate_manifest(mpath, repo_root=root)
                self.assertTrue(
                    any("forbidden host-reserved event" in e and ev in e for e in errs),
                    f"expected reserved event {ev!r} to be rejected, got: {errs}",
                )

        with tempfile.TemporaryDirectory() as tmp:
            m = _base_manifest("ext-valid-ev")
            m["events"] = {
                "subscribes": [
                    "conv.message.created",
                    "vfs.file.deleted",
                    "ext.ext-mail-archive.approval_command.detected",
                ]
            }
            root, mpath = _write_manifest(tmp, "ext-valid-ev", m)
            errs = vm.validate_manifest(mpath, repo_root=root)
            self.assertEqual(errs, [], f"expected valid event subscriptions to pass, got: {errs}")

    def test_07_plugin_subdirectory_must_contain_apache2_license(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            pdir = root / "ext-no-license"
            pdir.mkdir(parents=True, exist_ok=True)
            (pdir / "README.md").write_text("# Sample\n", encoding="utf-8")
            (pdir / "README.zh-CN.md").write_text("# 示例\n", encoding="utf-8")
            (pdir / "icon.svg").write_text('<svg xmlns="http://www.w3.org/2000/svg"></svg>\n', encoding="utf-8")

            errs_missing = vm.validate_extension_docs_and_icon(pdir, repo_root=root)
            self.assertTrue(any("missing required LICENSE" in e for e in errs_missing), f"got: {errs_missing}")

            (pdir / "LICENSE").write_text("MIT License\n", encoding="utf-8")
            errs_wrong = vm.validate_extension_docs_and_icon(pdir, repo_root=root)
            self.assertTrue(any("Apache License Version 2.0" in e for e in errs_wrong), f"got: {errs_wrong}")

            (pdir / "LICENSE").write_text("Apache License\nVersion 2.0, January 2004\n", encoding="utf-8")
            errs_ok = vm.validate_extension_docs_and_icon(pdir, repo_root=root)
            self.assertEqual(errs_ok, [], f"expected valid LICENSE to pass, got: {errs_ok}")


if __name__ == "__main__":
    unittest.main()
