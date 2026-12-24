package main

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strings"
)

// Embedded mode: the agent runs as a child process of the FleetBridge Android
// app (FLEET_EMBEDDED=1), launched from the APK's read-only native library
// directory. The app owns the lifecycle and the configuration, so:
//   - the binary cannot replace itself: updates come with the app;
//   - the app passes hub, token, name and permit through the environment;
//   - the settings API needs FLEET_SETTINGS_TOKEN, because an Android app
//     cannot read /proc/net/tcp to tell which app is on the other end.

func envTruthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func embeddedMode() bool { return envTruthy("FLEET_EMBEDDED") }

const embeddedUpdateMsg = "this agent is built into the FleetBridge app: update the app instead"

// settingsToken, when set, is required as a Bearer token on every settings
// API request (and lets connections through whose owner cannot be looked up).
func settingsToken() string { return strings.TrimSpace(os.Getenv("FLEET_SETTINGS_TOKEN")) }

// settingsAuthorized checks the Bearer token, if one is configured.
func settingsAuthorized(r *http.Request) bool {
	tok := settingsToken()
	if tok == "" {
		return true
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(tok)) == 1
}

// settingsAuthTransport adds the settings token to the CLI's requests.
type settingsAuthTransport struct{ base http.RoundTripper }

func (t settingsAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if tok := settingsToken(); tok != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return t.base.RoundTrip(r)
}
