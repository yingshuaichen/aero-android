#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
OUT_DEX="$ROOT_DIR/pkg/deps/assets/aero-u2.dex"

SDK_ROOT="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}"
if [ -z "$SDK_ROOT" ]; then
  for cand in \
    "/opt/homebrew/share/android-commandlinetools" \
    "$HOME/Library/Android/sdk" \
    "$HOME/Android/Sdk"; do
    if [ -d "$cand/build-tools" ] && [ -d "$cand/platforms" ]; then
      SDK_ROOT="$cand"
      break
    fi
  done
fi

if [ -z "$SDK_ROOT" ]; then
  echo "ERROR: Android SDK not found. Set ANDROID_HOME or install Android build-tools + platforms." >&2
  exit 1
fi

BUILD_TOOLS="$(ls -d "$SDK_ROOT"/build-tools/* | sort -V | tail -n 1)"
ANDROID_JAR="$(ls "$SDK_ROOT"/platforms/android-*/android.jar | sort -V | tail -n 1)"

echo "[aero-u2] SDK=$SDK_ROOT"
echo "[aero-u2] BUILD_TOOLS=$BUILD_TOOLS"
echo "[aero-u2] ANDROID_JAR=$ANDROID_JAR"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/aero-u2-build.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/classes" "$WORK/dex"

javac \
  --release 8 \
  -classpath "$ANDROID_JAR" \
  -d "$WORK/classes" \
  "$SCRIPT_DIR/src/dev/aero/u2/AeroU2Main.java"

"$BUILD_TOOLS/d8" \
  --release \
  --min-api 21 \
  --lib "$ANDROID_JAR" \
  --output "$WORK/dex" \
  $(find "$WORK/classes" -name "*.class")

mkdir -p "$(dirname "$OUT_DEX")"
cp "$WORK/dex/classes.dex" "$OUT_DEX"

SHA="$(shasum -a 256 "$OUT_DEX" | awk '{print $1}')"
SIZE="$(ls -lh "$OUT_DEX" | awk '{print $5}')"
echo "[aero-u2] Built $OUT_DEX ($SIZE) SHA256=$SHA"
