#!/usr/bin/env bash
# Stage, test, and publish aero-android platform binary packages plus the main
# `aero-android` npm launcher (with bundled authoritative SHA-256 checksums for
# zero-trust fallback downloads on Windows or --omit=optional), then trigger
# instant npmmirror CN hot sync.

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "${ROOT_DIR}"

VERSION=""
PREBUILT_DIR=""
CHECKSUMS_FILE=""
DRY_RUN=0
SKIP_SYNC=0

while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="${2:-}"; shift 2 ;;
    --prebuilt-dir) PREBUILT_DIR="${2:-}"; shift 2 ;;
    --checksums-file) CHECKSUMS_FILE="${2:-}"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    --skip-sync) SKIP_SYNC=1; shift ;;
    -h|--help)
      echo "Usage: $0 [--version X.Y.Z] [--prebuilt-dir DIR] [--checksums-file FILE] [--dry-run] [--skip-sync]"
      exit 0
      ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done

if [ -z "${VERSION}" ]; then
  VERSION="$(node -p 'require("./packages/npm/aero-android/package.json").version')"
fi
VERSION="${VERSION#v}"
TAG="v${VERSION}"

TARGETS=(
  "darwin-arm64:darwin:arm64:"
  "darwin-x64:darwin:amd64:"
  "linux-x64:linux:amd64:"
  "linux-arm64:linux:arm64:"
)

WORK_DIR="$(mktemp -d)"

cleanup() {
  rm -rf "${WORK_DIR}"
  for entry in "${TARGETS[@]}"; do
    local target="${entry%%:*}"
    rm -rf "packages/npm/platforms/${target}/bin" "packages/npm/platforms/${target}/LICENSE"
  done
  rm -f "packages/npm/aero-android/LICENSE" "packages/npm/aero-android/checksums.json"
}
trap cleanup EXIT INT TERM

is_published() {
  local pkg_name="$1"
  local ver="$2"
  local existing
  existing="$(npm view "${pkg_name}@${ver}" version 2>/dev/null || true)"
  [ "${existing}" = "${ver}" ]
}

NEED_BUILD=0
for entry in "${TARGETS[@]}"; do
  target="${entry%%:*}"
  if [ "${DRY_RUN}" -eq 1 ] || ! is_published "aero-android-${target}" "${VERSION}"; then
    NEED_BUILD=1
    break
  fi
done

BINS_DIR="${PREBUILT_DIR}"
if [ "${NEED_BUILD}" -eq 1 ] && [ -z "${BINS_DIR}" ]; then
  BINS_DIR="${WORK_DIR}/npm-bins"
  mkdir -p "${BINS_DIR}"
  LDFLAGS="-s -w -X main.version=${VERSION}"
  for entry in "${TARGETS[@]}"; do
    IFS=':' read -r target goos goarch ext <<< "${entry}"
    echo "[publish-npm] Cross-compiling aero-android ${target} (${goos}/${goarch})..."
    mkdir -p "${BINS_DIR}/${target}"
    CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" \
      go build -trimpath -ldflags="${LDFLAGS}" \
      -o "${BINS_DIR}/${target}/aero-android${ext}" \
      ./cmd/aero-android
  done
fi

echo "[publish-npm] Syncing versions (${VERSION}) across main and platform packages..."
node -e '
  const fs = require("fs");
  const path = require("path");
  const semver = process.argv[1];
  const targets = ["darwin-arm64", "darwin-x64", "linux-x64", "linux-arm64"];

  const mainPkgPath = "packages/npm/aero-android/package.json";
  const mainPkg = JSON.parse(fs.readFileSync(mainPkgPath, "utf8"));
  mainPkg.version = semver;
  mainPkg.optionalDependencies = {};
  for (const t of targets) {
    mainPkg.optionalDependencies[`aero-android-${t}`] = semver;
  }
  fs.writeFileSync(mainPkgPath, JSON.stringify(mainPkg, null, 2) + "\n");

  for (const t of ["darwin-arm64", "darwin-x64", "linux-x64", "linux-arm64", "win32-x64", "win32-arm64"]) {
    const p = path.join("packages/npm/platforms", t, "package.json");
    const pkg = JSON.parse(fs.readFileSync(p, "utf8"));
    pkg.version = semver;
    fs.writeFileSync(p, JSON.stringify(pkg, null, 2) + "\n");
  }
' "${VERSION}"

