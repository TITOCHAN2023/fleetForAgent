#!/usr/bin/env bash
# Build the release APK: OUT_DIR/FleetBridge-android.apk and its .sha256.
#
#   ANDROID_KEYSTORE_PATH=… ANDROID_KEYSTORE_PASS=… GOOGLE_SERVICES_JSON=… \
#     bash scripts/package-android.sh 0.6.11 public/dl
#
# Android refuses an update signed with another key, or with a lower
# versionCode, so both come from outside: the key must exist already, and
# versionCode is derived from the release version. GOOGLE_SERVICES_JSON names the
# Firebase config: without it a phone can neither sleep nor be woken by push, so
# the release uses the Gradle build, not build-apk.sh.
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

[ -s "${GOOGLE_SERVICES_JSON:-}" ] || die "GOOGLE_SERVICES_JSON must name the Firebase config (wake-on-push)"

mkdir -p "$OUT_DIR"
APK="$(cd "$OUT_DIR" && pwd)/FleetBridge-android.apk"
BRIDGE="$ROOT/packages/fleet-android-bridge"
CONFIG="$BRIDGE/app/google-services.json"
if [ ! "$GOOGLE_SERVICES_JSON" -ef "$CONFIG" ]; then
  [ ! -e "$CONFIG" ] || die "$CONFIG already exists: pass that file or move it away"
  trap 'rm -f "$CONFIG"' EXIT
  cp "$GOOGLE_SERVICES_JSON" "$CONFIG"
fi
FLEET_ANDROID_VERSION_NAME="$VERSION" FLEET_ANDROID_VERSION_CODE="$VERSION_CODE" \
  "${GRADLE:-gradle}" --no-daemon --console=plain -p "$BRIDGE" :app:assembleRelease
cp "$BRIDGE/app/build/outputs/apk/release/app-release.apk" "$APK"

# The Gradle build goes on without the agent when Go is missing, and without
# Firebase when its config is. A release must have both.
python3 -I - "$APK" "$CONFIG" <<'PY' || die "the APK is incomplete"
import json, sys, zipfile
apk = zipfile.ZipFile(sys.argv[1])
names = apk.namelist()
if "lib/arm64-v8a/libfleet.so" not in names:
    sys.exit("the APK does not carry the built-in agent")
clients = json.load(open(sys.argv[2], encoding="utf-8"))["client"]
app_id = next(c["client_info"]["mobilesdk_app_id"] for c in clients
              if c["client_info"]["android_client_info"]["package_name"] == "cc.ginfo.fleet.bridge")
table = apk.read("resources.arsc")
if app_id.encode() not in table and app_id.encode("utf-16-le") not in table:
    sys.exit("the APK does not carry the Firebase config")
# "fleet_wake" appears only in the real push service, not in its stand-in.
if not any(b"fleet_wake" in apk.read(n) for n in names if n.startswith("classes")):
    sys.exit("the APK does not carry the push service")
PY
(cd "$(dirname "$APK")" && sha256sum "$(basename "$APK")" > "$(basename "$APK").sha256")
echo "FleetBridge-android.apk $VERSION (versionCode $VERSION_CODE)"
