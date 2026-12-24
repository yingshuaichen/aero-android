#!/usr/bin/env sh
# One-line installer for aero-android (macOS & Linux, arm64 / amd64) with SHA-256 verification
# and automatic China mirror fallback (gh-proxy.com).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-android/main/scripts/install.sh | sh
#   AERO_ANDROID_VERSION=v0.3.1 sh install.sh
#   AERO_ANDROID_MIRROR=https://gh-proxy.com/https://github.com sh install.sh

set -eu

REPO="${AERO_ANDROID_REPO:-yingshuaichen/aero-android}"
INSTALL_DIR="${AERO_ANDROID_INSTALL_DIR:-$HOME/.local/bin}"
FALLBACK_VERSION="v0.3.1"
CN_MIRROR_HOST="${AERO_ANDROID_MIRROR:-https://gh-proxy.com/https://github.com}"
CN_MIRROR_HOST="${CN_MIRROR_HOST%/}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "${OS}" in
  darwin|linux) ;;
  *) echo "[aero-android] unsupported OS: ${OS}" >&2; exit 1 ;;
esac

case "${ARCH}" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "[aero-android] unsupported architecture: ${ARCH}" >&2; exit 1 ;;
esac

resolve_tag_from_redirect() {
  url="$1"
  final="$(curl -fsSL --connect-timeout 6 --max-time 15 -o /dev/null -w '%{url_effective}' "${url}" 2>/dev/null || true)"
  case "${final}" in
    */releases/tag/*) printf '%s' "${final##*/tag/}" ;;
    *) printf '' ;;
  esac
}

if [ -n "${AERO_ANDROID_VERSION:-}" ]; then
  TAG="${AERO_ANDROID_VERSION}"
else
  TAG="$(resolve_tag_from_redirect "https://github.com/${REPO}/releases/latest")"
  if [ -z "${TAG}" ]; then
    TAG="$(curl -fsSL --connect-timeout 6 --max-time 15 "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null \
      | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 || true)"
  fi
  if [ -z "${TAG}" ]; then
    TAG="$(resolve_tag_from_redirect "${CN_MIRROR_HOST}/${REPO}/releases/latest")"
  fi
  if [ -z "${TAG}" ]; then
    TAG="${FALLBACK_VERSION}"
    echo "[aero-android] network lookup timed out; falling back to ${TAG}"
  fi
fi

ARCHIVE="aero-android-${TAG}-${OS}-${ARCH}.tar.gz"
OFFICIAL_BASE="https://github.com/${REPO}/releases/download/${TAG}"
MIRROR_BASE="${CN_MIRROR_HOST}/${REPO}/releases/download/${TAG}"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

download_with_fallback() {
  rel="$1"
  dest="$2"
  if [ -n "${AERO_ANDROID_MIRROR:-}" ]; then
    curl -fsSL --connect-timeout 10 --max-time 120 "${MIRROR_BASE}/${rel}" -o "${dest}" \
      || curl -fsSL --connect-timeout 10 --max-time 120 "${OFFICIAL_BASE}/${rel}" -o "${dest}"
  else
    curl -fsSL --connect-timeout 10 --max-time 120 "${OFFICIAL_BASE}/${rel}" -o "${dest}" \
      || curl -fsSL --connect-timeout 10 --max-time 120 "${MIRROR_BASE}/${rel}" -o "${dest}"
  fi
}

echo "[aero-android] downloading ${ARCHIVE}..."
download_with_fallback "${ARCHIVE}" "${TMP_DIR}/${ARCHIVE}"
download_with_fallback "SHA256SUMS.txt" "${TMP_DIR}/SHA256SUMS.txt"

EXPECTED="$(grep " ${ARCHIVE}\$" "${TMP_DIR}/SHA256SUMS.txt" | awk '{print $1}' | head -n 1 || true)"
if [ -z "${EXPECTED}" ]; then
  echo "[aero-android] SHA256SUMS.txt missing checksum entry for ${ARCHIVE}" >&2
  exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "${TMP_DIR}/${ARCHIVE}" | awk '{print $1}')"
else
  ACTUAL="$(shasum -a 256 "${TMP_DIR}/${ARCHIVE}" | awk '{print $1}')"
fi
if [ "${ACTUAL}" != "${EXPECTED}" ]; then
  echo "[aero-android] SHA-256 verification failed for ${ARCHIVE}" >&2
  exit 1
fi

tar -C "${TMP_DIR}" -xzf "${TMP_DIR}/${ARCHIVE}"
BIN_SRC="$(find "${TMP_DIR}" -maxdepth 3 -type f -name "aero-android" | head -n 1 || true)"
if [ -z "${BIN_SRC}" ]; then
  echo "[aero-android] archive missing aero-android binary" >&2
  exit 1
fi
mkdir -p "${INSTALL_DIR}"
install -m 0755 "${BIN_SRC}" "${INSTALL_DIR}/aero-android"

echo "[aero-android] installed ${TAG} -> ${INSTALL_DIR}/aero-android"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *) echo "[aero-android] add to your shell profile: export PATH=\"${INSTALL_DIR}:\$PATH\"" ;;
esac
echo "[aero-android] next steps:"
echo "  aero-android doctor"
echo "  aero-android up"
echo "  aero-android mcp install --client cursor"
