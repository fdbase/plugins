#!/usr/bin/env bash
set -euo pipefail

# Deterministic Tier 1.5 Trusted ESM .fdbpkg packager & Ed25519 signer.
# Packages official first-party Trusted ESM plugins (default: plugin-tables-pro) with:
#   - Fixed SOURCE_DATE_EPOCH (default 0) and lexicographically sorted PAX tar.gz
#   - Strict single-segment asset filename enforcement (zero '/' in archive members)
#   - ManifestV2 + entry + base.field.schema_changed contract verification
#   - checksums.json + SHA256SUMS integrity manifests
#   - Optional Ed25519 signing (OfficialSignatureDocument JSON in signature.ed25519)
#     and mandatory public-key self-verification via built-in Node crypto.

REPO_ROOT="${FDBASE_PLUGINS_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
PLUGIN_SLUG="plugin-tables-pro"
VERSION_OVERRIDE=""
OUT_DIR="${REPO_ROOT}/dist"
SOURCE_DATE_EPOCH_VAL="${SOURCE_DATE_EPOCH:-0}"
SIGN_TARGET="checksums"
REQUIRE_SIGNATURE=0
MAX_ASSET_BYTES=$((16 * 1024 * 1024))

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]
  --plugin <slug>              Trusted ESM plugin directory/slug (default: plugin-tables-pro)
  --version <semver>           Override package version without leading v (default: read from fdbase-extension.json)
  --out-dir <path>             Output directory (default: ./dist)
  --source-date-epoch <epoch>  Fixed UNIX timestamp for deterministic archive & signed_at (default: \${SOURCE_DATE_EPOCH:-0})
  --sign-target <kind>         Payload signed by Ed25519: checksums | manifest (default: checksums)
  --require-signature          Fail closed if no Ed25519 private key environment variable is set
  -h, --help                   Show this help message

Signing environment variables (optional unless --require-signature is set):
  FDBASE_TRUSTED_ESM_PRIVATE_KEY_PEM   Ed25519 PKCS#8 PEM (raw or base64-encoded PEM/seed)
  FDBASE_TRUSTED_ESM_PRIVATE_KEY_FILE  Path to Ed25519 PKCS#8 PEM or base64 key file
  FDBASE_SIGNING_PRIVATE_KEY_B64       Fallback Ed25519 private key (PKCS#8 PEM or raw 32/64-byte base64)
  FDBASE_SIGNING_PRIVATE_KEY_FILE      Fallback path to Ed25519 private key file
  FDBASE_TRUSTED_ESM_PUBLIC_KEY_PEM    Optional Ed25519 SPKI PEM for explicit self-verification
  FDBASE_TRUSTED_ESM_PUBLIC_KEY_FILE   Optional path to Ed25519 SPKI PEM file
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --plugin) PLUGIN_SLUG="$2"; shift 2 ;;
    --version) VERSION_OVERRIDE="${2#v}"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    --source-date-epoch) SOURCE_DATE_EPOCH_VAL="$2"; shift 2 ;;
    --sign-target) SIGN_TARGET="$2"; shift 2 ;;
    --require-signature) REQUIRE_SIGNATURE=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: unknown argument: $1" >&2; usage; exit 2 ;;
  esac
done

if [[ ! "${SOURCE_DATE_EPOCH_VAL}" =~ ^[0-9]+$ ]]; then
  echo "ERROR: invalid --source-date-epoch '${SOURCE_DATE_EPOCH_VAL}' (expected non-negative integer)" >&2
  exit 2
fi

if [[ "${SIGN_TARGET}" != "checksums" && "${SIGN_TARGET}" != "manifest" ]]; then
  echo "ERROR: invalid --sign-target '${SIGN_TARGET}' (expected checksums or manifest)" >&2
  exit 2
fi

