from __future__ import annotations

import json
import pathlib

PLUGIN_DIR = pathlib.Path(__file__).resolve().parent.parent


def test_manifest_v2_required_fields_and_security():
    manifest = json.loads((PLUGIN_DIR / "fdbase-extension.json").read_text(encoding="utf-8"))
    assert manifest["schemaVersion"] == "fdbase.ext/v2"
    assert manifest["id"] == "fdbase.ext-local-asr"
    assert manifest["slug"] == "ext-local-asr"
    assert manifest["license"] == "Apache-2.0"
    assert manifest["runtime"]["tier"] == "sidecar"
    assert manifest["runtime"]["transport"] == "reverse_ws"

    assert manifest["name"]["en"] and manifest["name"]["zh-CN"]
    assert manifest["description"]["en"] and manifest["description"]["zh-CN"]

    # Zero egress and least-privilege scopes
    perms = manifest["permissions"]
    assert perms["egressDomains"] == []
    assert perms["scopes"] == ["space:read"]

    # All 4 ASR tools declared
    tool_names = {t["name"] for t in manifest["tools"]}
    assert tool_names == {
        "asr.transcribe",
        "asr.reprocess",
        "asr.extract_voiceprint",
        "asr.evolve_diff",
    }
    for t in manifest["tools"]:
        assert t["risk_level"] == "L0"
        assert t["read_only"] is True

    # All secret-like configSchema fields must declare x-secret: true
    props = manifest["configSchema"]["properties"]
    for key, spec in props.items():
        if any(tok in key.lower() for tok in ("secret", "token", "password", "key")):
            assert spec.get("x-secret") is True, f"{key} missing x-secret: true"
            assert spec.get("writeOnly") is True, f"{key} missing writeOnly: true"


def test_docs_icon_and_container_hardening():
    for rel in ("README.md", "README.zh-CN.md", "icon.svg", "LICENSE", "Dockerfile", "compose.local-asr-gpu.yml"):
        p = PLUGIN_DIR / rel
        assert p.is_file() and p.stat().st_size > 0, f"missing {rel}"

    icon = (PLUGIN_DIR / "icon.svg").read_text(encoding="utf-8")
    assert "<svg" in icon and "</svg>" in icon
    assert "<script" not in icon.lower()

    dockerfile = (PLUGIN_DIR / "Dockerfile").read_text(encoding="utf-8")
    assert "USER 10002:10002" in dockerfile
    assert "chmod 0700 /tmp/fdbase-asr" in dockerfile
    assert "--no-deps" not in dockerfile
    assert ".[gpu]" in dockerfile

    compose = (PLUGIN_DIR / "compose.local-asr-gpu.yml").read_text(encoding="utf-8")
    assert 'user: "10002:10002"' in compose
    assert "no-new-privileges:true" in compose
    assert "ALL" in compose
    assert "mode=0700" in compose
