#!/usr/bin/env bash
set -euo pipefail

# Deterministic per-arch Tier 2 .fdbpkg packager & Ed25519 signer (ADR-0005).
# Enforces <= 50 MiB per-architecture bundles (never fat multi-arch archives) with:
#   - Mandatory package.json ({os, arch, entrypoint}) for all Tier 2 plugins (incl. ext-local-asr)
#   - Flat checksums.json (map[string]string, sorted) + SHA256SUMS.txt
#   - Optional deterministic Ed25519 signature.ed25519 (--require-signature fail-closed)
#   - Deterministic PAX tar.gz metadata across macOS/Linux
#   - Optional --emit-binaries <dir> export for zero-QEMU binary-to-OCI assembly

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_DIR="${REPO_ROOT}/dist"
VERSION_OVERRIDE=""
TARGETS="linux/amd64,linux/arm64,darwin/arm64"
PLUGINS="all"
MAX_TIER2_BYTES=$((50 * 1024 * 1024))
SIGN_KEY_FILE="${FDBASE_SIGNING_PRIVATE_KEY_FILE:-${FDBASE_SIGNING_KEY_FILE:-}}"
SIGN_KEY_B64="${FDBASE_SIGNING_PRIVATE_KEY_B64:-${FDBASE_SIGNING_KEY_B64:-}}"
SIGN_KEY_ID="${FDBASE_SIGNING_KEY_ID:-}"
SIGNED_AT="${FDBASE_SIGNED_AT:-}"
SOURCE_DATE_EPOCH_VAL="${SOURCE_DATE_EPOCH:-0}"
REQUIRE_SIGNATURE=0
EMIT_BINARIES_DIR=""

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]
  --plugins <csv|all>          Plugins to package (default: all — 46 Tier 2 sidecars)
  --targets <csv>              OS/Arch targets (default: linux/amd64,linux/arm64,darwin/arm64)
  --version <semver>           Override package version without leading v (default: read per-plugin .version from fdbase-extension.json)
  --out-dir <path>             Output directory (default: ./dist)
  --emit-binaries <path>       Optional directory to copy compiled static binaries (<dir>/<slug>/<os>-<arch>/fdbase-plugin) for zero-QEMU OCI assembly
  --sign-key <path>            Ed25519 private key file (PKCS#8 PEM or base64; env: FDBASE_SIGNING_PRIVATE_KEY_FILE)
  --sign-key-b64 <b64>         Ed25519 private key base64/PEM (env: FDBASE_SIGNING_PRIVATE_KEY_B64)
  --key-id <id>                Optional key_id override (env: FDBASE_SIGNING_KEY_ID)
  --signed-at <rfc3339>        Optional RFC3339 signed_at timestamp (default: 1970-01-01T00:00:00Z for determinism)
  --source-date-epoch <epoch>  Fixed UNIX timestamp for deterministic archive metadata (default: \${SOURCE_DATE_EPOCH:-0})
  --require-signature          Fail closed if no Ed25519 signing key is configured
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --plugins) PLUGINS="$2"; shift 2 ;;
    --targets) TARGETS="$2"; shift 2 ;;
    --version) VERSION_OVERRIDE="${2#v}"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    --emit-binaries) EMIT_BINARIES_DIR="$2"; shift 2 ;;
    --sign-key) SIGN_KEY_FILE="$2"; shift 2 ;;
    --sign-key-b64) SIGN_KEY_B64="$2"; shift 2 ;;
    --key-id) SIGN_KEY_ID="$2"; shift 2 ;;
    --signed-at) SIGNED_AT="$2"; shift 2 ;;
    --source-date-epoch) SOURCE_DATE_EPOCH_VAL="$2"; shift 2 ;;
    --require-signature) REQUIRE_SIGNATURE=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: unknown argument: $1" >&2; usage; exit 2 ;;
  esac
done

