package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const defaultAndroidIdleSleep = 3 * time.Minute

func idleSleepDuration() time.Duration {
	if osKind() != "android" {
		return 0
	}
	raw := strings.TrimSpace(strings.ToLower(os.Getenv("FLEET_IDLE_SLEEP")))
	switch raw {
	case "":
		return defaultAndroidIdleSleep
	case "0", "off", "false", "no", "disabled":
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return defaultAndroidIdleSleep
	}
	if d < 20*time.Second {
		return 20 * time.Second
	}
	return d
}

func fetchAndroidPushToken() (string, string) {
	if osKind() != "android" {
		return "", ""
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("FLEET_ANDROID_BRIDGE")), "/")
	if base == "" {
		base = "http://127.0.0.1:17980"
	}
	tokPath := strings.TrimSpace(os.Getenv("FLEET_ANDROID_BRIDGE_TOKEN_FILE"))
	if tokPath == "" {
		tokPath = filepath.Join(fleetHome(), "bridge.token")
	}
	b, err := os.ReadFile(tokPath)
	if err != nil {
		return "", ""
	}
	bridgeTok := strings.TrimSpace(string(b))
	if bridgeTok == "" {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/push-token", nil)
	if err != nil {
		return "", ""
	}
	req.Header.Set("Authorization", "Bearer "+bridgeTok)
	res, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return "", ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", ""
	}
	var payload struct {
		OK       bool   `json:"ok"`
		Provider string `json:"provider"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		return "", ""
	}
	provider := strings.TrimSpace(strings.ToLower(payload.Provider))
	token := strings.TrimSpace(payload.Token)
	if !payload.OK || provider == "" || len(token) < 20 {
		return "", ""
	}
	return provider, token
}

const (
	// emptyWakeGrace is how long a woken device waits for a signed command.
	emptyWakeGrace   = time.Minute
	emptyWakesBefore = 3
	maxWakeMute      = time.Hour
)

// wakeCheck stops a hub from draining the battery with wake-ups that bring no
// signed command. It applies to devices with an owner; others cannot tell a real
// command from an invented one. a.mu guards it.
type wakeCheck struct {
	wokenAt time.Time // zero unless a wake-up still owes a command
	empty   int
	mute    time.Time
}

func (w *wakeCheck) reset() { *w = wakeCheck{} }

func (w *wakeCheck) muted(now time.Time) bool { return now.Before(w.mute) }

func (w *wakeCheck) overdue(now time.Time) bool {
	return !w.wokenAt.IsZero() && now.Sub(w.wokenAt) >= emptyWakeGrace
}

// slept counts a wake-up that brought nothing. From the third in a row on,
// wake-ups are ignored for a minute, then two, up to an hour.
func (w *wakeCheck) slept(now time.Time) {
	if w.wokenAt.IsZero() {
		return
	}
	w.wokenAt = time.Time{}
	w.empty++
	if over := w.empty - emptyWakesBefore; over >= 0 {
		w.mute = now.Add(min(maxWakeMute, time.Minute<<min(over, 6)))
	}
}

// noteSignedCommand: the owner is really there.
func (a *Agent) noteSignedCommand() {
	a.mu.Lock()
	a.lastActivity = time.Now()
	a.wakeCheck.reset()
	a.mu.Unlock()
}

func (a *Agent) noteActivity() {
	a.mu.Lock()
	a.lastActivity = time.Now()
	a.mu.Unlock()
}

func (a *Agent) signalWakeLocked() {
	if a.wakeCh != nil {
		select {
		case a.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (a *Agent) wakeFromSleep() (alreadyOnline bool) {
	a.mu.Lock()
	if a.ws != nil && a.conn == "online" {
		// Only a signed command shows that the owner needs the phone awake.
		if !a.signedOnlyLocked() {
			a.lastActivity = time.Now()
		}
		a.sleeping = false
		a.mu.Unlock()
		return true
	}
	wasSleeping := a.sleeping || a.conn == "sleeping"
	if wasSleeping && a.signedOnlyLocked() {
		now := time.Now()
		if a.wakeCheck.muted(now) {
			a.log("warn", "wake-up ignored: the last ones brought no signed command")
			a.mu.Unlock()
			return false
		}
		a.wakeCheck.wokenAt = now
	}
	a.lastActivity = time.Now()
	a.sleeping = false
	if a.conn == "sleeping" {
		a.conn = "offline"
	}
	hub := a.hubInput
	canConnect := a.enabled && !a.authRevoked && !a.restarting && strings.TrimSpace(hub) != "" && a.ws == nil && a.conn != "connecting"
	if wasSleeping {
		a.log("info", "wake signal received; reconnecting")
	}
	a.signalWakeLocked()
	a.mu.Unlock()
	if canConnect {
		go func() { _ = a.connect(hub) }()
	}
	return false
}

func (a *Agent) idleSleepLoop(ctx context.Context, c *websocket.Conn) {
	idleAfter := idleSleepDuration()
	if idleAfter <= 0 {
		return
	}
	checkEvery := 30 * time.Second
	if half := idleAfter / 2; half < checkEvery {
		checkEvery = half
	}
	if checkEvery < 5*time.Second {
		checkEvery = 5 * time.Second
	}
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.mu.Lock()
			if a.ws != c || a.sleeping || !a.enabled {
				a.mu.Unlock()
				return
			}
			idleFor := time.Since(a.lastActivity)
			if a.wakeCheck.overdue(time.Now()) {
				idleFor = idleAfter
			}
			idleSince := a.lastActivity
			sup := a.panes
			hasPending := a.pending != nil || a.desktopPending != nil
			a.mu.Unlock()

			if idleFor < idleAfter || hasPending || (sup != nil && sup.Busy()) {
				continue
			}

			provider, pushTok := fetchAndroidPushToken()
			if provider == "" || pushTok == "" {
				// Never sleep without an active FCM push token or Hub cannot wake us.
				continue
			}

			sleepEnv := Envelope{
				V:    1,
				Type: "sleep",
				ID:   fmt.Sprintf("%d", time.Now().UnixNano()),
				T:    time.Now().UnixMilli(),
				Body: map[string]any{
					"wake_push": map[string]any{
						"provider": provider,
						"token":    pushTok,
					},
				},
			}
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := wsjson.Write(writeCtx, c, sleepEnv)
			cancel()
			if err != nil {
				return
			}

			// Give the Hub a brief moment to persist sleeping state before FIN.
			time.Sleep(250 * time.Millisecond)

			a.mu.Lock()
			if a.ws != c || a.lastActivity != idleSince {
				a.mu.Unlock()
				continue
			}
			a.sleeping = true
			a.wakeCheck.slept(time.Now())
			a.conn = "sleeping"
			a.ws = nil
			cancelWS := a.cancel
			a.cancel = nil
			a.log("info", "idle sleep (wake-on-push armed)")
			a.mu.Unlock()

			if cancelWS != nil {
				cancelWS()
			}
			_ = c.Close(websocket.StatusNormalClosure, "idle sleep")
			a.pushUI()
			return
		}
	}
}
