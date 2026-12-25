#!/usr/bin/env python3
"""Validate all FDBase plugin manifests and repository hygiene."""

from __future__ import annotations

import argparse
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
                f"{rel}: version {version!r} drifts from {pyproject.relative_to(REPO_ROOT)} ({m_py.group(1).strip()!r})"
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

    # Guard against Shell plugin-registry.ts firstSeg="apps" route collisions and
    # missing render_tier on remote L2 iframe workbenches.
    ui_slots = data.get("uiSlots") or []
    if isinstance(ui_slots, list):
        app_path_nav_keys: dict[str, set[str]] = {}
        for idx, slot in enumerate(ui_slots):
            if not isinstance(slot, dict):
                continue
            slot_kind = str(slot.get("slot", "") or "").strip()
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


def scan_hygiene() -> list[str]:
    errs: list[str] = []
    skip_dirs = {".git", "dist", "bin", "node_modules"}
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


def validate_package_tier2_version_wiring(repo_root: pathlib.Path = REPO_ROOT) -> list[str]:
    """Verify package-tier2.sh reads per-plugin versions instead of hardcoding a default version."""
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


def verify_dist_packages(dist_dir: pathlib.Path) -> list[str]:
    """Verify every .fdbpkg in dist_dir has filename version == embedded manifest version and valid checksums."""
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

                if "checksums.json" not in names:
                    errs.append(f"{pkg.name}: missing checksums.json")
                else:
                    sums = json.loads(tf.extractfile("checksums.json").read().decode("utf-8"))
                    if sums.get("algorithm") != "sha256":
                        errs.append(f"{pkg.name}: unsupported checksum algorithm {sums.get('algorithm')!r}")
                    for rel, expected in (sums.get("files") or {}).items():
                        member = tf.extractfile(rel)
                        if member is None:
                            errs.append(f"{pkg.name}: checksums.json references missing file {rel!r}")
                            continue
                        actual = hashlib.sha256(member.read()).hexdigest()
                        if actual != expected:
                            errs.append(f"{pkg.name}:{rel}: sha256 mismatch")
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
    args = parser.parse_args(argv)

    manifests = sorted(REPO_ROOT.glob("*/fdbase-extension.json"))
    if len(manifests) < 41:
        print(f"ERROR: expected >= 41 plugin manifests, found {len(manifests)}", file=sys.stderr)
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
        errors.extend(verify_dist_packages(args.verify_dist))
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
