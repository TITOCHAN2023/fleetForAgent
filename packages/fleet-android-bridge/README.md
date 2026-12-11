# Fleet Android Bridge (Lightweight, Non-Root)

Lightweight two-layer setup for connecting a non-root Android phone (e.g. Pixel 11) to Fleet with both a full Linux bash environment and native Android UI/service control:

1. **Termux (`fleet` Go arm64 binary)**: Runs real bash (`run` / `live_shell` / `pane`), keeps a single WebSocket to Fleet Hub (`FLEET_DISABLE_RTC=1` recommended on cellular), and routes `desktop_screenshot` / `desktop_action` to `127.0.0.1:17980`.
2. **`FleetBridge` APK (pure Kotlin, zero heavy dependencies)**: Exposes 8 authenticated loopback HTTP endpoints backed by Android 11+ `AccessibilityService.takeScreenshot()`, `dispatchGesture()`, `ACTION_SET_TEXT` (native CJK input), `rootInActiveWindow` UI tree, and `NotificationListenerService`.

## Build

### 1. Cross-compile `fleet` for Termux (Android arm64)
```bash
cd packages/fleet-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o ../fleet-android-bridge/termux/fleet-android-arm64 .
```

### 2. Build `FleetBridge` APK
Requires JDK 17 + Android SDK (`compileSdk 35`, `minSdk 30`):
```bash
cd packages/fleet-android-bridge
./gradlew assembleDebug
# APK: app/build/outputs/apk/debug/app-debug.apk
```

## Security Defaults
- Loopback-only (`127.0.0.1:17980`) + 32-byte random Bearer token.
- Persistent notification with one-tap **Pause (OFF)** kill switch.
- Protected-app blocklist (banking, wallet, password managers, Play Store) + `FLAG_SECURE` window refusal.
- Screen capture & UI actions refused while device is locked by default.
