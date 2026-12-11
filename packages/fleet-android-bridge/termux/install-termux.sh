#!/usr/bin/env sh
# One-shot Termux setup for Pixel / Android (non-root) Fleet + FleetBridge.
set -eu

PREFIX_BIN="${PREFIX:-/data/data/com.termux/files/usr}/bin"
BOOT_DIR="$HOME/.termux/boot"
SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"

mkdir -p "$HOME/.fleet-agent" "$BOOT_DIR"
chmod 700 "$HOME/.fleet-agent"

if [ -f "$SCRIPT_DIR/phone" ]; then
  install -m 755 "$SCRIPT_DIR/phone" "$PREFIX_BIN/phone"
  echo "Installed phone CLI -> $PREFIX_BIN/phone"
fi

if [ -f "$SCRIPT_DIR/fleet-android-arm64" ]; then
  install -m 755 "$SCRIPT_DIR/fleet-android-arm64" "$PREFIX_BIN/fleet"
  echo "Installed fleet binary -> $PREFIX_BIN/fleet"
fi

cat > "$BOOT_DIR/start-fleet.sh" <<'EOF'
#!/data/data/com.termux/files/usr/bin/sh
termux-wake-lock 2>/dev/null || true
export FLEET_DISABLE_RTC=1
export FLEET_ANDROID_BRIDGE=http://127.0.0.1:17980
fleet start >/dev/null 2>&1 || fleet --daemon >/dev/null 2>&1 &
EOF
chmod 700 "$BOOT_DIR/start-fleet.sh"

cat <<'EOF'

Next steps on your Pixel:
1. Install FleetBridge APK, enable Accessibility + Notification Access, set Battery = Unrestricted.
2. Tap "Copy Termux Bridge Token Command" inside FleetBridge and paste it in Termux.
3. Run once to connect your hub:
     export FLEET_DISABLE_RTC=1
     fleet start --hub https://fleet.ginfo.cc --token <YOUR_HUB_TOKEN> --permit allow
4. Verify:
     phone info
     phone ui
EOF
