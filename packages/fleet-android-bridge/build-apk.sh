#!/usr/bin/env bash
# Zero-Gradle standalone builder for FleetBridge-android.apk.
# Requires: Android SDK (platforms/android-35 + build-tools/35.*), kotlinc, keytool, zip.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
APP_DIR="$SCRIPT_DIR/app/src/main"
OUT_APK="${1:-$SCRIPT_DIR/dist/FleetBridge-android.apk}"
VERSION_NAME="${FLEET_ANDROID_VERSION_NAME:-0.1.0}"
VERSION_CODE="${FLEET_ANDROID_VERSION_CODE:-1}"

die() {
  echo "error: $*" >&2
  exit 1
}

# Locate JAVA_HOME if not set.
if [ -z "${JAVA_HOME:-}" ]; then
  if [ -d "/Applications/Android Studio.app/Contents/jbr/Contents/Home" ]; then
    export JAVA_HOME="/Applications/Android Studio.app/Contents/jbr/Contents/Home"
  fi
fi
if [ -n "${JAVA_HOME:-}" ]; then
  export PATH="$JAVA_HOME/bin:$PATH"
fi

# Locate ANDROID_HOME.
ANDROID_SDK="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}"
if [ -z "$ANDROID_SDK" ]; then
  for cand in \
    "$HOME/Library/Android/sdk" \
    "/usr/local/lib/android/sdk" \
    "$HOME/Android/Sdk"; do
    if [ -d "$cand" ]; then
      ANDROID_SDK="$cand"
      break
    fi
  done
fi
[ -n "$ANDROID_SDK" ] && [ -d "$ANDROID_SDK" ] || die "ANDROID_HOME not found"

# Locate android.jar (prefer android-35, fallback to highest installed >= 35).
ANDROID_JAR=""
if [ -f "$ANDROID_SDK/platforms/android-35/android.jar" ]; then
  ANDROID_JAR="$ANDROID_SDK/platforms/android-35/android.jar"
else
  ANDROID_JAR="$(find "$ANDROID_SDK/platforms" -maxdepth 2 -name android.jar | sort -V | tail -n 1)"
fi
[ -f "$ANDROID_JAR" ] || die "android.jar not found under $ANDROID_SDK/platforms"

# Locate build-tools (prefer 35.*, fallback to highest installed).
BUILD_TOOLS=""
if [ -d "$ANDROID_SDK/build-tools" ]; then
  BUILD_TOOLS="$(find "$ANDROID_SDK/build-tools" -maxdepth 1 -mindepth 1 -type d -name '35.*' | sort -V | tail -n 1)"
  if [ -z "$BUILD_TOOLS" ]; then
    BUILD_TOOLS="$(find "$ANDROID_SDK/build-tools" -maxdepth 1 -mindepth 1 -type d | sort -V | tail -n 1)"
  fi
fi
[ -n "$BUILD_TOOLS" ] && [ -x "$BUILD_TOOLS/aapt2" ] || die "Android SDK build-tools (aapt2/d8/zipalign/apksigner) not found under $ANDROID_SDK/build-tools"

# Locate kotlinc.
KOTLINC="${KOTLINC:-}"
if [ -z "$KOTLINC" ]; then
  if command -v kotlinc >/dev/null 2>&1; then
    KOTLINC="$(command -v kotlinc)"
  elif [ -x "/Applications/Android Studio.app/Contents/plugins/Kotlin/kotlinc/bin/kotlinc" ]; then
    KOTLINC="/Applications/Android Studio.app/Contents/plugins/Kotlin/kotlinc/bin/kotlinc"
  elif [ -x "/usr/share/kotlinc/bin/kotlinc" ]; then
    KOTLINC="/usr/share/kotlinc/bin/kotlinc"
  fi
fi
[ -n "$KOTLINC" ] && [ -x "$KOTLINC" ] || die "kotlinc not found (set KOTLINC or install Kotlin compiler)"

command -v keytool >/dev/null 2>&1 || die "keytool not found"
command -v zip >/dev/null 2>&1 || die "zip not found"

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

mkdir -p "$WORK_DIR/dex" "$(dirname "$OUT_APK")"

