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
command -v javac >/dev/null 2>&1 || die "javac not found (install a JDK)"

# zip_add ARCHIVE DIR FILES...: add FILES (relative to DIR) to ARCHIVE.
# Uses zip, or Python's zipfile where zip is not installed.
zip_add() {
  archive="$1"
  dir="$2"
  shift 2
  if command -v zip >/dev/null 2>&1; then
    (cd "$dir" && zip -q "$archive" "$@")
  else
    command -v python3 >/dev/null 2>&1 || die "zip or python3 required"
    python3 -I -c 'import sys, zipfile
a, d, files = sys.argv[1], sys.argv[2], sys.argv[3:]
with zipfile.ZipFile(a, "a", zipfile.ZIP_DEFLATED) as z:
    for f in files:
        z.write(d + "/" + f, f)' "$archive" "$dir" "$@"
  fi
}

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

mkdir -p "$WORK_DIR/dex" "$(dirname "$OUT_APK")"

echo "[0/5] Building the built-in agent (libfleet.so)..."
sh "$SCRIPT_DIR/build-agent-lib.sh"

echo "[1/5] Compiling resources with aapt2..."
# extractNativeLibs: the agent is exec'd from nativeLibraryDir, so it must be
# a file on disk (Gradle builds set this with packaging.jniLibs).
sed -e 's|<manifest xmlns:android=|<manifest package="cc.ginfo.fleet.bridge" xmlns:android=|' \
  -e 's|<application|<application android:extractNativeLibs="true"|' \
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
  --java "$WORK_DIR/gen" \
  "$WORK_DIR/res.zip"

# R (resource ids) is Java: compile it for kotlinc's classpath and for d8.
mkdir -p "$WORK_DIR/rclasses"
javac -nowarn -source 17 -target 17 -cp "$ANDROID_JAR" -d "$WORK_DIR/rclasses" \
  $(find "$WORK_DIR/gen" -name '*.java')
R_CLASSES=($(find "$WORK_DIR/rclasses" -name '*.class'))

KOTLIN_LIB_DIR="$(cd "$(dirname "$KOTLINC")/../lib" 2>/dev/null && pwd || true)"
KOTLIN_STDLIB=""
if [ -n "$KOTLIN_LIB_DIR" ] && [ -f "$KOTLIN_LIB_DIR/kotlin-stdlib.jar" ]; then
  KOTLIN_STDLIB="$KOTLIN_LIB_DIR/kotlin-stdlib.jar"
fi

echo "[2/5] Compiling Kotlin sources..."
# No Firebase jars here: swap the FCM service for its no-op stand-in.
KT_SOURCES=()
for f in "$APP_DIR"/java/cc/ginfo/fleet/bridge/*.kt; do
  [ "$(basename "$f")" = FleetMessagingService.kt ] || KT_SOURCES+=("$f")
done
KT_SOURCES+=("$SCRIPT_DIR/app/src/nofcm/java/cc/ginfo/fleet/bridge/FleetMessagingService.kt")
if [ -n "$KOTLIN_STDLIB" ]; then
  "$KOTLINC" \
    -no-reflect \
    -cp "$ANDROID_JAR:$WORK_DIR/rclasses" \
    -jvm-target 17 \
    -d "$WORK_DIR/app.jar" \
    "${KT_SOURCES[@]}"
  D8_INPUTS=("$WORK_DIR/app.jar" "$KOTLIN_STDLIB" "${R_CLASSES[@]}")
else
  "$KOTLINC" \
    -no-reflect \
    -cp "$ANDROID_JAR:$WORK_DIR/rclasses" \
    -jvm-target 17 \
    -include-runtime \
    -d "$WORK_DIR/app.jar" \
    "${KT_SOURCES[@]}"
  D8_INPUTS=("$WORK_DIR/app.jar" "${R_CLASSES[@]}")
fi

echo "[3/5] Converting bytecode to DEX with d8..."
"$BUILD_TOOLS/d8" \
  --release \
  --min-api 30 \
  --lib "$ANDROID_JAR" \
  --output "$WORK_DIR/dex" \
  "${D8_INPUTS[@]}"

echo "[4/5] Packaging and aligning APK..."
zip_add "$WORK_DIR/base.apk" "$WORK_DIR/dex" $(cd "$WORK_DIR/dex" && ls classes*.dex)
if [ -d "$APP_DIR/jniLibs" ]; then
  mkdir -p "$WORK_DIR/native/lib"
  cp -R "$APP_DIR/jniLibs/." "$WORK_DIR/native/lib/"
  zip_add "$WORK_DIR/base.apk" "$WORK_DIR/native" $(cd "$WORK_DIR/native" && find lib -type f)
fi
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
