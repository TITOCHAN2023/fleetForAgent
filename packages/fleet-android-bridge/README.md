# Fleet Android Bridge (Lightweight, Non-Root)

Lightweight two-layer setup for connecting a non-root Android phone (e.g. Pixel 11) to Fleet with both a full Linux bash environment and native Android UI/service control:

1. **Termux (`fleet` Go arm64 binary)**: Runs real bash (`run` / `live_shell` / `pane`), keeps a single WebSocket to Fleet Hub (`FLEET_DISABLE_RTC=1` recommended on cellular), and routes `desktop_screenshot` / `desktop_action` to `127.0.0.1:17980`.
2. **`FleetBridge` APK (pure Kotlin, zero heavy dependencies)**: Exposes 8 authenticated loopback HTTP endpoints backed by Android 11+ `AccessibilityService.takeScreenshot()`, `dispatchGesture()`, `ACTION_SET_TEXT` (native CJK input), `rootInActiveWindow` UI tree, and `NotificationListenerService`.

## Built-in agent (no Termux)

The APK can carry the Go agent itself: `build-agent-lib.sh` cross-compiles it
into `app/src/main/jniLibs/<abi>/libfleet.so` (Gradle runs it before every
build; `build-apk.sh` too). In the app, fill in **Built-in Fleet agent** (hub
URL, hub token, device name, permit) and tap **Save & Start Agent**. **Paste
Token** takes the token from the clipboard, for phones that refuse to paste into
hidden fields. That is
the whole setup: no Termux, no bridge-token copy step.

- The agent runs as a child process of the bridge's foreground service,
  restarted with backoff, and starts again after a reboot when enabled.
  Output goes to `files/fleet/agent.log` (**Show Agent Log**).
- The hub token is sealed with an Android Keystore key in the app's prefs; the
  agent keeps its own copy in its config under the app's private storage.
- Embedded mode (`FLEET_EMBEDDED=1`) turns self-update off (the binary lives in
  the read-only APK: update the app instead) and makes the agent's loopback
  settings API (`127.0.0.1:17890`) require a per-install Bearer token, since an
  Android app cannot look up which app owns a loopback connection.
- Shell commands run with the app's own sandbox and `/system/bin/sh` (toybox).
  Use Termux instead when you need packages such as `git` or `python`.

The Termux route below keeps working unchanged.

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
gradle assembleDebug   # Gradle 8.9
# APK: app/build/outputs/apk/debug/app-debug.apk
```

The phone sleeps while idle and is woken by a push message. That needs Firebase:
put the project's `google-services.json` in `app/` (it is git-ignored) before a
Gradle build. Without it, and in every `build-apk.sh` build, the agent stays
connected instead of sleeping, which uses more battery. The hub must hold a
service account of the same Firebase project (`FCM_SERVICE_ACCOUNT_JSON`).

Release APKs come from `scripts/package-android.sh`, which refuses to build one
without push.

## Security Defaults
- Loopback-only (`127.0.0.1:17980`) + 32-byte random Bearer token.
- Persistent notification with one-tap **Pause (OFF)** kill switch.
- Protected-app blocklist (banking, wallet, password managers, Play Store) + `FLAG_SECURE` window refusal.
- Screen capture & UI actions refused while device is locked by default.
