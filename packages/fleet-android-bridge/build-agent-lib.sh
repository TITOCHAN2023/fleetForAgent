#!/usr/bin/env sh
# Cross-compiles the Go fleet agent into the APK as lib<abi>/libfleet.so (the
# built-in agent; FleetBridge execs it from nativeLibraryDir).
#
#   FLEET_AGENT_ABIS   ABIs to build (default "arm64-v8a"; add x86_64 for
#                      emulators)
#   FLEET_AGENT_SKIP=1 skip: the APK ships without the built-in agent
#
# A static GOOS=linux binary runs on Android as is (no bionic linker, no
# cgo), the same one Termux users install.
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
AGENT_DIR="$SCRIPT_DIR/../fleet-agent"
OUT_DIR="$SCRIPT_DIR/app/src/main/jniLibs"
ABIS="${FLEET_AGENT_ABIS:-arm64-v8a}"

if [ "${FLEET_AGENT_SKIP:-}" = "1" ]; then
  echo "build-agent-lib: skipped (FLEET_AGENT_SKIP=1)"
  exit 0
fi
if ! command -v go >/dev/null 2>&1; then
  echo "build-agent-lib: no Go toolchain on PATH; building without the built-in agent" >&2
  exit 0
fi

for abi in $ABIS; do
  case "$abi" in
    arm64-v8a) goarch=arm64 ;;
    x86_64) goarch=amd64 ;;
    armeabi-v7a) goarch=arm ;;
    *) echo "build-agent-lib: unsupported ABI $abi" >&2; exit 1 ;;
  esac
  mkdir -p "$OUT_DIR/$abi"
  echo "build-agent-lib: $abi"
  (cd "$AGENT_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" GOARM=7 \
    go build -trimpath -ldflags="-s -w" -o "$OUT_DIR/$abi/libfleet.so" .)
done