if [[ -n "${VERSION_OVERRIDE}" && ! "${VERSION_OVERRIDE}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "ERROR: invalid SemVer version '${VERSION_OVERRIDE}'" >&2
  exit 2
fi

PLUGIN_DIR="${REPO_ROOT}/${PLUGIN_SLUG}"
if [[ ! -d "${PLUGIN_DIR}" ]]; then
  echo "ERROR: plugin directory not found: ${PLUGIN_DIR}" >&2
  exit 2
fi

mkdir -p "${OUT_DIR}"
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/fdbase-trusted-esm-pkg.XXXXXX")"
trap 'rm -rf "${WORK_DIR}"' EXIT

STAGE_DIR="${WORK_DIR}/stage"
mkdir -p "${STAGE_DIR}"

# 1. Validate ManifestV2, entry, base.field.schema_changed contract, and single-segment assets,
#    then stage deterministic files and emit checksums.json + SHA256SUMS.
RESOLVED_VERSION="$(python3 - "${REPO_ROOT}" "${PLUGIN_SLUG}" "${VERSION_OVERRIDE}" "${STAGE_DIR}" "${MAX_ASSET_BYTES}" <<'PY'
import hashlib
import json
import os
import pathlib
import re
import shutil
import sys

repo_root = pathlib.Path(sys.argv[1])
slug = sys.argv[2].strip()
version_override = sys.argv[3].strip()
stage_dir = pathlib.Path(sys.argv[4])
max_asset_bytes = int(sys.argv[5])

plugin_dir = repo_root / slug
manifest_path = plugin_dir / "fdbase-extension.json"
if not manifest_path.is_file() or manifest_path.is_symlink():
    raise SystemExit(f"ERROR: {slug} is missing regular file fdbase-extension.json")

SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$")
PLUGIN_ID_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,62}[a-z0-9]$")
ASSET_NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{3,127}$")
ESM_ASSET_EXTS = (".js", ".mjs", ".css", ".map")
ENTRY_EXTS = (".js", ".mjs")


def validate_plugin_id(pid: str) -> None:
    if not PLUGIN_ID_RE.match(pid) or ".." in pid or "--" in pid:
        raise SystemExit(f"ERROR: invalid Trusted ESM plugin slug/id {pid!r}")


def validate_single_segment_filename(name: str, require_esm_ext: bool = False) -> None:
    if not name or "/" in name or "\\" in name or ".." in name or "\x00" in name:
        raise SystemExit(f"ERROR: asset filename {name!r} must be a single-segment name with no '/'")
    if os.path.basename(name) != name or name.startswith("."):
        raise SystemExit(f"ERROR: asset filename {name!r} must not be hidden or contain directory segments")
    if require_esm_ext:
        if not (4 <= len(name) <= 128) or not ASSET_NAME_RE.match(name):
            raise SystemExit(f"ERROR: ESM asset {name!r} violates ValidateTrustedESMAssetName")
        if not name.lower().endswith(ESM_ASSET_EXTS):
            raise SystemExit(f"ERROR: ESM asset {name!r} has disallowed extension")


validate_plugin_id(slug)

try:
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
except Exception as exc:
    raise SystemExit(f"ERROR: failed to parse {manifest_path}: {exc}")

if manifest.get("schemaVersion") != "fdbase.ext/v2":
    raise SystemExit(f"ERROR: expected schemaVersion='fdbase.ext/v2', got {manifest.get('schemaVersion')!r}")
if str(manifest.get("slug", "")).strip() != slug:
    raise SystemExit(f"ERROR: manifest slug {manifest.get('slug')!r} != {slug!r}")
if manifest.get("license") != "Apache-2.0":
    raise SystemExit(f"ERROR: expected Apache-2.0 license, got {manifest.get('license')!r}")

manifest_version = str(manifest.get("version", "")).strip()
if not SEMVER_RE.match(manifest_version):
    raise SystemExit(f"ERROR: invalid manifest SemVer version {manifest_version!r}")
pkg_version = version_override or manifest_version

runtime = manifest.get("runtime")
if not isinstance(runtime, dict) or runtime.get("tier") != "declarative" or runtime.get("transport") != "none":
    raise SystemExit("ERROR: Tier 1.5 trusted_esm manifest must declare runtime.tier='declarative' and runtime.transport='none'")

ui = manifest.get("ui")
if not isinstance(ui, dict) or ui.get("renderMode") != "trusted_esm":
    raise SystemExit("ERROR: manifest must declare ui.renderMode='trusted_esm'")

host_sdk_range = str(ui.get("hostSdkRange") or manifest.get("hostSdkRange") or "").strip()
if not host_sdk_range:
    raise SystemExit("ERROR: trusted_esm manifest must declare hostSdkRange")

platforms = ui.get("platforms")
if not isinstance(platforms, list) or not platforms or not set(platforms).issubset({"web", "desktop", "mobile"}):
    raise SystemExit("ERROR: ui.platforms must be a non-empty subset of web|desktop|mobile")

if not str(ui.get("mobileFallback", "")).strip():
    raise SystemExit("ERROR: ui.mobileFallback must be non-empty")

egress = (manifest.get("permissions") or {}).get("egressDomains") or []
if egress:
    raise SystemExit("ERROR: trusted_esm plugin must declare empty permissions.egressDomains")

entry = str(ui.get("entry", "")).strip()
validate_single_segment_filename(entry, require_esm_ext=True)
if not entry.lower().endswith(ENTRY_EXTS):
    raise SystemExit(f"ERROR: ui.entry {entry!r} must be a .js or .mjs file")

entry_path = plugin_dir / entry
if not entry_path.is_file() or entry_path.is_symlink():
    raise SystemExit(f"ERROR: ui.entry file {entry!r} does not exist as a regular file in {slug}")
if entry_path.stat().st_size > max_asset_bytes:
    raise SystemExit(f"ERROR: ui.entry {entry!r} exceeds {max_asset_bytes} bytes")

# Validate uiSlots entries for trusted_esm slots.
for idx, slot in enumerate(manifest.get("uiSlots") or []):
    if not isinstance(slot, dict):
        continue
    if slot.get("renderMode") == "trusted_esm":
        slot_entry = str(slot.get("entry", "")).strip()
        validate_single_segment_filename(slot_entry, require_esm_ext=True)
        if not slot_entry.lower().endswith(ENTRY_EXTS):
            raise SystemExit(f"ERROR: uiSlots[{idx}].entry {slot_entry!r} must be a .js or .mjs file")
        slot_path = plugin_dir / slot_entry
        if not slot_path.is_file() or slot_path.is_symlink():
            raise SystemExit(f"ERROR: uiSlots[{idx}].entry {slot_entry!r} not found in {slug}")

# Validate base.field.schema_changed event subscription contract.
events = manifest.get("events") or {}
subscribes = events.get("subscribes") or []
if "base.field.schema_changed" not in subscribes:
    raise SystemExit("ERROR: trusted_esm tables plugin must subscribe to 'base.field.schema_changed' in events.subscribes")
entry_src = entry_path.read_text(encoding="utf-8")
if "base.field.schema_changed" not in entry_src:
    raise SystemExit(f"ERROR: entry asset {entry!r} must reference 'base.field.schema_changed' contract")

# Stage manifest (without mutating source manifest on --version override).
staged_manifest = stage_dir / "fdbase-extension.json"
if pkg_version == manifest_version:
    shutil.copyfile(manifest_path, staged_manifest)
else:
    manifest["version"] = pkg_version
    staged_manifest.write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")

# Discover and stage all top-level Trusted ESM assets (.js/.mjs/.css/.map) — strictly single-segment, non-symlink.
esm_assets = []
for child in sorted(plugin_dir.iterdir(), key=lambda p: p.name):
    if child.is_dir():
        # Never pack nested subdirectories (e.g. src/, test/) into Tier 1.5 flat asset bundles.
        continue
    if child.name.lower().endswith(ESM_ASSET_EXTS):
        if child.is_symlink() or not child.is_file():
            raise SystemExit(f"ERROR: ESM asset {child.name!r} must be a regular non-symlink file")
        validate_single_segment_filename(child.name, require_esm_ext=True)
        if child.stat().st_size > max_asset_bytes:
            raise SystemExit(f"ERROR: ESM asset {child.name!r} exceeds {max_asset_bytes} bytes")
        shutil.copyfile(child, stage_dir / child.name)
        esm_assets.append(child.name)

if entry not in esm_assets:
    raise SystemExit(f"ERROR: entry asset {entry!r} was not staged")

# Stage required extension metadata/docs (strictly single-segment filenames).
for req_file in ("icon.svg", "README.md"):
    src = plugin_dir / req_file
    if not src.is_file() or src.is_symlink():
        raise SystemExit(f"ERROR: {slug} is missing required {req_file}")
    validate_single_segment_filename(req_file)
    shutil.copyfile(src, stage_dir / req_file)

zh_readme = plugin_dir / "README.zh-CN.md"
if zh_readme.is_file() and not zh_readme.is_symlink():
    validate_single_segment_filename("README.zh-CN.md")
    shutil.copyfile(zh_readme, stage_dir / "README.zh-CN.md")

license_path = repo_root / "LICENSE"
if not license_path.is_file():
    raise SystemExit("ERROR: repository LICENSE file not found")
shutil.copyfile(license_path, stage_dir / "LICENSE")

# Final single-segment check across every staged file before hashing.
staged_files = []
for root, dirs, filenames in os.walk(stage_dir):
    if dirs:
        raise SystemExit(f"ERROR: nested subdirectories are forbidden in Tier 1.5 bundle: {dirs}")
    for name in sorted(filenames):
        validate_single_segment_filename(name)
        staged_files.append((name, os.path.join(root, name)))

checksums = {}
for name, full in staged_files:
    h = hashlib.sha256()
    with open(full, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    checksums[name] = h.hexdigest()

checksums_path = stage_dir / "checksums.json"
checksums_path.write_text(
    json.dumps({"algorithm": "sha256", "files": checksums}, indent=2, sort_keys=True) + "\n",
    encoding="utf-8",
)

# Emit SHA256SUMS inside stage covering every staged file + checksums.json.
sha_lines = []
for name in sorted(list(checksums.keys()) + ["checksums.json"]):
    full = stage_dir / name
    h = hashlib.sha256()
    h.update(full.read_bytes())
    sha_lines.append(f"{h.hexdigest()}  {name}")
(stage_dir / "SHA256SUMS").write_text("\n".join(sha_lines) + "\n", encoding="utf-8")

print(pkg_version)
PY
)"

# 2. Optional Ed25519 signing + mandatory public-key self-verification.
HAS_SIGN_KEY=0
if [[ -n "${FDBASE_TRUSTED_ESM_PRIVATE_KEY_PEM:-}" || -n "${FDBASE_TRUSTED_ESM_PRIVATE_KEY_FILE:-}" || -n "${FDBASE_SIGNING_PRIVATE_KEY_B64:-}" || -n "${FDBASE_SIGNING_PRIVATE_KEY_FILE:-}" ]]; then
  HAS_SIGN_KEY=1
fi

if [[ "${REQUIRE_SIGNATURE}" -eq 1 && "${HAS_SIGN_KEY}" -eq 0 ]]; then
  echo "ERROR: --require-signature was specified, but no Ed25519 signing key env (FDBASE_TRUSTED_ESM_PRIVATE_KEY_* or FDBASE_SIGNING_PRIVATE_KEY_*) is set" >&2
  exit 2
fi

SIGNED_FILE_PATH=""
if [[ "${HAS_SIGN_KEY}" -eq 1 ]]; then
  if [[ "${SIGN_TARGET}" == "manifest" ]]; then
    TARGET_PAYLOAD="${STAGE_DIR}/fdbase-extension.json"
  else
    TARGET_PAYLOAD="${STAGE_DIR}/checksums.json"
  fi
  SIG_STAGE_PATH="${STAGE_DIR}/signature.ed25519"
  node - "${TARGET_PAYLOAD}" "${SIG_STAGE_PATH}" "${SOURCE_DATE_EPOCH_VAL}" <<'NODE'
const crypto = require("node:crypto");
const fs = require("node:fs");

const [payloadPath, sigOutPath, epochStr] = process.argv.slice(2);
const ED25519_PKCS8_PREFIX = Buffer.from("302e020100300506032b657004220420", "hex");
const ED25519_SPKI_PREFIX = Buffer.from("302a300506032b6570032100", "hex");

function loadRawKeyMaterial(rawEnvs, fileEnvs) {
  for (const val of rawEnvs) {
    if (val && val.trim() !== "") return val.trim();
  }
  for (const fp of fileEnvs) {
    if (fp && fp.trim() !== "") return fs.readFileSync(fp.trim(), "utf8").trim();
  }
  return "";
}

function parseEd25519PrivateKey(material) {
  if (!material) throw new Error("missing Ed25519 private key");
  if (material.includes("-----BEGIN ")) {
    return crypto.createPrivateKey(material.replace(/\\n/g, "\n"));
  }
  const decoded = Buffer.from(material, "base64");
  const asUtf8 = decoded.toString("utf8").trim();
  if (asUtf8.includes("-----BEGIN ")) {
    return crypto.createPrivateKey(asUtf8);
  }
  if (decoded.length === 32 || decoded.length === 64) {
    const seed = decoded.subarray(0, 32);
    return crypto.createPrivateKey({
      key: Buffer.concat([ED25519_PKCS8_PREFIX, seed]),
      format: "der",
      type: "pkcs8",
    });
  }
  // Try raw PKCS#8 DER.
  try {
    return crypto.createPrivateKey({ key: decoded, format: "der", type: "pkcs8" });
  } catch {
    throw new Error("Ed25519 private key is neither valid PEM, PKCS#8 DER, nor base64 32/64-byte key");
  }
}

function parseEd25519PublicKey(material) {
  if (!material) return null;
  if (material.includes("-----BEGIN ")) {
    return crypto.createPublicKey(material.replace(/\\n/g, "\n"));
  }
  const decoded = Buffer.from(material, "base64");
  const asUtf8 = decoded.toString("utf8").trim();
  if (asUtf8.includes("-----BEGIN ")) {
    return crypto.createPublicKey(asUtf8);
  }
  if (decoded.length === 32) {
    return crypto.createPublicKey({
      key: Buffer.concat([ED25519_SPKI_PREFIX, decoded]),
      format: "der",
      type: "spki",
    });
  }
  return crypto.createPublicKey({ key: decoded, format: "der", type: "spki" });
}

const privMaterial = loadRawKeyMaterial(
  [process.env.FDBASE_TRUSTED_ESM_PRIVATE_KEY_PEM, process.env.FDBASE_SIGNING_PRIVATE_KEY_B64],
  [process.env.FDBASE_TRUSTED_ESM_PRIVATE_KEY_FILE, process.env.FDBASE_SIGNING_PRIVATE_KEY_FILE],
);
const privKey = parseEd25519PrivateKey(privMaterial);
if (privKey.asymmetricKeyType !== "ed25519") {
  throw new Error(`expected ed25519 private key, got ${privKey.asymmetricKeyType}`);
}

const derivedPub = crypto.createPublicKey(privKey);
const pubMaterial = loadRawKeyMaterial(
  [process.env.FDBASE_TRUSTED_ESM_PUBLIC_KEY_PEM, process.env.FDBASE_SIGNING_PUBLIC_KEY_B64],
  [process.env.FDBASE_TRUSTED_ESM_PUBLIC_KEY_FILE, process.env.FDBASE_SIGNING_PUBLIC_KEY_FILE],
);
const verifyPub = parseEd25519PublicKey(pubMaterial) || derivedPub;
if (verifyPub.asymmetricKeyType !== "ed25519") {
  throw new Error(`expected ed25519 public key, got ${verifyPub.asymmetricKeyType}`);
}

// Compute canonical 16-hex-char key_id = first 8 bytes of SHA-256(raw 32-byte Ed25519 public key),
// matching Go server/internal/ext/manifest.KeyIDFromEd25519PublicKey.
const spkiDer = derivedPub.export({ format: "der", type: "spki" });
const rawPub32 = spkiDer.subarray(spkiDer.length - 32);
const keyId = crypto.createHash("sha256").update(rawPub32).digest("hex").slice(0, 16);

const payload = fs.readFileSync(payloadPath);
const sigBuf = crypto.sign(null, payload, privKey);
if (sigBuf.length !== 64) {
  throw new Error(`unexpected Ed25519 signature length: ${sigBuf.length}`);
}

// Mandatory public-key self-verification before writing artifact.
const verified = crypto.verify(null, payload, verifyPub, sigBuf);
if (!verified) {
  throw new Error("Ed25519 self-verification failed against public key");
}

const epochSec = Number.parseInt(epochStr, 10);
const signedAt = new Date(epochSec * 1000).toISOString().replace(/\.\d{3}Z$/, "Z");

// Canonical OfficialSignatureDocument JSON envelope.
const doc = {
  algorithm: "ed25519",
  key_id: keyId,
  signature_b64: sigBuf.toString("base64"),
  signed_at: signedAt,
};
fs.writeFileSync(sigOutPath, JSON.stringify(doc, null, 2) + "\n", "utf8");
console.log(`SIGNED ${sigOutPath} (key_id=${keyId}, target=${payloadPath.split("/").pop()}, verified=true)`);
NODE

  SIGNED_FILE_PATH="${OUT_DIR}/signature.ed25519"
  cp "${SIG_STAGE_PATH}" "${SIGNED_FILE_PATH}"
fi

# 3. Deterministic PAX tar.gz packaging with fixed SOURCE_DATE_EPOCH and single-segment audit.
OUT_PKG="${OUT_DIR}/${PLUGIN_SLUG}-${RESOLVED_VERSION}-trusted-esm.fdbpkg"
python3 - "${STAGE_DIR}" "${OUT_PKG}" "${PLUGIN_SLUG}" "${RESOLVED_VERSION}" "${SOURCE_DATE_EPOCH_VAL}" "${MAX_ASSET_BYTES}" <<'PY'
import gzip
import hashlib
import json
import os
import sys
import tarfile

stage_dir, out_file, expected_slug, expected_version, epoch_s, max_bytes_s = sys.argv[1:7]
epoch = int(epoch_s)
max_bytes = int(max_bytes_s)

entries = []
for root, dirs, filenames in os.walk(stage_dir):
    if dirs:
        raise SystemExit(f"ERROR: forbidden nested directories in stage: {dirs}")
    for name in filenames:
        if "/" in name or "\\" in name or ".." in name or name.startswith("."):
            raise SystemExit(f"ERROR: non-single-segment member forbidden: {name!r}")
        entries.append((name, os.path.join(root, name)))
entries.sort(key=lambda x: x[0])

with open(out_file, "wb") as raw_f:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw_f, mtime=epoch) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as tf:
            for rel, full in entries:
                st = os.stat(full)
                ti = tarfile.TarInfo(name=rel)
                ti.size = st.st_size
                ti.mtime = epoch
                ti.uid = 0
                ti.gid = 0
                ti.uname = ""
                ti.gname = ""
                ti.mode = 0o644
                with open(full, "rb") as f:
                    tf.addfile(ti, f)

