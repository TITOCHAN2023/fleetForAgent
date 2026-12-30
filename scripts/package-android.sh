#!/usr/bin/env bash
# Build the release APK: OUT_DIR/FleetBridge-android.apk and its .sha256.
#
#   ANDROID_KEYSTORE_PATH=… ANDROID_KEYSTORE_PASS=… \
#     bash scripts/package-android.sh 0.6.11 public/dl
#
# Android refuses an update signed with another key, or with a lower
# versionCode, so both come from outside: the key must exist already, and
# versionCode is derived from the release version.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

die() {
  echo "error: $*" >&2
  exit 1
}

VERSION="${1:-}"
OUT_DIR="${2:-}"
[ -n "$OUT_DIR" ] || die "usage: package-android.sh VERSION OUT_DIR"
[[ "$VERSION" =~ ^(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)$ ]] || \
  die "version must be MAJOR.MINOR.PATCH with parts below 100, got $VERSION"
VERSION_CODE=$((BASH_REMATCH[1] * 10000 + BASH_REMATCH[2] * 100 + BASH_REMATCH[3]))

[ -s "${ANDROID_KEYSTORE_PATH:-}" ] || die "ANDROID_KEYSTORE_PATH must name the release keystore"
[ -n "${ANDROID_KEYSTORE_PASS:-}" ] || die "ANDROID_KEYSTORE_PASS is required"

mkdir -p "$OUT_DIR"
APK="$(cd "$OUT_DIR" && pwd)/FleetBridge-android.apk"
FLEET_ANDROID_VERSION_NAME="$VERSION" FLEET_ANDROID_VERSION_CODE="$VERSION_CODE" \
  bash "$ROOT/packages/fleet-android-bridge/build-apk.sh" "$APK"

# build-apk.sh skips the agent when Go is missing. A release must have it.
python3 -I - "$APK" <<'PY' || die "the APK does not carry the built-in agent"
import sys, zipfile
sys.exit(0 if "lib/arm64-v8a/libfleet.so" in zipfile.ZipFile(sys.argv[1]).namelist() else 1)
PY
echo "FleetBridge-android.apk $VERSION (versionCode $VERSION_CODE)"