RESOLVED_SUMS="${CHECKSUMS_FILE}"
if [ -z "${RESOLVED_SUMS}" ]; then
  CANDIDATE_SUMS="${WORK_DIR}/SHA256SUMS.txt"
  if command -v gh >/dev/null 2>&1 && gh release download "${TAG}" -R yingshuaichen/aero-android -p "SHA256SUMS.txt" -O "${CANDIDATE_SUMS}" --clobber >/dev/null 2>&1; then
    RESOLVED_SUMS="${CANDIDATE_SUMS}"
  elif curl -fsSL --connect-timeout 8 --max-time 20 "https://github.com/yingshuaichen/aero-android/releases/download/${TAG}/SHA256SUMS.txt" -o "${CANDIDATE_SUMS}" 2>/dev/null; then
    RESOLVED_SUMS="${CANDIDATE_SUMS}"
  fi
fi

if [ -n "${RESOLVED_SUMS}" ] && [ -f "${RESOLVED_SUMS}" ]; then
  echo "[publish-npm] Bundling authoritative SHA-256 checksums for ${TAG}..."
  node -e '
    const fs = require("fs");
    const { parseSha256Sums } = require("./packages/npm/aero-android/lib/resolveBinary.js");
    const tag = process.argv[1];
    const raw = fs.readFileSync(process.argv[2], "utf8");
    const map = parseSha256Sums(raw);
    const files = {};
    for (const [fname, sha] of map.entries()) {
      if (fname.startsWith(`aero-android-${tag}-`)) {
        files[fname] = sha;
      }
    }
    fs.writeFileSync(
      "packages/npm/aero-android/checksums.json",
      JSON.stringify({ tag, files }, null, 2) + "\n"
    );
    console.log(`[publish-npm] Embedded ${Object.keys(files).length} archive checksums in checksums.json`);
  ' "${TAG}" "${RESOLVED_SUMS}"
else
  echo "[publish-npm] Note: SHA256SUMS.txt for ${TAG} not yet available; skipping bundled checksums.json."
fi

cp LICENSE packages/npm/aero-android/LICENSE
chmod 0755 packages/npm/aero-android/bin/aero-android.js

echo "[publish-npm] Running npm launcher unit tests..."
node --test packages/npm/aero-android/test/resolveBinary.test.mjs

PUBLISH_ARGS=(--access public)
if [ "${DRY_RUN}" -eq 1 ]; then
  PUBLISH_ARGS+=(--dry-run)
fi

for entry in "${TARGETS[@]}"; do
  IFS=':' read -r target goos goarch ext <<< "${entry}"
  pkg_name="aero-android-${target}"
  if [ "${DRY_RUN}" -eq 0 ] && is_published "${pkg_name}" "${VERSION}"; then
    echo "[publish-npm] Skipping ${pkg_name}@${VERSION} (already published)."
    continue
  fi
  src_bin="${BINS_DIR}/${target}/aero-android${ext}"
  if [ ! -f "${src_bin}" ]; then
    echo "[publish-npm] ERROR: missing staged binary ${src_bin}" >&2
    exit 1
  fi
  dst_dir="packages/npm/platforms/${target}"
  rm -rf "${dst_dir}/bin"
  mkdir -p "${dst_dir}/bin"
  cp "${src_bin}" "${dst_dir}/bin/aero-android${ext}"
  cp LICENSE "${dst_dir}/LICENSE"
  if [ -z "${ext}" ]; then
    chmod 0755 "${dst_dir}/bin/aero-android"
  fi
  echo "[publish-npm] Publishing ${pkg_name}@${VERSION}..."
  (cd "${dst_dir}" && npm publish "${PUBLISH_ARGS[@]}")
done

if [ "${DRY_RUN}" -eq 0 ] && is_published "aero-android" "${VERSION}"; then
  echo "[publish-npm] Skipping aero-android@${VERSION} (already published)."
else
  echo "[publish-npm] Publishing aero-android@${VERSION}..."
  (cd packages/npm/aero-android && npm publish "${PUBLISH_ARGS[@]}")
fi

if [ "${DRY_RUN}" -eq 0 ] && [ "${SKIP_SYNC}" -eq 0 ]; then
  echo "[publish-npm] Triggering npmmirror CN hot sync..."
  sh ./scripts/sync-npmmirror.sh
fi

echo "[publish-npm] Done (aero-android ${TAG}, dry_run=${DRY_RUN})."