# Post-pack verification: assert every tar member is a single-segment filename and manifest matches.
size = os.path.getsize(out_file)
if size > max_bytes:
    raise SystemExit(f"ERROR: {out_file} is {size} bytes, exceeding Trusted ESM limit ({max_bytes} bytes)")

with tarfile.open(out_file, "r:gz") as tf:
    names = tf.getnames()
    for name in names:
        if "/" in name or "\\" in name or ".." in name or name.startswith("."):
            raise SystemExit(f"ERROR: packed archive contains invalid non-single-segment member {name!r}")
    if "fdbase-extension.json" not in names or "checksums.json" not in names or "SHA256SUMS" not in names:
        raise SystemExit(f"ERROR: packed archive missing required manifest/checksum files: {names}")
    manifest = json.loads(tf.extractfile("fdbase-extension.json").read().decode("utf-8"))
    if manifest.get("slug") != expected_slug or manifest.get("version") != expected_version:
        raise SystemExit(f"ERROR: packed manifest mismatch {manifest.get('slug')}@{manifest.get('version')}")

h = hashlib.sha256()
with open(out_file, "rb") as f:
    for chunk in iter(lambda: f.read(65536), b""):
        h.update(chunk)

print(f"PACKED {os.path.basename(out_file)} ({size} bytes, sha256={h.hexdigest()})")
PY

# 4. Write deterministic SHA256SUMS in OUT_DIR covering all .fdbpkg and signature.ed25519 artifacts.
python3 - "${OUT_DIR}" <<'PY'
import hashlib
import os
import sys

out_dir = sys.argv[1]
artifacts = sorted(
    f for f in os.listdir(out_dir)
    if f.endswith(".fdbpkg") or f == "signature.ed25519"
)
lines = []
for name in artifacts:
    h = hashlib.sha256()
    with open(os.path.join(out_dir, name), "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    lines.append(f"{h.hexdigest()}  {name}")

sums_path = os.path.join(out_dir, "SHA256SUMS")
with open(sums_path, "w", encoding="utf-8") as f:
    f.write("\n".join(lines) + ("\n" if lines else ""))
print(f"WROTE SHA256SUMS ({len(lines)} artifact(s))")
PY
