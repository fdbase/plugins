#!/usr/bin/env python3
"""Validate all FDBase plugin manifests, packaging invariants, and repository hygiene."""

from __future__ import annotations

import argparse
import base64
import hashlib
import ipaddress
import json
import pathlib
import re
import sys
import tarfile

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$")
HARDCODED_DEFAULT_VERSION_RE = re.compile(r'^\s*VERSION=["\']?[0-9]+\.[0-9]+\.[0-9]+', re.MULTILINE)
PYPROJECT_VERSION_RE = re.compile(r'^\s*version\s*=\s*["\']([^"\']+)["\']', re.MULTILINE)
CAP_TOKEN_RE = re.compile(r"^[a-z0-9][a-z0-9._:/-]{1,126}[a-z0-9]$")
SCOPE_RE = re.compile(r"^[a-z0-9][a-z0-9._:-]{1,126}[a-z0-9]$")
PG_CAP_RE = re.compile(r"^pg\.[a-z0-9_]+:[a-z0-9_.-]+$")
APP_SCHEMA_RE = re.compile(r"^app_[a-z][a-z0-9_]{0,47}$")

STANDARD_12_UI_SLOTS = frozenset(
    {
        "nav.workspace",
        "nav.operations",
        "view.route",
        "space.rightPanel",
        "space.previewTab",
        "space.fileBadge",
        "space.fileAction",
        "resource.drawer",
        "hub.toolRenderer",
        "hub.contextProvider",
        "command.provider",
        "settings.opsSection",
    }
)

SCHEMA_COMBINATORS = ("allOf", "anyOf", "oneOf")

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

RESERVED_EVENT_SUBSCRIPTION_PREFIXES = ("approval.", "core.", "system.")