ALL_PLUGINS=(
  "channel-slack"
  "channel-telegram"
  "channel-dingtalk"
  "channel-wechat-clawbot"
  "channel-discord"
  "channel-whatsapp-cloud"
  "channel-teams"
  "channel-feishu"
  "channel-wecom"
  "channel-email"
  "ext-conn-feishu-docs"
  "ext-conn-feishu-drive"
  "ext-conn-feishu-bitable"
  "ext-conn-gdrive"
  "ext-conn-notion"
  "ext-conn-confluence"
  "ext-conn-m365"
  "ext-office-preview"
  "ext-office-refinery-pro"
  "ext-office-tools"
  "ext-office-refinery-pro"
  "ext-office-wopi"
  "ext-office-wps"
  "ext-office-yozo"
  "ext-pm"
  "ext-conn-github"
  "ext-conn-linear"
  "ext-conn-jira"
  "ext-conn-feishu-project"
  "ext-external-portal"
  "ext-matrix-extractor"
  "ext-ambient-capture"
  "ext-atomic-handover"
  "ext-ceo-cockpit"
  "ext-scenario-sandbox"
  "ext-approval-flow"
  "ext-ai-exam-bench"
  "ext-ai-ledger"
  "ext-erp-sync"
  "ext-tencent-meeting"
  "ext-local-asr"
  "ext-webhook-ingest"
  "ext-slides"
  "ext-doc"
  "ext-whiteboard"
  "ext-sheet"
  "ext-mail-archive"
)

if [[ ! "${SOURCE_DATE_EPOCH_VAL}" =~ ^[0-9]+$ ]]; then
  echo "ERROR: invalid --source-date-epoch '${SOURCE_DATE_EPOCH_VAL}' (expected non-negative integer)" >&2
  exit 2
fi

