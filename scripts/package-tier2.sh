#!/usr/bin/env bash
set -euo pipefail

# Deterministic per-arch Tier 2 .fdbpkg packager (ADR-0005).
# Enforces <= 50 MiB per-architecture bundles (never fat multi-arch archives)
# with embedded checksums.json and deterministic tar metadata across macOS/Linux.

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_DIR="${REPO_ROOT}/dist"
VERSION_OVERRIDE=""
TARGETS="linux/amd64,linux/arm64,darwin/arm64"
PLUGINS="all"
MAX_TIER2_BYTES=$((50 * 1024 * 1024))

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]
  --plugins <csv|all>   Plugins to package (default: all)
                        Supported: channel-slack, channel-telegram,
                        channel-dingtalk, channel-wechat-clawbot, channel-discord,
                        channel-whatsapp-cloud, channel-teams,
                        channel-feishu, channel-wecom, channel-email,
                        ext-conn-feishu-docs, ext-conn-feishu-drive,
                        ext-conn-feishu-bitable, ext-conn-gdrive,
                        ext-conn-notion, ext-conn-confluence,
                        ext-conn-m365, ext-office-preview, ext-office-tools,
                        ext-office-refinery-pro, ext-office-wopi, ext-office-wps, ext-office-yozo,
                        ext-pm, ext-conn-github, ext-conn-linear,
                        ext-conn-jira, ext-conn-feishu-project,
                        ext-external-portal, ext-matrix-extractor,
                        ext-ambient-capture, ext-atomic-handover, ext-ceo-cockpit,
                        ext-scenario-sandbox, ext-approval-flow, ext-ai-exam-bench,
                        ext-ai-ledger, ext-erp-sync,
                        ext-tencent-meeting, ext-local-asr, ext-webhook-ingest,
                        ext-slides, ext-doc, ext-whiteboard, ext-sheet,
                        ext-mail-archive
  --targets <csv>       OS/Arch targets (default: linux/amd64,linux/arm64,darwin/arm64)
  --version <semver>    Override package version without leading v (default: read per-plugin .version from fdbase-extension.json)
  --out-dir <path>      Output directory (default: ./dist)
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --plugins) PLUGINS="$2"; shift 2 ;;
    --targets) TARGETS="$2"; shift 2 ;;
    --version) VERSION_OVERRIDE="${2#v}"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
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

if [[ -n "${VERSION_OVERRIDE}" && ! "${VERSION_OVERRIDE}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "ERROR: invalid SemVer version '${VERSION_OVERRIDE}'" >&2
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
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/fdbase-tier2-pkg.XXXXXX")"
trap 'rm -rf "${WORK_DIR}"' EXIT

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

pack_dir_deterministic() {
  local stage_dir="$1"
  local out_file="$2"
  local expected_slug="$3"
  local expected_version="$4"
  python3 - "$stage_dir" "$out_file" "$MAX_TIER2_BYTES" "$expected_slug" "$expected_version" <<'PY'
import gzip
import hashlib
import json
import os
import sys
import tarfile

stage_dir, out_file, max_bytes, expected_slug, expected_version = (
    sys.argv[1],
    sys.argv[2],
    int(sys.argv[3]),
    sys.argv[4],
    sys.argv[5],
)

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

files = []
for root, _, filenames in os.walk(stage_dir):
    for name in filenames:
        full = os.path.join(root, name)
        rel = os.path.relpath(full, stage_dir).replace(os.sep, "/")
        if rel == "checksums.json":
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
    json.dump({"algorithm": "sha256", "files": checksums}, f, indent=2, sort_keys=True)
    f.write("\n")

all_entries = files + [("checksums.json", checksums_path)]
all_entries.sort(key=lambda x: x[0])

with open(out_file, "wb") as raw_f:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw_f, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as tf:
            for rel, full in all_entries:
                st = os.stat(full)
                ti = tarfile.TarInfo(name=rel)
                ti.size = st.st_size
                ti.mtime = 0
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
print(f"PACKED {os.path.basename(out_file)} ({size} bytes)")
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
      channel-slack|channel-telegram|channel-dingtalk|channel-wechat-clawbot|channel-discord|channel-whatsapp-cloud|channel-teams|channel-feishu|channel-wecom|channel-email|ext-conn-feishu-docs|ext-conn-feishu-drive|ext-conn-feishu-bitable|ext-conn-gdrive|ext-conn-notion|ext-conn-confluence|ext-conn-m365|ext-office-preview|ext-office-tools|ext-office-refinery-pro|ext-office-wopi|ext-office-wps|ext-office-yozo|ext-pm|ext-conn-github|ext-conn-linear|ext-conn-jira|ext-conn-feishu-project|ext-external-portal|ext-matrix-extractor|ext-ambient-capture|ext-atomic-handover|ext-ceo-cockpit|ext-scenario-sandbox|ext-approval-flow|ext-ai-exam-bench|ext-ai-ledger|ext-erp-sync|ext-tencent-meeting|ext-webhook-ingest|ext-slides|ext-doc|ext-whiteboard|ext-sheet|ext-mail-archive)
        bin_path="$(build_binary_once "./${slug}" "${slug}" "${os}" "${arch}" "${plugin_version}")"
        cp "${bin_path}" "${stage}/sidecar/bin/${slug}"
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
      ext-dify-runtime)
        echo "ERROR: 'ext-dify-runtime' is a Tier D container runtime (Python 3.12 + uv); build its OCI image via ext-dify-runtime/Dockerfile instead of Tier 2 .fdbpkg" >&2
        exit 2
        ;;
      ext-js-connectors)
        echo "ERROR: 'ext-js-connectors' is a Tier D container runtime (Node 22 + pnpm); build its OCI image via ext-js-connectors/Dockerfile instead of Tier 2 .fdbpkg" >&2
        exit 2
        ;;
      *)
        echo "ERROR: unsupported plugin slug '${slug}'" >&2
        exit 2
        ;;
    esac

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