echo "[1/5] Compiling resources with aapt2..."
sed 's|<manifest xmlns:android=|<manifest package="cc.ginfo.fleet.bridge" xmlns:android=|' \
  "$APP_DIR/AndroidManifest.xml" > "$WORK_DIR/AndroidManifest.xml"
"$BUILD_TOOLS/aapt2" compile --dir "$APP_DIR/res" -o "$WORK_DIR/res.zip"
"$BUILD_TOOLS/aapt2" link \
  -I "$ANDROID_JAR" \
  --manifest "$WORK_DIR/AndroidManifest.xml" \
  --min-sdk-version 30 \
  --target-sdk-version 35 \
  --version-code "$VERSION_CODE" \
  --version-name "$VERSION_NAME" \
  -o "$WORK_DIR/base.apk" \
  "$WORK_DIR/res.zip"

KOTLIN_LIB_DIR="$(cd "$(dirname "$KOTLINC")/../lib" 2>/dev/null && pwd || true)"
KOTLIN_STDLIB=""
if [ -n "$KOTLIN_LIB_DIR" ] && [ -f "$KOTLIN_LIB_DIR/kotlin-stdlib.jar" ]; then
  KOTLIN_STDLIB="$KOTLIN_LIB_DIR/kotlin-stdlib.jar"
fi

echo "[2/5] Compiling Kotlin sources..."
if [ -n "$KOTLIN_STDLIB" ]; then
  "$KOTLINC" \
    -no-reflect \
    -cp "$ANDROID_JAR" \
    -jvm-target 17 \
    -d "$WORK_DIR/app.jar" \
    "$APP_DIR"/java/cc/ginfo/fleet/bridge/*.kt
  D8_INPUTS=("$WORK_DIR/app.jar" "$KOTLIN_STDLIB")
else
  "$KOTLINC" \
    -no-reflect \
    -cp "$ANDROID_JAR" \
    -jvm-target 17 \
    -include-runtime \
    -d "$WORK_DIR/app.jar" \
    "$APP_DIR"/java/cc/ginfo/fleet/bridge/*.kt
  D8_INPUTS=("$WORK_DIR/app.jar")
fi

echo "[3/5] Converting bytecode to DEX with d8..."
"$BUILD_TOOLS/d8" \
  --release \
  --min-api 30 \
  --lib "$ANDROID_JAR" \
  --output "$WORK_DIR/dex" \
  "${D8_INPUTS[@]}"

echo "[4/5] Packaging and aligning APK..."
(cd "$WORK_DIR/dex" && zip -q -0 "$WORK_DIR/base.apk" classes*.dex)
"$BUILD_TOOLS/zipalign" -f -p 4 "$WORK_DIR/base.apk" "$WORK_DIR/aligned.apk"

echo "[5/5] Signing APK..."
KEYSTORE="${ANDROID_KEYSTORE_PATH:-$WORK_DIR/fleet-bridge-debug.p12}"
KS_ALIAS="${ANDROID_KEY_ALIAS:-fleetbridge}"
KS_PASS="${ANDROID_KEYSTORE_PASS:-fleetbridge-local}"
KEY_PASS="${ANDROID_KEY_PASS:-$KS_PASS}"

if [ ! -f "$KEYSTORE" ]; then
  keytool -genkeypair \
    -keystore "$KEYSTORE" \
    -storetype PKCS12 \
    -storepass "$KS_PASS" \
    -keypass "$KEY_PASS" \
    -alias "$KS_ALIAS" \
    -keyalg RSA \
    -keysize 2048 \
    -validity 10000 \
    -dname "CN=Fleet Bridge, O=Fleet, C=TW" >/dev/null 2>&1
fi

"$BUILD_TOOLS/apksigner" sign \
  --ks "$KEYSTORE" \
  --ks-key-alias "$KS_ALIAS" \
  --ks-pass "pass:$KS_PASS" \
  --key-pass "pass:$KEY_PASS" \
  --out "$OUT_APK" \
  "$WORK_DIR/aligned.apk"

"$BUILD_TOOLS/apksigner" verify --print-certs "$OUT_APK"

(
  cd "$(dirname "$OUT_APK")"
  base="$(basename "$OUT_APK")"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$base" > "${base}.sha256"
  else
    shasum -a 256 "$base" > "${base}.sha256"
  fi
)

echo "Built APK: $OUT_APK ($(ls -lh "$OUT_APK" | awk '{print $5}'))"