if [[ -n "${VERSION_OVERRIDE}" && ! "${VERSION_OVERRIDE}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "ERROR: invalid SemVer version '${VERSION_OVERRIDE}'" >&2
  exit 2
fi

SIGN_ENABLED=0
if [[ -n "${SIGN_KEY_FILE}" || -n "${SIGN_KEY_B64}" ]]; then
  SIGN_ENABLED=1
elif [[ "${REQUIRE_SIGNATURE}" -eq 1 ]]; then
  echo "ERROR: --require-signature was specified, but neither --sign-key/--sign-key-b64 nor FDBASE_SIGNING_PRIVATE_KEY_{B64,FILE} is set" >&2
  exit 2
fi

SELECTED_PLUGINS=()
if [[ "${PLUGINS}" == "all" ]]; then
  SELECTED_PLUGINS=("${ALL_PLUGINS[@]}")
else
  IFS=',' read -r -a RAW_PLUGINS <<< "${PLUGINS}"
  for item in "${RAW_PLUGINS[@]}"; do
    trimmed="${item//[[:space:]]/}"
    if [[ -n "${trimmed}" ]]; then
      SELECTED_PLUGINS+=("${trimmed}")
    fi
  done
fi

if [[ "${#SELECTED_PLUGINS[@]}" -eq 0 ]]; then
  echo "ERROR: no plugins selected" >&2
  exit 2
fi

IFS=',' read -r -a TARGET_LIST <<< "${TARGETS}"

mkdir -p "${OUT_DIR}"
if [[ -n "${EMIT_BINARIES_DIR}" ]]; then
  mkdir -p "${EMIT_BINARIES_DIR}"
fi
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/fdbase-tier2-pkg.XXXXXX")"
trap 'rm -rf "${WORK_DIR}"' EXIT

SIGNER_BIN=""
if [[ "${SIGN_ENABLED}" -eq 1 ]]; then
  SIGNER_BIN="${WORK_DIR}/bin/fdbpkg-sign"
  mkdir -p "$(dirname "${SIGNER_BIN}")"
  (
    cd "${REPO_ROOT}"
    GOPROXY="${GOPROXY:-https://proxy.golang.org,direct}" \
      go build -trimpath -buildvcs=false -o "${SIGNER_BIN}" ./scripts/fdbpkg-sign
  )
fi

read_manifest_version() {
  local slug="$1"
  local manifest_path="${REPO_ROOT}/${slug}/fdbase-extension.json"
  if [[ ! -f "${manifest_path}" ]]; then
    echo "ERROR: ${slug} is missing fdbase-extension.json" >&2
    exit 2
  fi
  python3 - "${manifest_path}" "${slug}" <<'PY'
import json, re, sys

manifest_path, expected_slug = sys.argv[1], sys.argv[2]
with open(manifest_path, "r", encoding="utf-8") as f:
    data = json.load(f)

slug = str(data.get("slug", "")).strip()
if slug != expected_slug:
    raise SystemExit(f"ERROR: {manifest_path} slug '{slug}' does not match '{expected_slug}'")

version = str(data.get("version", "")).strip()
if not re.match(r"^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$", version):
    raise SystemExit(f"ERROR: {manifest_path} has invalid SemVer version '{version}'")

print(version)
PY
}

stage_manifest() {
  local src_manifest="$1"
  local dst_manifest="$2"
  local expected_version="$3"
  python3 - "${src_manifest}" "${dst_manifest}" "${expected_version}" <<'PY'
import json, shutil, sys

src, dst, expected_version = sys.argv[1], sys.argv[2], sys.argv[3]
with open(src, "r", encoding="utf-8") as f:
    data = json.load(f)

if str(data.get("version", "")).strip() == expected_version:
    shutil.copyfile(src, dst)
else:
    data["version"] = expected_version
    with open(dst, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=2, ensure_ascii=False)
        f.write("\n")
PY
}

write_package_meta() {
  local dst_meta="$1"
  local os="$2"
  local arch="$3"
  local entrypoint="$4"
  python3 - "${dst_meta}" "${os}" "${arch}" "${entrypoint}" <<'PY'
import json, sys

dst, target_os, target_arch, entrypoint = sys.argv[1:5]
doc = {
    "os": target_os,
    "arch": target_arch,
    "entrypoint": entrypoint,
}
with open(dst, "w", encoding="utf-8") as f:
    json.dump(doc, f, indent=2, sort_keys=True)
    f.write("\n")
PY
}

build_binary_once() {
  local pkg_path="$1"
  local bin_name="$2"
  local os="$3"
  local arch="$4"
  local pkg_version="$5"
  local cached="${WORK_DIR}/bin/${os}-${arch}/${bin_name}-${pkg_version}"
  if [[ -f "${cached}" ]]; then
    echo "${cached}"
    return 0
  fi
  mkdir -p "$(dirname "${cached}")"
  (
    cd "${REPO_ROOT}"
    CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" GOPROXY="${GOPROXY:-https://proxy.golang.org,direct}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${pkg_version}" \
      -o "${cached}" "${pkg_path}"
  )
  chmod 0755 "${cached}"
  echo "${cached}"
}

write_flat_checksums() {
  local stage_dir="$1"
  local expected_slug="$2"
  local expected_version="$3"
  local out_file="$4"
  python3 - "$stage_dir" "$out_file" "$expected_slug" "$expected_version" <<'PY'
import hashlib
import json
import os
import sys

stage_dir, out_file, expected_slug, expected_version = sys.argv[1:5]

manifest_path = os.path.join(stage_dir, "fdbase-extension.json")
with open(manifest_path, "r", encoding="utf-8") as f:
    manifest = json.load(f)
if manifest.get("slug") != expected_slug:
    raise SystemExit(
        f"ERROR: staged manifest slug {manifest.get('slug')!r} != {expected_slug!r} for {out_file}"
    )
if manifest.get("version") != expected_version:
    raise SystemExit(
        f"ERROR: staged manifest version {manifest.get('version')!r} != {expected_version!r} for {out_file}"
    )
expected_prefix = f"{expected_slug}-{expected_version}-"
if not os.path.basename(out_file).startswith(expected_prefix):
    raise SystemExit(
        f"ERROR: output filename {os.path.basename(out_file)!r} does not start with {expected_prefix!r}"
    )

pkg_meta_path = os.path.join(stage_dir, "package.json")
if not os.path.isfile(pkg_meta_path):
    raise SystemExit(f"ERROR: staged directory for {out_file} is missing mandatory package.json")

files = []
for root, _, filenames in os.walk(stage_dir):
    for name in filenames:
        full = os.path.join(root, name)
        rel = os.path.relpath(full, stage_dir).replace(os.sep, "/")
        if rel in ("checksums.json", "signature.ed25519"):
            continue
        files.append((rel, full))
files.sort(key=lambda x: x[0])

checksums = {}
for rel, full in files:
    h = hashlib.sha256()
    with open(full, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    checksums[rel] = h.hexdigest()

checksums_path = os.path.join(stage_dir, "checksums.json")
with open(checksums_path, "w", encoding="utf-8") as f:
    json.dump(checksums, f, indent=2, sort_keys=True)
    f.write("\n")
PY
}

sign_stage_checksums() {
  local stage_dir="$1"
  local checksums_path="${stage_dir}/checksums.json"
  local sig_path="${stage_dir}/signature.ed25519"
  local sign_args=(-in "${checksums_path}" -out "${sig_path}")
  if [[ -n "${SIGN_KEY_FILE}" ]]; then
    sign_args+=(-key-file "${SIGN_KEY_FILE}")
  fi
  if [[ -n "${SIGN_KEY_ID}" ]]; then
    sign_args+=(-key-id "${SIGN_KEY_ID}")
  fi
  local eff_signed_at="${SIGNED_AT}"
  if [[ -z "${eff_signed_at}" && "${SOURCE_DATE_EPOCH_VAL}" != "0" ]]; then
    eff_signed_at="$(python3 -c 'import datetime,sys; print(datetime.datetime.fromtimestamp(int(sys.argv[1]), datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))' "${SOURCE_DATE_EPOCH_VAL}")"
  fi
  if [[ -n "${eff_signed_at}" ]]; then
    sign_args+=(-signed-at "${eff_signed_at}")
  fi
  # Pass key via env rather than argv to avoid leaking secrets in process listings.
  FDBASE_SIGNING_PRIVATE_KEY_B64="${SIGN_KEY_B64}" "${SIGNER_BIN}" sign "${sign_args[@]}" >/dev/null
}

pack_dir_deterministic() {
  local stage_dir="$1"
  local out_file="$2"
  local expected_slug="$3"
  local expected_version="$4"

  write_flat_checksums "${stage_dir}" "${expected_slug}" "${expected_version}" "${out_file}"
  if [[ "${SIGN_ENABLED}" -eq 1 ]]; then
    sign_stage_checksums "${stage_dir}"
  fi

  python3 - "$stage_dir" "$out_file" "$MAX_TIER2_BYTES" "$SOURCE_DATE_EPOCH_VAL" <<'PY'
import gzip
import os
import sys
import tarfile

stage_dir, out_file, max_bytes_s, epoch_s = sys.argv[1:5]
max_bytes = int(max_bytes_s)
epoch = int(epoch_s)

all_entries = []
for root, _, filenames in os.walk(stage_dir):
    for name in filenames:
        full = os.path.join(root, name)
        rel = os.path.relpath(full, stage_dir).replace(os.sep, "/")
        all_entries.append((rel, full))
all_entries.sort(key=lambda x: x[0])

with open(out_file, "wb") as raw_f:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw_f, mtime=epoch) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as tf:
            for rel, full in all_entries:
                st = os.stat(full)
                ti = tarfile.TarInfo(name=rel)
                ti.size = st.st_size
                ti.mtime = epoch
                ti.uid = 0
                ti.gid = 0
                ti.uname = ""
                ti.gname = ""
                ti.mode = 0o755 if (st.st_mode & 0o111) else 0o644
                with open(full, "rb") as f:
                    tf.addfile(ti, f)

size = os.path.getsize(out_file)
if size > max_bytes:
    raise SystemExit(f"ERROR: {out_file} is {size} bytes, exceeding Tier 2 limit ({max_bytes} bytes)")
signed_tag = " [signed]" if any(rel == "signature.ed25519" for rel, _ in all_entries) else ""
print(f"PACKED {os.path.basename(out_file)} ({size} bytes){signed_tag}")
PY
}

for target in "${TARGET_LIST[@]}"; do
  os="${target%/*}"
  arch="${target#*/}"
  if [[ -z "${os}" || -z "${arch}" || "${os}" == "${arch}" ]]; then
    echo "ERROR: invalid target '${target}' (expected os/arch)" >&2
    exit 2
  fi

  for slug in "${SELECTED_PLUGINS[@]}"; do
    case "${slug}" in
      ext-dify-runtime)
        echo "ERROR: 'ext-dify-runtime' is a Tier D container runtime (Python 3.12 + uv); build its OCI image via ext-dify-runtime/Dockerfile instead of Tier 2 .fdbpkg" >&2
        exit 2
        ;;
      ext-js-connectors)
        echo "ERROR: 'ext-js-connectors' is a Tier D container runtime (Node 22); build its OCI image via ext-js-connectors/Dockerfile instead of Tier 2 .fdbpkg" >&2
        exit 2
        ;;
      plugin-tables-pro)
        echo "ERROR: 'plugin-tables-pro' is a Tier 1.5 Trusted ESM plugin; package it via scripts/package-trusted-esm.sh instead of package-tier2.sh" >&2
        exit 2
        ;;
    esac

    manifest_version="$(read_manifest_version "${slug}")"
    if [[ -n "${VERSION_OVERRIDE}" ]]; then
      plugin_version="${VERSION_OVERRIDE}"
    else
      plugin_version="${manifest_version}"
    fi

    stage="${WORK_DIR}/stage/${slug}-${os}-${arch}"
    rm -rf "${stage}"
    mkdir -p "${stage}/sidecar/bin"

    case "${slug}" in
      channel-slack|channel-telegram|channel-dingtalk|channel-wechat-clawbot|channel-discord|channel-whatsapp-cloud|channel-teams|channel-feishu|channel-wecom|channel-email|ext-conn-feishu-docs|ext-conn-feishu-drive|ext-conn-feishu-bitable|ext-conn-gdrive|ext-conn-notion|ext-conn-confluence|ext-conn-m365|ext-office-preview|ext-office-refinery-pro|ext-office-tools|ext-office-wopi|ext-office-wps|ext-office-yozo|ext-pm|ext-conn-github|ext-conn-linear|ext-conn-jira|ext-conn-feishu-project|ext-external-portal|ext-matrix-extractor|ext-ambient-capture|ext-atomic-handover|ext-ceo-cockpit|ext-scenario-sandbox|ext-approval-flow|ext-ai-exam-bench|ext-ai-ledger|ext-erp-sync|ext-tencent-meeting|ext-webhook-ingest|ext-slides|ext-doc|ext-whiteboard|ext-sheet|ext-mail-archive)
        bin_path="$(build_binary_once "./${slug}" "${slug}" "${os}" "${arch}" "${plugin_version}")"
        cp "${bin_path}" "${stage}/sidecar/bin/${slug}"
        if [[ -n "${EMIT_BINARIES_DIR}" && "${os}" == "linux" ]]; then
          mkdir -p "${EMIT_BINARIES_DIR}/${slug}/${os}-${arch}"
          cp "${bin_path}" "${EMIT_BINARIES_DIR}/${slug}/${os}-${arch}/fdbase-plugin"
          chmod 0755 "${EMIT_BINARIES_DIR}/${slug}/${os}-${arch}/fdbase-plugin"
        fi
        stage_manifest "${REPO_ROOT}/${slug}/fdbase-extension.json" "${stage}/fdbase-extension.json" "${plugin_version}"
        ;;
      ext-local-asr)
        mkdir -p "${stage}/sidecar/python/ext_local_asr"
        cp "${REPO_ROOT}/${slug}/pyproject.toml" "${stage}/sidecar/python/pyproject.toml"
        for py_file in "${REPO_ROOT}/${slug}/ext_local_asr"/*.py; do
          if [[ -f "${py_file}" ]]; then
            cp "${py_file}" "${stage}/sidecar/python/ext_local_asr/$(basename "${py_file}")"
          fi
        done
        cat > "${stage}/sidecar/bin/${slug}" <<'EOF'
#!/usr/bin/env sh
set -eu
SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
PY_DIR="${SCRIPT_DIR}/../python"
export PYTHONPATH="${PY_DIR}${PYTHONPATH:+:${PYTHONPATH}}"
exec "${PYTHON:-python3}" -m ext_local_asr "$@"
EOF
        chmod 0755 "${stage}/sidecar/bin/${slug}"
        stage_manifest "${REPO_ROOT}/${slug}/fdbase-extension.json" "${stage}/fdbase-extension.json" "${plugin_version}"
        if [[ -f "${REPO_ROOT}/${slug}/Dockerfile" ]]; then
          cp "${REPO_ROOT}/${slug}/Dockerfile" "${stage}/Dockerfile"
        fi
        ;;
      *)
        echo "ERROR: unsupported plugin slug '${slug}'" >&2
        exit 2
        ;;
    esac

    write_package_meta "${stage}/package.json" "${os}" "${arch}" "sidecar/bin/${slug}"

    for req_asset in icon.svg README.md; do
      if [[ ! -f "${REPO_ROOT}/${slug}/${req_asset}" ]]; then
        echo "ERROR: ${slug} is missing required ${req_asset}" >&2
        exit 2
      fi
      cp "${REPO_ROOT}/${slug}/${req_asset}" "${stage}/${req_asset}"
    done
    if [[ -f "${REPO_ROOT}/${slug}/README.zh-CN.md" ]]; then
      cp "${REPO_ROOT}/${slug}/README.zh-CN.md" "${stage}/README.zh-CN.md"
    fi
    for opt_asset in "${REPO_ROOT}/${slug}"/compose*.yml "${REPO_ROOT}/${slug}"/compose*.yaml "${REPO_ROOT}/${slug}"/*-manifest.json "${REPO_ROOT}/${slug}/ontology.yaml" "${REPO_ROOT}/${slug}"/*.ontology.yaml; do
      if [[ -f "${opt_asset}" ]]; then
        cp "${opt_asset}" "${stage}/$(basename "${opt_asset}")"
      fi
    done
    if [[ -d "${REPO_ROOT}/${slug}/migrations" ]]; then
      mkdir -p "${stage}/migrations"
      for mig in "${REPO_ROOT}/${slug}/migrations"/*.sql; do
        if [[ -f "${mig}" ]]; then
          cp "${mig}" "${stage}/migrations/$(basename "${mig}")"
        fi
      done
    fi
    if [[ -d "${REPO_ROOT}/${slug}/devices" ]]; then
      mkdir -p "${stage}/devices"
      for card in "${REPO_ROOT}/${slug}/devices"/*.json; do
        if [[ -f "${card}" ]]; then
          cp "${card}" "${stage}/devices/$(basename "${card}")"
        fi
      done
    fi

    cp "${REPO_ROOT}/LICENSE" "${stage}/LICENSE"
    out_pkg="${OUT_DIR}/${slug}-${plugin_version}-${os}-${arch}.fdbpkg"
    pack_dir_deterministic "${stage}" "${out_pkg}" "${slug}" "${plugin_version}"
  done
done

python3 - "${OUT_DIR}" <<'PY'
import hashlib
import os
import sys

out_dir = sys.argv[1]
pkgs = sorted(f for f in os.listdir(out_dir) if f.endswith(".fdbpkg"))
lines = []
for name in pkgs:
    h = hashlib.sha256()
    with open(os.path.join(out_dir, name), "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    lines.append(f"{h.hexdigest()}  {name}")
with open(os.path.join(out_dir, "SHA256SUMS.txt"), "w", encoding="utf-8") as f:
    f.write("\n".join(lines) + ("\n" if lines else ""))
print(f"WROTE SHA256SUMS.txt ({len(lines)} archive(s))")
PY