FORBIDDEN_PATTERNS = [
    (re.compile(r"/Users/"), "local macOS path"),
    (re.compile(r"realchendahuang/fdbase"), "stale personal module path"),
    (re.compile(r"github\.com/fdbase/fdbase/server/internal/"), "forbidden host internal import"),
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
    if "." not in check_host and check_host != "localhost":
        return f"egress domain {pattern!r} must be a fully qualified hostname"
    try:
        ipaddress.ip_address(check_host)
        return f"egress domain {pattern!r} must not be a raw IP literal"
    except ValueError:
        pass
    if (
        check_host in ("localhost", "metadata.google.internal", "metadata.goog", "instance-data")
        or check_host.endswith(".localhost")
        or check_host.endswith(".internal")
        and check_host.startswith("metadata.")
    ):
        return f"egress domain {pattern!r} targets forbidden local/metadata host"
    return None


def _invalid_secret_schema_type(node: dict) -> str:
    raw_type = node.get("type")
    if raw_type is None:
        return ""
    if isinstance(raw_type, str):
        if raw_type != "" and raw_type != "string":
            return raw_type
        return ""
    if isinstance(raw_type, list):
        if not raw_type:
            return "[]"
        has_string = False
        for item in raw_type:
            if not isinstance(item, str):
                return repr(raw_type)
            if item == "string":
                has_string = True
            elif item != "null":
                return item
        if not has_string:
            return repr(raw_type)
        return ""
    return repr(raw_type)


def validate_config_schema_secrets(node: object, rel: str, path: str = "", leaf_key: str = "") -> list[str]:
    """Recursively validate x-secret annotations across properties, items, and allOf/anyOf/oneOf."""
    errs: list[str] = []
    if not isinstance(node, dict):
        return errs

    if leaf_key:
        lower = leaf_key.lower()
        if any(hint in lower for hint in SECRET_FIELD_HINTS):
            if node.get("x-secret") is not True:
                errs.append(f"{rel}: secret-like configSchema field {path!r} must declare x-secret: true")

    if node.get("x-secret") is True:
        bad_type = _invalid_secret_schema_type(node)
        if bad_type:
            errs.append(
                f"{rel}: configSchema secret field {path or '<root>'!r} must have type 'string', got {bad_type!r}"
            )

    props = node.get("properties")
    if isinstance(props, dict):
        for k, child in props.items():
            child_path = f"{path}.{k}" if path else str(k)
            if not isinstance(child, dict):
                lower = str(k).lower()
                if any(hint in lower for hint in SECRET_FIELD_HINTS):
                    errs.append(f"{rel}: secret-like configSchema field {child_path!r} must declare x-secret: true")
                continue
            errs.extend(validate_config_schema_secrets(child, rel, child_path, str(k)))

    items = node.get("items")
    if isinstance(items, dict):
        item_path = f"{path}[]" if path else "[]"
        errs.extend(validate_config_schema_secrets(items, rel, item_path, ""))
    elif isinstance(items, list):
        for idx, sub in enumerate(items):
            if isinstance(sub, dict):
                item_path = f"{path}[{idx}]" if path else f"[{idx}]"
                errs.extend(validate_config_schema_secrets(sub, rel, item_path, ""))

    for comb in SCHEMA_COMBINATORS:
        comb_list = node.get(comb)
        if isinstance(comb_list, list):
            for sub in comb_list:
                if isinstance(sub, dict):
                    errs.extend(validate_config_schema_secrets(sub, rel, path, ""))

    return errs


def matches_app_schema_name(schema_name: str, slug: str) -> bool:
    if not APP_SCHEMA_RE.match(schema_name):
        return False
    canonical_full = "app_" + slug.replace("-", "_")
    if schema_name == canonical_full:
        return True
    if slug.startswith("ext-"):
        canonical_short = "app_" + slug[4:].replace("-", "_")
        if schema_name == canonical_short:
            return True
    return False


MAX_ICON_SVG_BYTES = 16 * 1024

UNSAFE_SVG_PATTERNS = [
    (re.compile(r"<\s*(?:script|foreignObject|iframe|object|embed)\b", re.IGNORECASE), "forbidden SVG tag"),
    (re.compile(r"\bon[a-z]{2,24}\s*=", re.IGNORECASE), "inline SVG event handler"),
    (re.compile(r"javascript\s*:", re.IGNORECASE), "javascript: URI in SVG"),
    (re.compile(r"(?:xlink:)?href\s*=\s*[\"']\s*https?:", re.IGNORECASE), "external URL reference in SVG"),
]


def validate_extension_docs_and_icon(ext_dir: pathlib.Path, repo_root: pathlib.Path = REPO_ROOT) -> list[str]:
    errs: list[str] = []
    rel_dir = str(ext_dir.relative_to(repo_root))
    for req_doc in ("README.md", "README.zh-CN.md"):
        doc_path = ext_dir / req_doc
        if not doc_path.is_file() or not doc_path.read_text(encoding="utf-8").strip():
            errs.append(f"{rel_dir}: missing or empty required {req_doc} (Extension Standard v1)")

    license_path = ext_dir / "LICENSE"
    if not license_path.is_file():
        errs.append(f"{rel_dir}: missing required LICENSE (Apache-2.0 per-plugin license gate)")
    else:
        lic_text = license_path.read_text(encoding="utf-8", errors="replace")
        if not lic_text.strip() or "Apache License" not in lic_text or "Version 2.0" not in lic_text:
            errs.append(f"{rel_dir}/LICENSE: must be a non-empty Apache License Version 2.0 file")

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


def validate_manifest(path: pathlib.Path, repo_root: pathlib.Path = REPO_ROOT) -> list[str]:
    errs: list[str] = []
    try:
        rel = str(path.relative_to(repo_root))
    except ValueError:
        rel = str(path)
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:
        return [f"{rel}: invalid JSON: {exc}"]

    if not isinstance(data, dict):
        return [f"{rel}: top-level manifest must be a JSON object"]

    schema_ver = data.get("schemaVersion", "")
    if schema_ver not in ("fdbase.ext/v1", "fdbase.ext/v2"):
        errs.append(f"{rel}: unsupported schemaVersion {schema_ver!r}")

    for req in ("id", "slug", "version", "license"):
        if not str(data.get(req, "")).strip():
            errs.append(f"{rel}: missing required field {req!r}")

    slug = str(data.get("slug", "")).strip()
    if slug and slug != path.parent.name:
        errs.append(f"{rel}: slug {slug!r} does not match directory {path.parent.name!r}")

    version = str(data.get("version", "")).strip()
    if version and not SEMVER_RE.match(version):
        errs.append(f"{rel}: invalid SemVer version {version!r}")

    pyproject = path.parent / "pyproject.toml"
    if pyproject.is_file() and version:
        m_py = PYPROJECT_VERSION_RE.search(pyproject.read_text(encoding="utf-8"))
        if m_py and m_py.group(1).strip() != version:
            errs.append(
                f"{rel}: version {version!r} drifts from {pyproject.relative_to(repo_root)} ({m_py.group(1).strip()!r})"
            )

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

    if slug.startswith("channel-"):
        if schema_ver != "fdbase.ext/v2":
            errs.append(f"{rel}: channel plugin must declare schemaVersion 'fdbase.ext/v2', got {schema_ver!r}")
        endpoint = str((runtime or {}).get("endpoint", "")).strip() if isinstance(runtime, dict) else ""
        if "/api/v1/ext/channels/" in endpoint or not endpoint.endswith("/api/v1/ext/wire/ws"):
            errs.append(
                f"{rel}: channel plugin runtime.endpoint must target /api/v1/ext/wire/ws, got {endpoint!r}"
            )
        if not (path.parent / "main.go").is_file():
            errs.append(f"{rel}: standalone channel plugin missing entrypoint {path.parent.name}/main.go")

    # Recursive x-secret validation across properties, items, and allOf/anyOf/oneOf.
    config_schema = data.get("configSchema")
    if config_schema is not None:
        if not isinstance(config_schema, dict):
            errs.append(f"{rel}: configSchema must be a JSON object")
        else:
            errs.extend(validate_config_schema_secrets(config_schema, rel))

    # Universal egressDomains SSRF/wildcard/IP/localhost/IMDS validation for ALL plugins.
    permissions = data.get("permissions")
    if permissions is not None and not isinstance(permissions, dict):
        errs.append(f"{rel}: permissions must be a JSON object")
        egress_raw = []
    else:
        egress_raw = (permissions or {}).get("egressDomains")
        if egress_raw is None:
            egress_raw = []
        elif not isinstance(egress_raw, list):
            errs.append(f"{rel}: permissions.egressDomains must be a list of domain patterns")
            egress_raw = []
    for dom in egress_raw:
        if not isinstance(dom, str):
            errs.append(f"{rel}: permissions.egressDomains entry {dom!r} must be a string")
            continue
        d_err = validate_egress_domain(dom)
        if d_err:
            errs.append(f"{rel}: {d_err}")

    # V2 capability syntax, duplicate detection, and immediate self-cycle checks.
    provides = data.get("provides")
    seen_provides: set[str] = set()
    if provides is not None:
        if not isinstance(provides, list):
            errs.append(f"{rel}: provides must be a list of capability identifiers")
            provides = []
        else:
            for idx, cap in enumerate(provides):
                if not isinstance(cap, str) or not CAP_TOKEN_RE.match(cap):
                    errs.append(f"{rel}: provides[{idx}] {cap!r} is an invalid capability token")
                    continue
                if cap in seen_provides:
                    errs.append(f"{rel}: provides[{idx}] duplicates capability {cap!r}")
                seen_provides.add(cap)
                if cap.startswith("ext:"):
                    rest = re.split(r"[.:/]", cap[4:], maxsplit=1)[0]
                    if rest and slug and rest != slug:
                        errs.append(f"{rel}: provides[{idx}] {cap!r} must match own provider 'ext:{slug}'")

    if "cap.kb.connector/v1" in seen_provides and not egress_raw:
        errs.append(f"{rel}: cap.kb.connector/v1 plugin must declare permissions.egressDomains")

    requires = data.get("requires")
    if requires is not None:
        if not isinstance(requires, list):
            errs.append(f"{rel}: requires must be a list of capability identifiers")
        else:
            seen_req: set[str] = set()
            for idx, req in enumerate(requires):
                if not isinstance(req, str) or not CAP_TOKEN_RE.match(req):
                    errs.append(f"{rel}: requires[{idx}] {req!r} is an invalid capability token")
                    continue
                if slug and req == slug:
                    errs.append(f"{rel}: requires[{idx}] {req!r} creates immediate self-dependency on own slug")
                if req in seen_provides:
                    errs.append(f"{rel}: requires[{idx}] {req!r} creates immediate self-dependency with provides")
                if req in seen_req:
                    errs.append(f"{rel}: requires[{idx}] duplicates capability {req!r}")
                seen_req.add(req)

    opt_requires = data.get("optionalRequires")
    if opt_requires is not None:
        if not isinstance(opt_requires, list):
            errs.append(f"{rel}: optionalRequires must be a list of capability identifiers")
        else:
            seen_opt: set[str] = set()
            for idx, opt in enumerate(opt_requires):
                if not isinstance(opt, str) or not CAP_TOKEN_RE.match(opt):
                    errs.append(f"{rel}: optionalRequires[{idx}] {opt!r} is an invalid capability token")
                    continue
                if slug and opt == slug:
                    errs.append(f"{rel}: optionalRequires[{idx}] {opt!r} creates immediate self-dependency on own slug")
                if opt in seen_provides:
                    errs.append(f"{rel}: optionalRequires[{idx}] {opt!r} creates immediate self-dependency with provides")
                if opt in seen_opt:
                    errs.append(f"{rel}: optionalRequires[{idx}] duplicates capability {opt!r}")
                seen_opt.add(opt)

    declared_scopes = data.get("declaredScopes")
    if declared_scopes is not None:
        if not isinstance(declared_scopes, list):
            errs.append(f"{rel}: declaredScopes must be a list of scope identifiers")
        else:
            seen_scopes: set[str] = set()
            for idx, sc in enumerate(declared_scopes):
                if not isinstance(sc, str) or not SCOPE_RE.match(sc):
                    errs.append(f"{rel}: declaredScopes[{idx}] {sc!r} is an invalid scope")
                    continue
                if sc in seen_scopes:
                    errs.append(f"{rel}: declaredScopes[{idx}] duplicates scope {sc!r}")
                seen_scopes.add(sc)

    pg_caps = data.get("pgCapabilities")
    if pg_caps is not None:
        if not isinstance(pg_caps, list):
            errs.append(f"{rel}: pgCapabilities must be a list of 'pg.<kind>:<name>' entries")
        else:
            seen_pg: set[str] = set()
            for idx, pgc in enumerate(pg_caps):
                if not isinstance(pgc, str) or not PG_CAP_RE.match(pgc):
                    errs.append(
                        f"{rel}: pgCapabilities[{idx}] {pgc!r} must match 'pg.<kind>:<name>' (e.g. 'pg.extension:vector')"
                    )
                    continue
                if pgc in seen_pg:
                    errs.append(f"{rel}: pgCapabilities[{idx}] duplicates capability {pgc!r}")
                seen_pg.add(pgc)

    # Forbid any plugin from subscribing to host-reserved events (approval.*/core.*/system.*).
    events = data.get("events")
    if events is not None:
        if not isinstance(events, dict):
            errs.append(f"{rel}: events must be a JSON object")
        else:
            subscribes = events.get("subscribes")
            if subscribes is not None:
                if not isinstance(subscribes, list):
                    errs.append(f"{rel}: events.subscribes must be a list of event names")
                else:
                    for idx, ev in enumerate(subscribes):
                        if not isinstance(ev, str) or not ev.strip():
                            errs.append(f"{rel}: events.subscribes[{idx}] {ev!r} must be a non-empty string")
                            continue
                        ev_norm = ev.strip().lower()
                        if ev_norm.startswith(RESERVED_EVENT_SUBSCRIPTION_PREFIXES):
                            errs.append(
                                f"{rel}: events.subscribes[{idx}] {ev!r} subscribes to forbidden host-reserved event "
                                f"(prefixes: {', '.join(RESERVED_EVENT_SUBSCRIPTION_PREFIXES)})"
                            )

    storage = data.get("storage")
    if storage is not None:
        if not isinstance(storage, dict):
            errs.append(f"{rel}: storage must be a JSON object")
        elif storage.get("pgIsolation") == "app_schema":
            schema_name = str(storage.get("schemaName", "") or "").strip()
            if not schema_name:
                errs.append(f"{rel}: storage.pgIsolation='app_schema' requires non-empty storage.schemaName")
            elif slug and not matches_app_schema_name(schema_name, slug):
                expected = "app_" + slug.replace("-", "_")
                errs.append(
                    f"{rel}: storage.schemaName {schema_name!r} does not match slug {slug!r} (expected {expected!r})"
                )

    # Validate canonical 12 UI Shell slots, /apps/ nav_key uniqueness, and L2 iframe render_tier.
    ui_slots = data.get("uiSlots")
    if ui_slots is not None and not isinstance(ui_slots, list):
        errs.append(f"{rel}: uiSlots must be a list")
    elif isinstance(ui_slots, list):
        app_path_nav_keys: dict[str, set[str]] = {}
        for idx, slot in enumerate(ui_slots):
            if not isinstance(slot, dict):
                errs.append(f"{rel}: uiSlots[{idx}] must be an object")
                continue
            slot_kind = str(slot.get("slot", "") or "").strip()
            if slot_kind not in STANDARD_12_UI_SLOTS:
                errs.append(
                    f"{rel}: uiSlots[{idx}] non-standard ui slot {slot_kind!r} (must be one of the 12 canonical UI Shell slots)"
                )
            slot_path = str(slot.get("path", "") or "").strip()
            slot_entry = str(slot.get("entry", "") or "").strip()
            slot_props = slot.get("props") if isinstance(slot.get("props"), dict) else {}

            if slot_kind in ("nav.workspace", "nav.operations", "view.route") and slot_path.startswith("/apps/"):
                nav_key = str(slot_props.get("nav_key", "") or "").strip()
                if not nav_key or nav_key.lower() == "apps":
                    errs.append(
                        f"{rel}: uiSlots[{idx}] ({slot.get('id', slot_kind)}) with path {slot_path!r} "
                        "must declare a unique non-'apps' props.nav_key"
                    )
                else:
                    app_path_nav_keys.setdefault(slot_path, set()).add(nav_key)

                route_slugs = slot_props.get("route_slugs")
                if (
                    not isinstance(route_slugs, list)
                    or not route_slugs
                    or not all(isinstance(s, str) and s.strip() for s in route_slugs)
                    or route_slugs[0].strip().lower() == "apps"
                ):
                    errs.append(
                        f"{rel}: uiSlots[{idx}] ({slot.get('id', slot_kind)}) with path {slot_path!r} "
                        "must declare non-empty props.route_slugs with a non-'apps' primary slug"
                    )

            if slot_kind == "view.route" and slot_entry and slot_props.get("render_mode") == "iframe":
                render_tier = str(slot_props.get("render_tier", "") or "").strip()
                if render_tier not in ("l2_iframe", "l3_iframe"):
                    errs.append(
                        f"{rel}: uiSlots[{idx}] ({slot.get('id', slot_kind)}) iframe view.route "
                        f"must declare props.render_tier='l2_iframe' (or 'l3_iframe'), got {render_tier!r}"
                    )

        for app_path, keys in app_path_nav_keys.items():
            if len(keys) > 1:
                errs.append(
                    f"{rel}: slots sharing path {app_path!r} declare mismatched props.nav_key values: {sorted(keys)}"
                )

    return errs


def scan_hygiene(repo_root: pathlib.Path = REPO_ROOT) -> list[str]:
    errs: list[str] = []
    skip_dirs = {".git", ".gemini-task", "dist", "bin", "node_modules", "__pycache__", ".pytest_cache"}
    self_path = pathlib.Path(__file__).resolve()
    test_validator_path = (repo_root / "scripts" / "test_validate_manifests.py").resolve()
    for p in sorted(repo_root.rglob("*")):
        if any(part in skip_dirs for part in p.parts) or not p.is_file():
            continue
        rp = p.resolve()
        if rp == self_path or rp == test_validator_path:
            continue
        try:
            text = p.read_text(encoding="utf-8")
        except UnicodeDecodeError:
            continue
        for pat, label in FORBIDDEN_PATTERNS:
            if pat.search(text):
                errs.append(f"{p.relative_to(repo_root)}: matched forbidden {label}")
    return errs


def validate_package_tier2_version_wiring(repo_root: pathlib.Path = REPO_ROOT) -> list[str]:
    """Verify package-tier2.sh covers every sidecar plugin and avoids hardcoded default versions."""
    errs: list[str] = []
    script_path = repo_root / "scripts" / "package-tier2.sh"
    if not script_path.is_file():
        return ["scripts/package-tier2.sh: file not found"]

    text = script_path.read_text(encoding="utf-8")
    if HARDCODED_DEFAULT_VERSION_RE.search(text):
        errs.append("scripts/package-tier2.sh: must not hardcode a default SemVer VERSION= fallback")
    if "cmd/fdbase-channel-plugin" in text:
        errs.append("scripts/package-tier2.sh: must package standalone ./channel-<slug> binaries instead of cmd/fdbase-channel-plugin")

    m_plugins = re.search(r"ALL_PLUGINS=\((.*?)\)", text, re.DOTALL)
    if not m_plugins:
        errs.append("scripts/package-tier2.sh: could not parse ALL_PLUGINS array")
        return errs

    pkg_slugs = re.findall(r'"([a-z0-9-]+)"', m_plugins.group(1))
    if not pkg_slugs:
        errs.append("scripts/package-tier2.sh: ALL_PLUGINS array is empty")
        return errs

    pkg_set = set(pkg_slugs)
    for manifest_path in sorted(repo_root.glob("*/fdbase-extension.json")):
        try:
            data = json.loads(manifest_path.read_text(encoding="utf-8"))
        except Exception:
            continue
        slug = str(data.get("slug", "")).strip()
        tier = (data.get("runtime") or {}).get("tier")
        if tier == "sidecar" and slug and slug not in pkg_set:
            errs.append(f"scripts/package-tier2.sh: sidecar plugin {slug!r} missing from ALL_PLUGINS")

    for slug in pkg_slugs:
        manifest_path = repo_root / slug / "fdbase-extension.json"
        if not manifest_path.is_file():
            errs.append(f"scripts/package-tier2.sh: ALL_PLUGINS entry {slug!r} missing fdbase-extension.json")
            continue
        try:
            data = json.loads(manifest_path.read_text(encoding="utf-8"))
        except Exception as exc:
            errs.append(f"{slug}/fdbase-extension.json: invalid JSON: {exc}")
            continue
        ver = str(data.get("version", "")).strip()
        if not SEMVER_RE.match(ver):
            errs.append(f"{slug}/fdbase-extension.json: invalid SemVer version {ver!r}")
        if str(data.get("slug", "")).strip() != slug:
            errs.append(f"{slug}/fdbase-extension.json: slug {data.get('slug')!r} != {slug!r}")
    return errs


def _parse_checksums_doc(sums: object, pkg_name: str, errs: list[str]) -> dict[str, str]:
    if not isinstance(sums, dict) or not sums:
        errs.append(f"{pkg_name}: checksums.json must be a non-empty JSON object")
        return {}
    if "files" in sums and isinstance(sums["files"], dict):
        alg = sums.get("algorithm")
        if alg not in (None, "sha256"):
            errs.append(f"{pkg_name}: unsupported checksum algorithm {alg!r}")
        return {str(k): str(v) for k, v in sums["files"].items()}
    if all(isinstance(v, str) for v in sums.values()):
        return {str(k): str(v) for k, v in sums.items()}
    errs.append(f"{pkg_name}: malformed checksums.json structure")
    return {}


def verify_dist_packages(dist_dir: pathlib.Path, *, require_signature: bool = False) -> list[str]:
    """Verify every .fdbpkg in dist_dir has valid manifest version, package.json, checksums, and optional signature."""
    errs: list[str] = []
    if not dist_dir.is_dir():
        return [f"{dist_dir}: dist directory does not exist"]

    pkgs = sorted(dist_dir.glob("*.fdbpkg"))
    if not pkgs:
        return [f"{dist_dir}: no .fdbpkg archives found"]

    for pkg in pkgs:
        try:
            with tarfile.open(pkg, "r:gz") as tf:
                names = set(tf.getnames())
                if "fdbase-extension.json" not in names:
                    errs.append(f"{pkg.name}: missing fdbase-extension.json")
                    continue
                manifest = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
                slug = str(manifest.get("slug", "")).strip()
                version = str(manifest.get("version", "")).strip()
                if not slug or not SEMVER_RE.match(version):
                    errs.append(f"{pkg.name}: invalid embedded manifest slug={slug!r} version={version!r}")
                    continue

                stem = pkg.name[: -len(".fdbpkg")]
                expected_prefix = f"{slug}-{version}-"
                if not stem.startswith(expected_prefix):
                    errs.append(
                        f"{pkg.name}: archive filename version drifts from embedded manifest {slug}@{version}"
                    )
                else:
                    target_part = stem[len(expected_prefix) :]
                    if not re.match(r"^[a-z0-9]+-[a-z0-9]+$", target_part):
                        errs.append(f"{pkg.name}: unexpected target suffix {target_part!r} after {expected_prefix!r}")

                tier = (manifest.get("runtime") or {}).get("tier")
                if tier == "sidecar":
                    if "package.json" not in names:
                        errs.append(f"{pkg.name}: Tier 2 sidecar archive missing mandatory package.json")
                    else:
                        pkg_meta = json.loads(tf.extractfile("package.json").read().decode("utf-8"))
                        meta_os = str(pkg_meta.get("os", "")).strip()
                        meta_arch = str(pkg_meta.get("arch", "")).strip()
                        meta_ep = str(pkg_meta.get("entrypoint", "")).strip()
                        if not meta_os or not meta_arch or not meta_ep:
                            errs.append(f"{pkg.name}: package.json must declare non-empty os, arch, and entrypoint")
                        elif meta_ep not in names:
                            errs.append(f"{pkg.name}: package.json entrypoint {meta_ep!r} missing from archive")
                        elif stem.startswith(expected_prefix):
                            expected_target = f"{meta_os}-{meta_arch}"
                            if stem[len(expected_prefix) :] != expected_target:
                                errs.append(
                                    f"{pkg.name}: package.json target {expected_target!r} mismatches archive filename"
                                )

                if "checksums.json" not in names:
                    errs.append(f"{pkg.name}: missing checksums.json")
                else:
                    sums_doc = json.loads(tf.extractfile("checksums.json").read().decode("utf-8"))
                    entries = _parse_checksums_doc(sums_doc, pkg.name, errs)
                    for rel, expected in entries.items():
                        member = tf.extractfile(rel)
                        if member is None:
                            errs.append(f"{pkg.name}: checksums.json references missing file {rel!r}")
                            continue
                        actual = hashlib.sha256(member.read()).hexdigest()
                        if actual != expected:
                            errs.append(f"{pkg.name}:{rel}: sha256 mismatch")

                if require_signature and "signature.ed25519" not in names:
                    errs.append(f"{pkg.name}: missing required signature.ed25519")
                if "signature.ed25519" in names:
                    sig_doc = json.loads(tf.extractfile("signature.ed25519").read().decode("utf-8"))
                    if sig_doc.get("algorithm") != "ed25519":
                        errs.append(f"{pkg.name}: unsupported signature algorithm {sig_doc.get('algorithm')!r}")
                    sig_b64 = str(sig_doc.get("signature_b64", "")).strip()
                    try:
                        sig_bytes = base64.b64decode(sig_b64, validate=True)
                    except Exception:
                        sig_bytes = b""
                    if len(sig_bytes) != 64:
                        errs.append(f"{pkg.name}: signature.ed25519 signature_b64 must decode to 64 bytes")
                    if not str(sig_doc.get("key_id", "")).strip():
                        errs.append(f"{pkg.name}: signature.ed25519 missing key_id")
        except Exception as exc:
            errs.append(f"{pkg.name}: failed to inspect archive: {exc}")
    return errs


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Validate FDBase plugin manifests, version consistency, and hygiene.")
    parser.add_argument(
        "--verify-dist",
        type=pathlib.Path,
        default=None,
        help="Optional dist directory containing .fdbpkg archives to verify filename/manifest version consistency.",
    )
    parser.add_argument(
        "--require-signature",
        action="store_true",
        help="When combined with --verify-dist, require signature.ed25519 in every .fdbpkg archive.",
    )
    args = parser.parse_args(argv)

    manifests = sorted(REPO_ROOT.glob("*/fdbase-extension.json"))
    if len(manifests) < 49:
        print(f"ERROR: expected >= 49 plugin manifests, found {len(manifests)}", file=sys.stderr)
        return 1

    errors: list[str] = []
    seen_slugs: set[str] = set()
    seen_app_nav_keys: dict[str, str] = {}
    for m in manifests:
        errors.extend(validate_manifest(m))
        errors.extend(validate_extension_docs_and_icon(m.parent))
        try:
            doc = json.loads(m.read_text(encoding="utf-8"))
            slug = doc.get("slug", "")
            if slug in seen_slugs:
                errors.append(f"duplicate plugin slug {slug!r}")
            seen_slugs.add(slug)
            plugin_nav_keys: set[str] = set()
            for slot in doc.get("uiSlots") or []:
                if not isinstance(slot, dict):
                    continue
                if slot.get("slot") in ("nav.workspace", "nav.operations", "view.route") and str(slot.get("path", "")).startswith("/apps/"):
                    nk = str((slot.get("props") or {}).get("nav_key", "") or "").strip()
                    if nk:
                        plugin_nav_keys.add(nk)
            for nk in sorted(plugin_nav_keys):
                if nk in seen_app_nav_keys:
                    errors.append(
                        f"duplicate /apps/ nav_key {nk!r} across {seen_app_nav_keys[nk]!r} and {slug!r}"
                    )
                else:
                    seen_app_nav_keys[nk] = slug
        except Exception:
            pass

    errors.extend(validate_package_tier2_version_wiring(REPO_ROOT))
    if args.verify_dist is not None:
        errors.extend(verify_dist_packages(args.verify_dist, require_signature=args.require_signature))
    errors.extend(scan_hygiene())

    if errors:
        for e in errors:
            print(f"FAIL: {e}", file=sys.stderr)
        return 1

    extra = f", dist verified ({args.verify_dist})" if args.verify_dist is not None else ""
    print(f"PLUGINS_MANIFEST_PASS: {len(manifests)} plugin manifests validated, 0 hygiene issues{extra}.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
