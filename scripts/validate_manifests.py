#!/usr/bin/env python3
"""Validate all FDBase plugin manifests and repository hygiene."""

from __future__ import annotations

import ipaddress
import json
import pathlib
import re
import sys

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent

SECRET_FIELD_HINTS = (
    "secret",
    "token",
    "password",
    "passwd",
    "api_key",
    "apikey",
    "private_key",
    "access_key",
)

FORBIDDEN_PATTERNS = [
    (re.compile(r"/Users/"), "local macOS path"),
    (re.compile(r"realchendahuang/fdbase"), "stale personal module path"),
    (re.compile(r"\bghp_[A-Za-z0-9]{20,}\b"), "GitHub personal access token"),
    (re.compile(r"\bsk-[A-Za-z0-9]{20,}\b"), "API secret key"),
]


def validate_egress_domain(pattern: str) -> str | None:
    p = pattern.strip().lower().rstrip(".")
    if not p or p in ("*", "*.*"):
        return f"egress domain {pattern!r} is too permissive"
    if any(ch in p for ch in " /\\:@?#"):
        return f"egress domain {pattern!r} must be a bare hostname or *.suffix"
    check_host = p[2:] if p.startswith("*.") else p
    if "*" in check_host or (p.startswith("*.") and "." not in check_host):
        return f"invalid wildcard egress domain {pattern!r}"
    try:
        ipaddress.ip_address(check_host)
        return f"egress domain {pattern!r} must not be a raw IP literal"
    except ValueError:
        pass
    if check_host in ("localhost", "metadata.google.internal", "metadata.goog") or check_host.endswith(".localhost"):
        return f"egress domain {pattern!r} targets forbidden local/metadata host"
    return None


MAX_ICON_SVG_BYTES = 16 * 1024

UNSAFE_SVG_PATTERNS = [
    (re.compile(r"<\s*(?:script|foreignObject|iframe|object|embed)\b", re.IGNORECASE), "forbidden SVG tag"),
    (re.compile(r"\bon[a-z]{2,24}\s*=", re.IGNORECASE), "inline SVG event handler"),
    (re.compile(r"javascript\s*:", re.IGNORECASE), "javascript: URI in SVG"),
    (re.compile(r"(?:xlink:)?href\s*=\s*[\"']\s*https?:", re.IGNORECASE), "external URL reference in SVG"),
]


def validate_extension_docs_and_icon(ext_dir: pathlib.Path) -> list[str]:
    errs: list[str] = []
    rel_dir = str(ext_dir.relative_to(REPO_ROOT))
    for req_doc in ("README.md", "README.zh-CN.md"):
        doc_path = ext_dir / req_doc
        if not doc_path.is_file() or not doc_path.read_text(encoding="utf-8").strip():
            errs.append(f"{rel_dir}: missing or empty required {req_doc} (Extension Standard v1)")

    icon_path = ext_dir / "icon.svg"
    if not icon_path.is_file():
        errs.append(f"{rel_dir}: missing required icon.svg (Extension Standard v1)")
    else:
        raw = icon_path.read_bytes()
        if len(raw) == 0 or len(raw) > MAX_ICON_SVG_BYTES:
            errs.append(f"{rel_dir}/icon.svg: size must be 1..{MAX_ICON_SVG_BYTES} bytes")
        else:
            try:
                svg_text = raw.decode("utf-8")
            except UnicodeDecodeError:
                errs.append(f"{rel_dir}/icon.svg: must be valid UTF-8")
            else:
                if "<svg" not in svg_text.lower() or "</svg>" not in svg_text.lower():
                    errs.append(f"{rel_dir}/icon.svg: missing <svg> root element")
                for pat, label in UNSAFE_SVG_PATTERNS:
                    if pat.search(svg_text):
                        errs.append(f"{rel_dir}/icon.svg: {label}")
    return errs


