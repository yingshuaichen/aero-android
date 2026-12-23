#!/usr/bin/env sh
# One-line installer for aero-android (macOS & Linux, arm64 / amd64) with SHA-256 verification.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-android/main/scripts/install.sh | sh
#   AERO_ANDROID_VERSION=v0.2.0 sh install.sh

set -eu

REPO="${AERO_ANDROID_REPO:-yingshuaichen/aero-android}"
INSTALL_DIR="${AERO_ANDROID_INSTALL_DIR:-$HOME/.local/bin}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "${OS}" in
  darwin|linux) ;;
  *)
    echo "[aero-android] unsupported OS: ${OS}" >&2
    exit 1
    ;;
esac

case "${ARCH}" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "[aero-android] unsupported architecture: ${ARCH}" >&2
    exit 1
    ;;
esac

if [ -n "${AERO_ANDROID_VERSION:-}" ]; then
  TAG="${AERO_ANDROID_VERSION}"
else
  # Prefer GitHub web redirect (no 60 req/hr unauthenticated API rate limit).
  FINAL_URL="$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest" 2>/dev/null || true)"
  case "${FINAL_URL}" in
    */releases/tag/*) TAG="${FINAL_URL##*/tag/}" ;;
    *) TAG="" ;;
  esac
  if [ -z "${TAG}" ]; then
    TAG="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
      | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  fi
fi

if [ -z "${TAG}" ]; then
  echo "[aero-android] failed to resolve latest release tag from github.com/${REPO}" >&2
  exit 1
fi

ARCHIVE="aero-android-${TAG}-${OS}-${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "[aero-android] downloading ${ARCHIVE}..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/SHA256SUMS.txt" -o "${TMP_DIR}/SHA256SUMS.txt"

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
mkdir -p "${INSTALL_DIR}"
install -m 0755 "${TMP_DIR}/aero-android" "${INSTALL_DIR}/aero-android"

echo "[aero-android] installed ${TAG} -> ${INSTALL_DIR}/aero-android"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo "[aero-android] add to your shell profile: export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac
echo "[aero-android] next steps:"
echo "  aero-android doctor"
echo "  aero-android up"
echo "  aero-android mcp install --client codex"
