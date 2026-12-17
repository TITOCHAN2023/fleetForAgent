package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSettingsTokenGuardsTheAPI(t *testing.T) {
	t.Setenv("FLEET_SETTINGS_TOKEN", "s3cret")
	h := secureSettingsHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	do := func(method, path, auth string) int {
		var body *strings.Reader
		if method == http.MethodPost {
			body = strings.NewReader("{}")
		} else {
			body = strings.NewReader("")
		}
		r := httptest.NewRequest(method, "http://127.0.0.1:17890"+path, body)
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/json")
		}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do(http.MethodPost, "/api/permit", ""); c != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401", c)
	}
	if c := do(http.MethodPost, "/api/connect", "Bearer wrong"); c != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d, want 401", c)
	}
	if c := do(http.MethodGet, "/api/state", "Bearer s3cret"); c != http.StatusNoContent {
		t.Fatalf("right token: %d", c)
	}
	if c := do(http.MethodPost, "/api/wake", "Bearer s3cret"); c != http.StatusNoContent {
		t.Fatalf("wake with token: %d", c)
	}
	// Plugins authenticate activity reports with their own token.
	if c := do(http.MethodPost, "/api/plugin-activity", ""); c == http.StatusUnauthorized {
		t.Fatal("plugin activity must not need the settings token")
	}
}

func TestSettingsWithoutTokenUnchanged(t *testing.T) {
	t.Setenv("FLEET_SETTINGS_TOKEN", "")
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17890/api/state", nil)
	if !settingsAuthorized(r) {
		t.Fatal("no configured token must authorize")
	}
}

func TestUnknownPeerNeedsSettingsToken(t *testing.T) {
	a, b := net.Pipe() // not TCP: the owner lookup cannot answer
	defer a.Close()
	defer b.Close()
	t.Setenv("FLEET_SETTINGS_TOKEN", "")
	if loopbackOwnerEnforced && loopbackPeerAllowed(a) {
		t.Fatal("unknown peer allowed without a settings token")
	}
	t.Setenv("FLEET_SETTINGS_TOKEN", "s3cret")
	if !loopbackPeerAllowed(a) {
		t.Fatal("unknown peer must reach the token check when a token is set")
	}
}

func TestEmbeddedEnv(t *testing.T) {
	t.Setenv("FLEET_EMBEDDED", "1")
	t.Setenv("FLEET_AUTO_UPDATE", "on")
	t.Setenv("FLEET_PERMIT", "Allow")
	a := &Agent{permit: PermitAsk, autoUpdate: true}
	a.applyEnv(true)
	if a.autoUpdate {
		t.Fatal("embedded agent must not auto-update")
	}
	if a.permit != PermitAllow {
		t.Fatalf("permit=%q want allow", a.permit)
	}
	if err := applyUpdate(a, updateRequest{}); err == nil || !strings.Contains(err.Error(), "FleetBridge") {
		t.Fatalf("applyUpdate err=%v", err)
	}
	t.Setenv("FLEET_PERMIT", "bogus")
	a.applyEnv(true)
	if a.permit != PermitAllow {
		t.Fatal("an unknown FLEET_PERMIT must leave the permit alone")
	}
}

func TestPosixShellExists(t *testing.T) {
	if p := posixShell(); p != "/bin/sh" && p != "/system/bin/sh" {
		t.Fatalf("shell %q", p)
	}
}