def validate_manifest(path: pathlib.Path) -> list[str]:
    errs: list[str] = []
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:
        return [f"{path.relative_to(REPO_ROOT)}: invalid JSON: {exc}"]

    rel = str(path.relative_to(REPO_ROOT))
    schema_ver = data.get("schemaVersion", "")
    if schema_ver not in ("fdbase.ext/v1", "fdbase.ext/v2"):
        errs.append(f"{rel}: unsupported schemaVersion {schema_ver!r}")

    for req in ("id", "slug", "version", "license"):
        if not str(data.get(req, "")).strip():
            errs.append(f"{rel}: missing required field {req!r}")

    if data.get("license") != "Apache-2.0":
        errs.append(f"{rel}: expected Apache-2.0 license, got {data.get('license')!r}")

    for i18n_field in ("name", "description"):
        obj = data.get(i18n_field)
        if not isinstance(obj, dict) or not obj.get("en") or not obj.get("zh-CN"):
            errs.append(f"{rel}: {i18n_field} must include both 'en' and 'zh-CN'")

    runtime = data.get("runtime")
    tier = runtime.get("tier") if isinstance(runtime, dict) else None
    ui = data.get("ui")
    is_trusted_esm = isinstance(ui, dict) and ui.get("renderMode") == "trusted_esm"
    if is_trusted_esm:
        if not isinstance(runtime, dict) or tier != "declarative" or runtime.get("transport") != "none":
            errs.append(f"{rel}: trusted_esm plugin must declare runtime.tier='declarative' and runtime.transport='none'")
        sdk_range = str(ui.get("hostSdkRange") or data.get("hostSdkRange") or "").strip()
        if not sdk_range:
            errs.append(f"{rel}: trusted_esm plugin must declare hostSdkRange")
        platforms = ui.get("platforms")
        if not isinstance(platforms, list) or not platforms or not set(platforms).issubset({"web", "desktop", "mobile"}):
            errs.append(f"{rel}: trusted_esm plugin ui.platforms must be a non-empty subset of web|desktop|mobile")
        if not str(ui.get("mobileFallback", "")).strip():
            errs.append(f"{rel}: trusted_esm plugin must declare ui.mobileFallback")
        entry = str(ui.get("entry", "")).strip()
        if not entry or ".." in pathlib.PurePosixPath(entry).parts or entry.startswith("/") or "://" in entry:
            errs.append(f"{rel}: trusted_esm plugin ui.entry {entry!r} must be a safe relative path")
        elif not (path.parent / entry).is_file():
            errs.append(f"{rel}: trusted_esm plugin ui.entry {entry!r} does not exist")
        egress = (data.get("permissions") or {}).get("egressDomains") or []
        if egress:
            errs.append(f"{rel}: trusted_esm frontend plugin must not declare extraneous permissions.egressDomains")
    elif not isinstance(runtime, dict) or tier not in ("sidecar", "container"):
        errs.append(f"{rel}: runtime.tier must be 'sidecar', 'container', or 'declarative' (for Tier 1.5 trusted_esm)")

    props = (data.get("configSchema") or {}).get("properties") or {}
    if isinstance(props, dict):
        for field_name, field_def in props.items():
            lower = field_name.lower()
            if any(hint in lower for hint in SECRET_FIELD_HINTS):
                if not isinstance(field_def, dict) or field_def.get("x-secret") is not True:
                    errs.append(f"{rel}: secret-like configSchema field {field_name!r} must declare x-secret: true")

    provides = data.get("provides") or []
    if isinstance(provides, list) and "cap.kb.connector/v1" in provides:
        egress = (data.get("permissions") or {}).get("egressDomains") or []
        if not egress:
            errs.append(f"{rel}: cap.kb.connector/v1 plugin must declare permissions.egressDomains")
        for dom in egress:
            d_err = validate_egress_domain(str(dom))
            if d_err:
                errs.append(f"{rel}: {d_err}")

    return errs


def scan_hygiene() -> list[str]:
    errs: list[str] = []
    skip_dirs = {".git", "dist", "bin"}
    self_path = pathlib.Path(__file__).resolve()
    for p in sorted(REPO_ROOT.rglob("*")):
        if any(part in skip_dirs for part in p.parts) or not p.is_file():
            continue
        if p.resolve() == self_path:
            continue
        try:
            text = p.read_text(encoding="utf-8")
        except UnicodeDecodeError:
            continue
        for pat, label in FORBIDDEN_PATTERNS:
            if pat.search(text):
                errs.append(f"{p.relative_to(REPO_ROOT)}: matched forbidden {label}")
    return errs


def main() -> int:
    manifests = sorted(REPO_ROOT.glob("*/fdbase-extension.json"))
    if len(manifests) < 40:
        print(f"ERROR: expected >= 40 plugin manifests, found {len(manifests)}", file=sys.stderr)
        return 1

    errors: list[str] = []
    seen_slugs: set[str] = set()
    for m in manifests:
        errors.extend(validate_manifest(m))
        errors.extend(validate_extension_docs_and_icon(m.parent))
        try:
            slug = json.loads(m.read_text(encoding="utf-8")).get("slug", "")
            if slug in seen_slugs:
                errors.append(f"duplicate plugin slug {slug!r}")
            seen_slugs.add(slug)
        except Exception:
            pass

    errors.extend(scan_hygiene())

    if errors:
        for e in errors:
            print(f"FAIL: {e}", file=sys.stderr)
        return 1

    print(f"PLUGINS_MANIFEST_PASS: {len(manifests)} plugin manifests validated, 0 hygiene issues.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
