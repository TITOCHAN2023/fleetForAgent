package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/activity"
	"github.com/TITOCHAN2023/fleetForAgent/internal/desktop"
	"github.com/TITOCHAN2023/fleetForAgent/internal/hostaudit"
	"github.com/TITOCHAN2023/fleetForAgent/internal/keepalive"
	"github.com/TITOCHAN2023/fleetForAgent/internal/pane"
	"github.com/TITOCHAN2023/fleetForAgent/internal/policy"
	"github.com/TITOCHAN2023/fleetForAgent/internal/receipts"
	"github.com/TITOCHAN2023/fleetForAgent/internal/tray"
	"github.com/TITOCHAN2023/fleetForAgent/internal/vault"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var agentVersion = "0.7.0"

//go:embed ui/index.html
var uiHTML []byte

//go:embed ui/device.js
var deviceJS []byte

type Permit string

const (
	PermitOff   Permit = "off"
	PermitAsk   Permit = "ask"
	PermitAllow Permit = "allow"
)

type LogLine struct {
	ID    string `json:"id"`
	T     int64  `json:"t"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

const (
	pendingKindRun  = "run"
	pendingKindType = "type"
)

type permitVerdict int

const (
	permitProceed permitVerdict = iota
	permitRefuse
	permitAsk
)

type Pending struct {
	Actor       string                     `json:"-"`
	Corr        string                     `json:"corr"`
	Command     string                     `json:"command"`
	Requested   int64                      `json:"requestedAt"`
	Kind        string                     `json:"kind,omitempty"`
	Fingerprint string                     `json:"-"`
	PaneID      string                     `json:"-"`
	Keys        string                     `json:"-"`
	Key         string                     `json:"-"`
	Plugin      *pluginRequest             `json:"-"`
	Peer        *pluginPeerPendingApproval `json:"-"`
	Sink        EnvelopeSink               `json:"-"`
}

type Envelope struct {
	V    int            `json:"v"`
	Type string         `json:"type"`
	ID   string         `json:"id"`
	Corr string         `json:"corr,omitempty"`
	T    int64          `json:"t"`
	Body map[string]any `json:"body"`
}

// EnvelopeSink is the only business-response transport boundary. WSS and RTC
// both carry the exact same Envelope; handlers must not know which one won.
type EnvelopeSink func(context.Context, Envelope) error

func wsEnvelopeSink(c *websocket.Conn) EnvelopeSink {
	return func(ctx context.Context, env Envelope) error {
		writeCtx, cancel := withWriteTimeout(ctx)
		defer cancel()
		return wsjson.Write(writeCtx, c, env)
	}
}

// relayEnvelopeSink returns the currently authenticated control transport.
// relaySink is test-only injection; production always uses the live WSS.
func (a *Agent) relayEnvelopeSink() EnvelopeSink {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.authRevoked {
		return nil
	}
	if a.relaySink != nil {
		return a.relaySink
	}
	if a.ws == nil {
		return nil
	}
	return a.hubSink(a.ws)
}

type State struct {
	Enabled         bool               `json:"enabled"`
	Permit          Permit             `json:"permit"`
	HubInput        string             `json:"hubInput"`
	HubToken        string             `json:"hubToken"`
	OwnerKey        string             `json:"ownerKey,omitempty"`
	DeviceKey       string             `json:"deviceKey,omitempty"`
	DeviceID        string             `json:"deviceId"`
	AgentVer        string             `json:"agentVer"`
	WSS             string             `json:"wss"`
	Conn            string             `json:"conn"`
	Route           string             `json:"route,omitempty"`
	Error           string             `json:"error"`
	HostAuditHealth []hostaudit.Health `json:"host_audit_health,omitempty"`
	ActivityError   string             `json:"activity_error,omitempty"`
	Logs            []LogLine          `json:"logs"`
	Pending         *Pending           `json:"pending"`
	AutoUpdate      bool               `json:"autoUpdate"`
	Update          updateInfo         `json:"update"`
}

type Agent struct {
	hostObservations         hostaudit.Registry
	storageMu                sync.Mutex
	storageManager           *vault.Manager
	storageCipher            *vault.Cipher
	storageLocked            atomic.Bool
	storageDir, storageError string
	invocationReceipts       *receipts.Store
	activity                 *activity.Store
	activityMu               sync.Mutex
	activityError            string
	pluginScopes             map[string]pluginEventScope
	taskMu                   sync.Mutex
	pluginTasks              map[string]context.CancelFunc
	pluginInvocations        map[string]*pluginInvocationReceipt
	taskCancelled            map[string]bool
	pageMu                   sync.Mutex
	pages                    map[string]pluginPageSession
	mu                       sync.Mutex
	operationMu              sync.Mutex
	operations               map[string]*operationReceipt
	runAdmissions            map[string]int
	enabled                  bool
	permit                   Permit
	hubInput                 string
	hubToken                 string
	signed                   *signedAccount
	signedErr                error
	signedBusy               chan struct{}
	wakeCheck                wakeCheck
	authKid                  string
	authRevoked              bool
	deviceID                 string
	wss                      string
	conn                     string
	proxyMode                string
	lastRouteKey             string
	routeLabel               string
	err                      string
	logs                     []LogLine
	pending                  *Pending
	desktopPending           *Pending
	desktopShotGranted       bool
	desktopInputGranted      bool
	desktopInputExpires      time.Time
	desktopDeniedOnce        bool
	lastFrame                *desktop.DesktopFrame
	lastDigest               string
	lastSig                  *desktop.Sig // tile grid of the last frame the model saw
	shotTimes                []time.Time
	actTimes                 []time.Time
	backend                  desktop.Backend
	osBackend                desktop.Backend
	seq                      int
	ws                       *websocket.Conn
	cancel                   context.CancelFunc
	cfgPath                  string
	panes                    *pane.Supervisor
	paneSinks                map[string]EnvelopeSink
	rtcSessions              map[string]*rtcAgentSession
	rtcPending               map[string]*rtcPendingOffer
	peerSessions             map[string]*pluginPeerSession
	peerDeliveries           map[string]struct{}
	peerDeliveryOrder        []string
	peerCancelReceipts       map[string]struct{}
	peerCancelOrder          []string
	peerCancelRecovery       map[string]*pluginPeerSession
	peerRecoveryOrder        []string
	hb                       time.Duration
	sleeping                 bool
	wakeCh                   chan struct{}
	lastActivity             time.Time
	restarting               bool
	updateCommitting         bool
	activeWork               int
	autoUpdate               bool
	updateSig                versionSignal
	policyBlocked            func(string) bool
	relaySink                EnvelopeSink
	routeResolver            func(targetWSS, proxyMode, stickyKey string) []hubRoute
}

func (a *Agent) log(level, msg string) {
	msg = activity.Redact(redactSecrets(msg))
	a.seq++
	line := LogLine{ID: fmt.Sprintf("l%d", a.seq), T: time.Now().UnixMilli(), Level: level, Msg: msg}
	a.logs = append([]LogLine{line}, a.logs...)
	if len(a.logs) > 200 {
		a.logs = a.logs[:200]
	}
	log.Printf("%s %s", level, msg)
	a.record(activity.Event{Kind: "device", Phase: level, Source: "core", Summary: msg})
}

func (a *Agent) snapshot() State {
	logs := make([]LogLine, len(a.logs))
	copy(logs, a.logs)
	pending := a.pending
	if a.desktopPending != nil {
		pending = a.desktopPending
	}
	return State{
		Enabled:    a.enabled,
		Permit:     a.permit,
		HubInput:   a.hubInput,
		HubToken:   a.hubToken,
		DeviceID:   a.deviceID,
		AgentVer:   agentVersion,
		WSS:        a.wss,
		Conn:       a.conn,
		Route:      a.routeLabel,
		Error:      a.err,
		Logs:       logs,
		Pending:    pending,
		AutoUpdate: a.autoUpdate,
		Update:     updateStatus(),
	}
}

func (a *Agent) publicSnapshot() State {
	s := a.snapshot()
	s.HubToken = a.publicTokenLocked()
	if a.signed != nil {
		s.OwnerKey = a.signed.pin.String()
		s.DeviceKey = a.signed.device.Fingerprint().String()
	}
	a.activityMu.Lock()
	s.ActivityError = a.activityError
	s.HostAuditHealth = a.hostObservations.Health()
	a.activityMu.Unlock()
	return s
}

// inputVerdict is called with a.mu held.
func (a *Agent) inputVerdict() (permitVerdict, string) {
	if a.storageLocked.Load() {
		return permitRefuse, "fleet: encrypted storage is locked"
	}
	if !a.enabled || a.permit == PermitOff {
		return permitRefuse, "fleet: permit=off — 本机不允许执行"
	}
	if a.permit == PermitAllow {
		return permitProceed, ""
	}
	if a.pending != nil {
		return permitRefuse, "fleet: another command is waiting for consent"
	}
	return permitAsk, ""
}

func (a *Agent) commandBlocked(command string) bool {
	if a.policyBlocked != nil {
		return a.policyBlocked(command)
	}
	return policy.Blocked(command)
}

func (a *Agent) save() {
	cfg := map[string]any{
		"enabled":    a.enabled,
		"permit":     a.permit,
		"hubInput":   a.hubInput,
		"hubToken":   a.hubToken,
		"deviceId":   a.deviceID,
		"autoUpdate": a.autoUpdate,
	}
	if strings.TrimSpace(a.proxyMode) != "" {
		cfg["proxy"] = strings.TrimSpace(a.proxyMode)
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	_ = os.WriteFile(a.cfgPath, b, 0o600)
}

func (a *Agent) load() {
	a.loadSigned()
	b, err := os.ReadFile(a.cfgPath)
	if err != nil {
		a.permit = PermitAsk
		a.deviceID = newDeviceID()
		a.autoUpdate = false
		a.applyEnv(false)
		if a.signed != nil {
			a.deviceID = a.signed.deviceID
		}
		a.save()
		return
	}
	var cfg struct {
		Enabled    bool   `json:"enabled"`
		Permit     Permit `json:"permit"`
		HubInput   string `json:"hubInput"`
		HubToken   string `json:"hubToken"`
		DeviceID   string `json:"deviceId"`
		Proxy      string `json:"proxy"`
		AutoUpdate *bool  `json:"autoUpdate"`
	}
	a.autoUpdate = false
	if json.Unmarshal(b, &cfg) == nil {
		a.enabled = cfg.Enabled
		a.permit = cfg.Permit
		a.hubInput = cfg.HubInput
		a.hubToken = cfg.HubToken
		a.deviceID = cfg.DeviceID
		a.proxyMode = strings.TrimSpace(cfg.Proxy)
		if cfg.AutoUpdate != nil {
			a.autoUpdate = *cfg.AutoUpdate
		}
	}
	if a.permit == "" {
		a.permit = PermitAsk
	}
	if a.deviceID == "" {
		a.deviceID = newDeviceID()
	}
	a.applyEnv(true)
	if a.signed != nil {
		a.deviceID = a.signed.deviceID
	}
	a.save()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (a *Agent) applyEnv(hadCfg bool) {
	if v := firstNonEmpty(os.Getenv("FLEET_URL"), os.Getenv("FLEET_HUB")); v != "" {
		a.hubInput = v
	}
	if v := firstNonEmpty(os.Getenv("FLEET_TOKEN"), os.Getenv("FLEET_HUB_TOKEN")); v != "" && a.envTokenAllowed(v) {
		a.hubToken = v
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_ENABLED"))) {
	case "1", "true", "yes", "on":
		a.enabled = true
	case "0", "false", "no", "off":
		a.enabled = false
	default:
		if isHeadlessUnixOS() && !hadCfg && strings.TrimSpace(a.hubInput) != "" {
			a.enabled = true
		}
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_AUTO_UPDATE"))) {
	case "1", "true", "yes", "on":
		a.autoUpdate = true
	case "0", "false", "no", "off":
		a.autoUpdate = false
	}
	if embeddedMode() {
		a.autoUpdate = false
	}
	switch p := Permit(strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_PERMIT")))); p {
	case PermitOff, PermitAsk, PermitAllow:
		a.permit = p
	}
}

func normalizeHub(raw string) (wss string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("Enter the hub address")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	s = strings.Replace(s, "https://", "wss://", 1)
	s = strings.Replace(s, "http://", "ws://", 1)
	if !strings.Contains(strings.TrimPrefix(strings.TrimPrefix(s, "wss://"), "ws://"), "/") {
		s += "/v1/device"
	}
	return s, nil
}

func (a *Agent) setEnabled(on bool) {
	a.mu.Lock()
	a.enabled = on
	a.wakeCheck.reset()
	if !on {
		a.hostObservations.Stop("device_disabled")
	}
	hub := a.hubInput
	if !on {
		a.disconnectLocked("本机开关已关闭")
	}
	a.log("info", map[bool]string{true: "agent enabled", false: "agent disabled"}[on])
	a.save()
	a.mu.Unlock()
	keepalive.Set(on)
	if on && strings.TrimSpace(hub) != "" {
		go func() { _ = a.connect(hub) }()
	}
	a.pushUI()
}

func (a *Agent) setPermit(p Permit) {
	var peerSessions []*pluginPeerSession
	var pending *Pending
	a.mu.Lock()
	if p == PermitOff || p == PermitAsk || p == PermitAllow {
		a.permit = p
		a.wakeCheck.reset()
		a.desktopShotGranted = false
		a.desktopInputGranted = false
		a.desktopPending = nil
		a.lastFrame = nil
		a.lastDigest = ""
		a.log("info", "permit → "+string(p))
		if p == PermitOff {
			a.hostObservations.Stop("permit_revoked")
			a.cancelPluginTasks()
			pending = a.pending
			a.pending = nil
			peerSessions = a.takePluginPeersLocked()
		}
		a.save()
	}
	ws := a.ws
	a.mu.Unlock()
	if len(peerSessions) > 0 {
		rejectPluginPeers(peerSessions, "DEVICE_DISABLED")
	}
	if pending != nil && pending.Kind != pendingKindPluginPeer {
		rejectPending(pending, errors.New("fleet: permit=off — 本机不允许执行"))
	}
	a.pushUI()
	if ws != nil {
		_ = wsjson.Write(context.Background(), ws, Envelope{
			V: 1, Type: "ping", ID: fmt.Sprintf("%d", time.Now().UnixNano()), T: time.Now().UnixMilli(),
			Body: map[string]any{"agent_ver": agentVersion, "permit": string(p), "caps": a.caps()},
		})
	}
}

func (a *Agent) pushUI() {
	a.mu.Lock()
	s := a.publicSnapshot()
	a.mu.Unlock()
	tray.Update(traySnap(s))
}

func (a *Agent) disconnectLocked(reason string) {
	a.cancelPluginTasks()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	if a.ws != nil {
		_ = a.ws.Close(websocket.StatusNormalClosure, reason)
		a.ws = nil
	}
	pending := a.pending
	a.pending = nil
	if pending != nil && pending.Kind == pendingKindRun {
		go rejectPending(pending, errors.New("fleet: connection closed before local approval; command not started"))
	} else if pending != nil {
		go rejectPending(pending, errors.New("fleet: device disconnected"))
	}
	sessions := a.takeRTCSessionsLocked()
	peerSessions := a.takePluginPeersLocked()
	if len(sessions) > 0 {
		go closeRTCSessions(sessions)
	}
	if len(peerSessions) > 0 {
		go cancelPluginPeers(peerSessions)
	}
	a.clearDesktopSessionLocked()
	a.conn = "offline"
	a.log("warn", reason)
}

func (a *Agent) clearDesktopSessionLocked() {
	a.desktopPending = nil
	a.desktopShotGranted = false
	a.desktopInputGranted = false
	a.lastFrame = nil
	a.lastDigest = ""
}

func (a *Agent) connect(hub string) error {
	a.mu.Lock()
	if !a.enabled {
		a.mu.Unlock()
		return fmt.Errorf("Turn on this computer first")
	}
	if a.authRevoked {
		a.mu.Unlock()
		return fmt.Errorf("Hub token was reset or revoked. Paste the new token to reconnect.")
	}
	wss, err := normalizeHub(hub)
	if err != nil {
		a.err = err.Error()
		a.conn = "error"
		a.log("error", a.err)
		a.mu.Unlock()
		return err
	}
	a.hubInput = hub
	a.wss = wss
	a.conn = "connecting"
	a.err = ""
	if a.deviceID == "" {
		a.deviceID = newDeviceID()
	}
	a.log("info", "connecting "+wss)
	if a.cancel != nil {
		a.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	tok := a.hubToken
	signedOnly := a.signedOnlyLocked()
	if signedOnly {
		// Opened while the hub was still trusted. Nothing else closes them if
		// the old connection is already gone.
		go closeRTCSessions(a.takeRTCSessionsLocked())
		go cancelPluginPeers(a.takePluginPeersLocked())
	}
	if tok == "" && !signedOnly {
		tok = os.Getenv("FLEET_HUB_TOKEN")
	}
	deviceID := a.deviceID
	proxyMode := effectiveProxyMode(a.proxyMode)
	stickyRoute := a.lastRouteKey
	a.mu.Unlock()
	claims, _ := verifyTokenV1(tok)

	resolveRoutes := a.routeResolver
	if resolveRoutes == nil {
		resolveRoutes = resolveHubRoutes
	}
	routes := resolveRoutes(wss, proxyMode, stickyRoute)
	var (
		c          *websocket.Conn
		usedRoute  hubRoute
		connectErr error
	)
	for i, route := range routes {
		if ctx.Err() != nil {
			connectErr = ctx.Err()
			break
		}
		challengeClient, challengeTr := newHubHTTPClient(route, 15*time.Second)
		var auth string
		if signedOnly {
			auth, err = a.signedAuthorization(ctx, wss, challengeClient)
		} else {
			auth, err = highSecAuthorizationWithClient(ctx, wss, tok, challengeClient)
		}
		challengeTr.CloseIdleConnections()
		if err != nil {
			connectErr = err
			if strings.Contains(err.Error(), "HIGH_SEC:") || ctx.Err() != nil {
				break
			}
			if i+1 < len(routes) {
				a.mu.Lock()
				a.log("warn", fmt.Sprintf("route %s failed (%v); trying %s", route.label(), err, routes[i+1].label()))
				a.mu.Unlock()
			}
			continue
		}

		headers := map[string][]string{
			"X-Fleet-Proto": {"1"},
			"X-Device-Id":   {deviceID},
			"X-Device-Name": {deviceName()},
			"X-Device-Os":   {osKind()},
		}
		if auth != "" {
			headers["Authorization"] = []string{auth}
		}

		wsClient, wsTr := newHubHTTPClient(route, 0)
		dialCtx, dialCancel := context.WithTimeout(ctx, wsDialTimeout)
		conn, res, dialErr := websocket.Dial(dialCtx, wss, &websocket.DialOptions{
			HTTPHeader: headers,
			HTTPClient: wsClient,
		})
		dialCancel()
		if dialErr == nil {
			c = conn
			usedRoute = route
			connectErr = nil
			break
		}
		wsTr.CloseIdleConnections()
		dialErr = explainRefusal(res, dialErr)
		connectErr = dialErr
		if ctx.Err() != nil {
			break
		}
		if i+1 < len(routes) {
			a.mu.Lock()
			a.log("warn", fmt.Sprintf("route %s failed (%v); trying %s", route.label(), dialErr, routes[i+1].label()))
			a.mu.Unlock()
		}
	}

	a.mu.Lock()
	if connectErr != nil {
		if strings.Contains(connectErr.Error(), "HIGH_SEC:") {
			a.conn = "auth_failed"
		} else {
			a.conn = "error"
		}
		a.err = connectErr.Error()
		a.log("error", a.err)
		a.save()
		a.mu.Unlock()
		a.pushUI()
		return connectErr
	}
	c.SetReadLimit(256 << 10)
	a.ws = c
	a.lastRouteKey = usedRoute.key()
	a.routeLabel = usedRoute.label()
	if claims != nil {
		a.authKid = claims.Kid
	} else {
		a.authKid = ""
	}
	a.authRevoked = false
	a.sleeping = false
	a.lastActivity = time.Now()
	a.conn = "online"
	if usedRoute.isDirect() {
		a.log("info", "online id="+deviceID)
	} else {
		a.log("info", fmt.Sprintf("online id=%s via %s", deviceID, usedRoute.label()))
	}
	a.save()
	permit := string(a.permit)
	a.mu.Unlock()
	caps := a.caps()
	helloBody := map[string]any{
		"os":        osKind(),
		"arch":      runtime.GOARCH,
		"hostname":  deviceName(),
		"caps":      caps,
		"agent_ver": agentVersion,
		"permit":    permit,
		"egress":    "internet",
		"device_id": deviceID,
	}
	if provider, pushTok := fetchAndroidPushToken(); provider != "" && pushTok != "" {
		helloBody["wake_push"] = map[string]any{"provider": provider, "token": pushTok}
	}
	hello := Envelope{V: 1, Type: "hello", ID: fmt.Sprintf("%d", time.Now().UnixNano()), T: time.Now().UnixMilli(), Body: helloBody}
	a.pushUI()
	_ = wsjson.Write(ctx, c, hello)
	go a.readLoop(ctx, c)
	go a.coalesceLoop(ctx, c)
	go a.heartbeatLoop(ctx, c)
	go a.autoUpdateLoop(ctx)
	go a.idleSleepLoop(ctx, c)
	return nil
}

// explainRefusal replaces the bare handshake error with the hub's own reason
// when it refuses this device id, so the person at the machine can fix it.
func explainRefusal(res *http.Response, err error) error {
	if res == nil || res.StatusCode != http.StatusConflict || res.Body == nil {
		return err
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.NewDecoder(res.Body).Decode(&body) != nil || body.Error == "" {
		return err
	}
	return fmt.Errorf("Hub refused this machine: %s", body.Error)
}

func (a *Agent) maintain() {
	backoff := time.Second
	pollInterval := 500 * time.Millisecond
	if osKind() == "android" {
		pollInterval = 5 * time.Second
	}
	for {
		a.mu.Lock()
		sleeping := a.sleeping
		wakeCh := a.wakeCh
		a.mu.Unlock()
		if sleeping && wakeCh != nil {
			// Zero wakeups while sleeping; resume immediately on /api/wake.
			<-wakeCh
			backoff = time.Second
			continue
		}
		time.Sleep(pollInterval)
		a.mu.Lock()
		want := a.wantsReconnectLocked()
		hub := a.hubInput
		a.mu.Unlock()
		if !want {
			backoff = time.Second
			continue
		}
		time.Sleep(backoff)
		a.mu.Lock()
		want = a.wantsReconnectLocked()
		hub = a.hubInput
		a.mu.Unlock()
		if !want {
			continue
		}
		err := a.connect(hub)
		if err != nil && backoff < 20*time.Second {
			backoff *= 2
			continue
		}
		backoff = time.Second
	}
}

func isAndroidEnv() bool {
	if runtime.GOOS == "android" {
		return true
	}
	return strings.TrimSpace(os.Getenv("TERMUX_VERSION")) != "" ||
		strings.TrimSpace(os.Getenv("ANDROID_ROOT")) != ""
}

func osKind() string {
	if isAndroidEnv() {
		return "android"
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return runtime.GOOS
	}
	return "linux"
}

func newDeviceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func hostname() string {
	h, _ := os.Hostname()
	if h == "" {
		return "fleet-agent"
	}
	return h
}

// deviceName is X-Device-Name / hello hostname. FLEET_NAME overrides so a test
// agent is not listed as a second copy of the machine hostname.
func deviceName() string {
	if v := strings.TrimSpace(os.Getenv("FLEET_NAME")); v != "" {
		return v
	}
	return hostname()
}

func rtcDisabledByEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_DISABLE_RTC"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func agentCaps() []string {
	caps := []string{"shell", "pane", "plugins", "plugin_peer_session_v1", "operation_recovery_v1"}
	if !rtcDisabledByEnv() {
		caps = append(caps, "rtc_v1")
	}
	if runtime.GOOS != "windows" {
		caps = append(caps, "live_shell")
	}
	if desktop.Supported() {
		caps = append(caps, "computer_use", "desktop_batch")
	}
	if desktop.AndroidBridgeConfigured() {
		caps = append(caps, "phone_use") // ui, tap_element, open_app
	}
	return caps
}

func (a *Agent) readLoop(ctx context.Context, c *websocket.Conn) {
	defer func() {
		var pending *Pending
		var sessions []*rtcAgentSession
		var peerSessions []*pluginPeerSession
		a.mu.Lock()
		if a.ws == c {
			a.ws = nil
			if a.conn != "auth_failed" && a.conn != "sleeping" {
				a.conn = "offline"
			}
			a.paneSinks = nil
			pending = a.pending
			a.pending = nil
			sessions = a.takeRTCSessionsLocked()
			peerSessions = a.takePluginPeersLocked()
			a.clearDesktopSessionLocked()
			a.log("warn", "socket closed")
		}
		a.mu.Unlock()
		if pending != nil && pending.Kind == pendingKindRun {
			rejectPending(pending, errors.New("fleet: connection closed before local approval; command not started"))
		}
		closeRTCSessions(sessions)
		abortPluginPeers(peerSessions)
		a.pushUI()
	}()
	for {
		var env Envelope
		if err := wsjson.Read(ctx, c, &env); err != nil {
			return
		}
		if a.signedOnly() {
			a.handleSignedTransport(ctx, c, env)
			continue
		}
		switch env.Type {
		case "hello_ok":
			a.noteHubUpdate(env.Body)
		case "pong":
			a.noteHubUpdate(env.Body)
		case "ask_heartbeat":
			a.noteActivity()
			a.noteHubUpdate(env.Body)
			go a.sendPresence(ctx, c)
		case "sleep_ok":
			// Hub acknowledged Wake-on-Push sleep.
		case "ping":
			a.noteHubUpdate(env.Body)
			pingID := env.ID
			go func() {
				writeCtx, cancel := withWriteTimeout(ctx)
				defer cancel()
				_ = wsjson.Write(writeCtx, c, Envelope{V: 1, Type: "pong", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: pingID, T: time.Now().UnixMilli(), Body: map[string]any{}})
			}()
		case "auth_revoked":
			if a.handleAuthRevoked(c, env) {
				return
			}
		case "rtc_offer":
			a.handleRTCOffer(ctx, c, env)
		case "rtc_ticket":
			a.handleRTCTicket(env)
		case "rtc_cancel":
			sid, _ := env.Body["sid"].(string)
			a.cancelRTCSession(sid)
		case "peer_session_prepare", "peer_session_round_prepare", "peer_session_signal", "peer_session_ticket":
			a.handlePluginPeerDelivery(ctx, wsEnvelopeSink(c), env)
		case "peer_session_update":
			if _, delivered := env.Body["delivery_id"]; delivered {
				a.handlePluginPeerDelivery(ctx, wsEnvelopeSink(c), env)
			} else {
				a.handlePluginPeerUpdate(env)
			}
		default:
			a.dispatchEnvelope(ctx, wsEnvelopeSink(c), env)
		}
	}
}

func (a *Agent) handleAuthRevoked(c *websocket.Conn, env Envelope) bool {
	kid, _ := env.Body["kid"].(string)
	rawStatement, ok := env.Body["statement"]
	if !ok || strings.TrimSpace(kid) == "" {
		return false
	}
	b, err := json.Marshal(rawStatement)
	if err != nil {
		return false
	}
	var signed signedFleetStatement
	if json.Unmarshal(b, &signed) != nil {
		return false
	}
	a.mu.Lock()
	token := a.hubToken
	currentKid := a.authKid
	a.mu.Unlock()
	var statement authRevokedStatement
	if verifyFleetStatement(token, signed, &statement) != nil ||
		statement.V != 1 || statement.Kind != "auth_revoked" || statement.Kid != kid ||
		statement.Kid != currentKid || statement.At <= 0 || statement.Reason != "token_reset" {
		return false
	}
	a.mu.Lock()
	if a.hubToken != token || a.authKid != currentKid {
		a.mu.Unlock()
		return false
	}
	a.authRevoked = true
	a.hostObservations.Stop("identity_revoked")
	a.cancelPluginTasks()
	pending := a.pending
	a.pending = nil
	if pending != nil {
		go rejectPending(pending, errors.New("fleet: identity revoked"))
	}
	a.paneSinks = nil
	sessions := a.takeRTCSessionsLocked()
	peerSessions := a.takePluginPeersLocked()
	a.clearDesktopSessionLocked()
	a.conn = "auth_failed"
	a.err = "Hub token was reset or revoked. Paste the new token to reconnect."
	a.log("error", a.err)
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	if a.ws == c {
		a.ws = nil
	}
	a.save()
	a.mu.Unlock()
	closeRTCSessions(sessions)
	cancelPluginPeers(peerSessions)
	if c != nil {
		_ = c.Close(websocket.StatusPolicyViolation, "token reset")
	}
	a.pushUI()
	return true
}

// dispatchEnvelope is shared by every data transport. Keep business message
// handling here so adding RTC cannot fork shell, pane, desktop, or plugin rules.
func (a *Agent) dispatchEnvelope(ctx context.Context, sink EnvelopeSink, env Envelope) {
	a.noteActivity()
	ctx = context.WithValue(ctx, pluginPrincipalKey{}, a.activityActor(ctx))
	a.activityRequestAs(ctx, env)
	sink = a.activitySink(sink)
	if updateGuardedEnvelope(env.Type) {
		if !a.beginWork() {
			go a.replyUpdateBusy(ctx, sink, env)
			return
		}
		defer a.finishWork()
	}
	switch env.Type {
	case "run":
		cmd, _ := env.Body["command"].(string)
		fp := envelopeFingerprint(env.Body)
		release := a.admitRun(env.Corr, fp)
		a.goWork(func() {
			defer release()
			if _, ok := env.Body["request_id"].(string); ok {
				a.handleRecoverableRun(ctx, sink, env.Corr, cmd, fp)
			} else {
				a.dispatchInput(ctx, sink, env)
			}
		})
	case "get_result":
		go a.handleResultQuery(ctx, sink, env)
	case "type":
		a.goWork(func() { a.dispatchInput(ctx, sink, env) })
	case "read_screen":
		id, _ := env.Body["pane_id"].(string)
		if id == "" {
			id, _ = env.Body["corr"].(string)
		}
		fp := envelopeFingerprint(env.Body)
		corr := env.Corr
		go a.handleScreen(ctx, sink, corr, id, fp)
	case "list_panes":
		corr := env.Corr
		go func() {
			a.mu.Lock()
			list := a.panes.List()
			a.mu.Unlock()
			_ = sink(ctx, Envelope{V: 1, Type: "panes", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"panes": list}})
		}()
	case "desktop_screenshot":
		a.goWork(func() { a.handleDesktopScreenshot(ctx, sink, env) })
	case "desktop_action", "desktop_batch":
		a.goWork(func() { a.dispatchInput(ctx, sink, env) })
	case "plugin":
		a.handlePlugin(ctx, sink, env)
	}
}

func envelopeFingerprint(body map[string]any) string {
	if body == nil {
		return ""
	}
	s, _ := body["fingerprint"].(string)
	return strings.TrimSpace(s)
}

func (a *Agent) handleRun(ctx context.Context, sink EnvelopeSink, corr, cmd, fingerprint string) {
	a.mu.Lock()
	v, msg := a.inputVerdict()
	if v == permitRefuse {
		a.log("warn", "refused: "+cmd)
		code := 126
		if strings.Contains(msg, "waiting for consent") {
			code = 1
		}
		a.mu.Unlock()
		_ = sink(ctx, resultEnv(corr, false, code, "", msg))
		return
	}
	if a.commandBlocked(cmd) {
		msg := "blocked destructive: " + cmd
		if text, ok := policy.Unfolded(cmd); ok && text != cmd {
			msg += " restored: " + clip(text, 512)
		}
		a.log("error", msg)
		a.mu.Unlock()
		_ = sink(ctx, resultEnv(corr, false, 126, "", "fleet: refused by device policy"))
		return
	}
	if v == permitAsk {
		a.pending = &Pending{Actor: actorFromContext(ctx), Kind: pendingKindRun, Corr: corr, Command: cmd, Requested: time.Now().UnixMilli(), Fingerprint: fingerprint, Sink: sink}
		a.log("warn", "waiting consent: "+cmd)
		a.mu.Unlock()
		notifyConsent(cmd)
		a.pushUI()
		return
	}
	a.mu.Unlock()
	a.spawnPane(ctx, sink, corr, cmd, fingerprint)
}

func (a *Agent) spawnPane(ctx context.Context, sink EnvelopeSink, corr, cmd, fingerprint string) {
	a.mu.Lock()
	if a.panes == nil {
		a.panes = pane.NewSupervisor()
	}
	sup := a.panes
	a.mu.Unlock()
	p, err := sup.SpawnForObserved(fingerprint, corr, cmd, hostaudit.DefaultOptions(hostaudit.OptIn(os.Getenv("FLEET_HOST_AUDIT"))), a.hostAuditSink(ctx))
	if err != nil {
		_ = sink(ctx, resultEnv(corr, false, 1, "", err.Error()))
		return
	}
	pid := p.ProcessPID()
	if session := p.AuditSession(); session != nil {
		a.mu.Lock()
		observing := a.enabled && a.permit != PermitOff && !a.authRevoked && !a.storageLocked.Load()
		if observing {
			a.hostObservations.Add(session)
		}
		a.mu.Unlock()
		if !observing {
			session.Close("authorization_changed_during_launch")
		}
	}
	a.recordCommandProcess(ctx, corr, cmd, pid, "started", nil)
	a.recordCommandCoverage(ctx, corr, pid)
	a.mu.Lock()
	if a.paneSinks == nil {
		a.paneSinks = make(map[string]EnvelopeSink)
	}
	a.paneSinks[corr] = sink
	a.log("info", "pane accepted "+p.ID())
	a.mu.Unlock()
	_ = sink(ctx, Envelope{V: 1, Type: "accepted", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"pane_id": p.ID(), "status": "running"}})
	a.goWork(func() {
		defer func() {
			a.mu.Lock()
			delete(a.paneSinks, corr)
			a.mu.Unlock()
		}()
		for {
			done, code := p.Finished()
			if done {
				a.recordCommandProcess(ctx, corr, cmd, pid, "completed", map[string]any{"exit_code": code})
				stdout, stderr := p.ResultText()
				_ = sink(ctx, resultEnv(corr, code == 0, code, stdout, stderr))
				a.mu.Lock()
				a.log("info", fmt.Sprintf("result %d: %s", code, cmd))
				a.mu.Unlock()
				return
			}
			// The job belongs to the device. Keep the completion, including its
			// durable receipt, if the reply socket disappears.
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func clip(s string, n int) string { return tray.Clip(s, n) }

func typeConsentText(keys, key string) string {
	if s := strings.TrimSpace(key); s != "" {
		return "type " + s
	}
	return "type " + clip(keys, 80)
}

func typedEnv(corr string, ok bool, errMsg string) Envelope {
	return Envelope{V: 1, Type: "typed", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"ok": ok, "error": errMsg}}
}

func (a *Agent) handleType(ctx context.Context, sink EnvelopeSink, corr, id, keys, key, fingerprint string) {
	a.mu.Lock()
	v, msg := a.inputVerdict()
	if v == permitRefuse {
		a.log("warn", "refused type")
		a.mu.Unlock()
		_ = sink(ctx, typedEnv(corr, false, msg))
		return
	}
	if v == permitAsk {
		label := typeConsentText(keys, key)
		a.pending = &Pending{
			Actor: actorFromContext(ctx),
			Kind:  pendingKindType, Corr: corr, Command: label, Requested: time.Now().UnixMilli(),
			Fingerprint: fingerprint, PaneID: id, Keys: keys, Key: key, Sink: sink,
		}
		a.log("warn", "waiting consent: "+label)
		a.mu.Unlock()
		notifyConsent(label)
		a.pushUI()
		return
	}
	a.mu.Unlock()
	a.deliverType(ctx, sink, corr, id, keys, key, fingerprint)
}

func (a *Agent) deliverType(ctx context.Context, sink EnvelopeSink, corr, id, keys, key, fingerprint string) {
	a.mu.Lock()
	sup := a.panes
	a.mu.Unlock()
	if sup == nil {
		_ = sink(ctx, typedEnv(corr, false, "no pane"))
		return
	}
	p := sup.GetFor(fingerprint, id)
	if p == nil {
		_ = sink(ctx, typedEnv(corr, false, "pane gone"))
		return
	}
	err := p.TypeInput(keys, key)
	a.recordHostInput(ctx, corr, p, err == nil)
	ok := err == nil
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_ = sink(ctx, typedEnv(corr, ok, msg))
}

func (a *Agent) handleScreen(ctx context.Context, sink EnvelopeSink, corr, id string, fingerprint string) {
	a.mu.Lock()
	sup := a.panes
	a.mu.Unlock()
	if sup == nil {
		_ = sink(ctx, Envelope{V: 1, Type: "screen", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"text": "", "running": false}})
		return
	}
	p := sup.GetFor(fingerprint, id)
	if p == nil {
		_ = sink(ctx, Envelope{V: 1, Type: "screen", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"text": "", "running": false}})
		return
	}
	text, running, code, seq, row, col := sup.PaneSnapshot(p)
	_ = sink(ctx, Envelope{V: 1, Type: "screen", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{
		"pane_id": p.ID(), "text": text, "running": running, "exit_code": code, "seq": seq,
		"cursor_row": row, "cursor_col": col,
	}})
}

func (a *Agent) coalesceLoop(ctx context.Context, c *websocket.Conn) {
	defaultSink := a.hubSink(c)
	android := osKind() == "android"
	tick := time.NewTicker(pane.ScreenInterval)
	defer tick.Stop()
	idleTicks := 0
	backedOff := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			a.mu.Lock()
			sup := a.panes
			a.mu.Unlock()
			if sup == nil {
				continue
			}
			p := sup.TakeDirty()
			if p == nil {
				if android && !backedOff {
					idleTicks++
					if idleTicks >= 8 {
						tick.Reset(5 * time.Second)
						backedOff = true
					}
				}
				continue
			}
			idleTicks = 0
			if backedOff {
				tick.Reset(pane.ScreenInterval)
				backedOff = false
			}
			text, running, code, seq, row, col := sup.PaneSnapshot(p)
			a.mu.Lock()
			sink := a.paneSinks[p.Corr()]
			a.mu.Unlock()
			if sink == nil {
				sink = defaultSink
			}
			_ = sink(ctx, Envelope{V: 1, Type: "screen", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: p.Corr(), T: time.Now().UnixMilli(), Body: map[string]any{
				"pane_id": p.ID(), "text": text, "running": running, "exit_code": code, "seq": seq,
				"cursor_row": row, "cursor_col": col,
			}})
		}
	}
}

func resultEnv(corr string, ok bool, code int, stdout, stderr string) Envelope {
	return Envelope{V: 1, Type: "result", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"ok": ok, "exit_code": code, "error": stderr, "stdout": stdout}}
}

func runCmd(command string) (string, string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := buildShellCmd(ctx, command)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		code = 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	return string(out), "", code
}

func (a *Agent) approve() {
	a.mu.Lock()
	if a.updateCommitting || a.restarting {
		a.mu.Unlock()
		return
	}
	// Transfer pending consent to active work without an idle gap.
	a.activeWork++
	defer a.finishWork()
	if a.desktopPending != nil {
		p := a.desktopPending
		a.desktopPending = nil
		if p.Kind == pendingKindDesktopInput {
			a.desktopInputGranted = true
			a.desktopInputExpires = time.Now().Add(desktopInputGrantTTL)
		} else {
			a.desktopShotGranted = true
		}
		a.log("info", "approved: "+p.Command)
		a.mu.Unlock()
		a.pushUI()
		return
	}
	p := a.pending
	a.pending = nil
	a.mu.Unlock()
	if p == nil || p.Sink == nil {
		return
	}
	ctx := context.WithValue(context.Background(), pluginPrincipalKey{}, p.Actor)
	if p.Kind == pendingKindPlugin && p.Plugin != nil {
		_ = p.Sink(context.Background(), pluginAcceptedEnv(p.Corr, "running"))
		a.goWork(func() { a.executePlugin(context.Background(), p.Sink, p.Corr, *p.Plugin) })
	} else if p.Peer != nil {
		a.goWork(func() { p.Peer.approve() })
	} else if p.Kind == pendingKindType {
		a.goWork(func() { a.deliverType(ctx, p.Sink, p.Corr, p.PaneID, p.Keys, p.Key, p.Fingerprint) })
	} else {
		a.goWork(func() { a.spawnPane(ctx, p.Sink, p.Corr, p.Command, p.Fingerprint) })
	}
	a.mu.Lock()
	a.log("info", "approved: "+p.Command)
	a.mu.Unlock()
	a.pushUI()
}

func (a *Agent) deny() {
	a.mu.Lock()
	if a.desktopPending != nil {
		p := a.desktopPending
		a.desktopPending = nil
		a.desktopDeniedOnce = true
		a.log("warn", "denied: "+p.Command)
		a.mu.Unlock()
		a.pushUI()
		return
	}
	p := a.pending
	a.pending = nil
	a.mu.Unlock()
	rejectPending(p, errors.New("fleet: denied at the machine"))
	if p == nil {
		return
	}
	a.mu.Lock()
	a.log("warn", "denied: "+p.Command)
	a.mu.Unlock()
	a.pushUI()
}

func rejectPending(p *Pending, err error) {
	if p == nil || p.Sink == nil {
		return
	}
	if p.Peer != nil {
		p.Peer.deny(err)
	} else if p.Kind == pendingKindPlugin {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.Sink(ctx, pluginResultEnv(p.Corr, nil, err))
	} else if p.Kind == pendingKindType {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.Sink(ctx, typedEnv(p.Corr, false, err.Error()))
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.Sink(ctx, resultEnv(p.Corr, false, 1, "", err.Error()))
	}
}

func listenSettings(addr string) (net.Listener, error) {
	var ln net.Listener
	var err error
	for i := 0; i < 25; i++ {
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			return ln, nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	return nil, err
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	normalizeLinkerArgs()
	initAndroidRuntime()
	args := os.Args[1:]
	if len(args) > 0 && args[0] != "--daemon" && args[0] != "daemon" {
		os.Exit(runCLI(args))
	}
	maybeDaemonize()
	maybePromoteBinary()

	dir := fleetHome()
	_ = os.MkdirAll(dir, 0o700)
	agent := &Agent{permit: PermitAsk, autoUpdate: false, conn: "offline", cfgPath: configPath(), panes: pane.NewSupervisor(), wakeCh: make(chan struct{}, 1), lastActivity: time.Now()}
	agent.load()

	mux := http.NewServeMux()
	mux.HandleFunc("/device.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(deviceJS)
	})
	agent.registerPluginPages(mux)
	agent.registerStorage(mux)
	mux.HandleFunc("/api/activity", agent.serveActivity)
	mux.HandleFunc("/api/activity/export", agent.exportActivity)
	mux.HandleFunc("/api/plugin-activity", agent.servePluginActivity)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; img-src 'self' data:; frame-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		_, _ = w.Write(uiHTML)
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/enabled", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled bool `json:"enabled"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		agent.setEnabled(body.Enabled)
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/permit", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Permit Permit `json:"permit"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		agent.setPermit(body.Permit)
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/connect", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Hub   string `json:"hub"`
			Token string `json:"token"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		agent.mu.Lock()
		agent.sleeping = false
		agent.lastActivity = time.Now()
		agent.signalWakeLocked()
		agent.wakeCheck.reset()
		if body.Token != "" && body.Token != agent.publicTokenLocked() && body.Token != "set" {
			changed := strings.TrimSpace(body.Token) != strings.TrimSpace(agent.hubToken)
			if err := agent.acceptTokenLocked(body.Token); err != nil {
				agent.mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if changed {
				agent.authRevoked = false
				agent.authKid = ""
				agent.err = ""
				if agent.conn == "auth_failed" {
					agent.conn = "offline"
				}
			}
		}
		hub := body.Hub
		if strings.TrimSpace(hub) == "" {
			hub = agent.hubInput
		}
		agent.save()
		agent.mu.Unlock()
		go func() { _ = agent.connect(hub) }()
		time.Sleep(80 * time.Millisecond)
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/wake", func(w http.ResponseWriter, r *http.Request) {
		alreadyOnline := agent.wakeFromSleep()
		writeJSON(w, map[string]any{"ok": true, "already_online": alreadyOnline})
	})
	mux.HandleFunc("/api/approve", func(w http.ResponseWriter, r *http.Request) {
		agent.approve()
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/deny", func(w http.ResponseWriter, r *http.Request) {
		agent.deny()
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true})
		go func() {
			time.Sleep(80 * time.Millisecond)
			agent.mu.Lock()
			agent.disconnectLocked("quit")
			agent.mu.Unlock()
			keepalive.Set(false)
			tray.RequestQuit()
		}()
	})
	mux.HandleFunc("/api/restart", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "mode": restartModeSpawnThenExit, "addr": settingsAddr()})
		go func() {
			time.Sleep(80 * time.Millisecond)
			if err := agent.requestRestart(); err != nil {
				agent.mu.Lock()
				agent.log("error", "restart: "+err.Error())
				agent.mu.Unlock()
				agent.pushUI()
			}
		}()
	})
	mux.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Query().Get("refresh") == "1" {
				info, err := checkUpdate()
				if err != nil {
					writeJSON(w, info)
					return
				}
				writeJSON(w, info)
				return
			}
			writeJSON(w, updateStatus())
			return
		}
		var req updateRequest
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		if err := startUpdate(agent, req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "started": true})
	})
	mux.HandleFunc("/api/autoupdate", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AutoUpdate bool `json:"autoUpdate"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		agent.setAutoUpdate(body.AutoUpdate)
		agent.mu.Lock()
		s := agent.publicSnapshot()
		agent.mu.Unlock()
		writeJSON(w, s)
	})
	mux.HandleFunc("/api/rollback", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true})
		go func() {
			time.Sleep(80 * time.Millisecond)
			if err := agent.requestRollback(); err != nil {
				agent.mu.Lock()
				agent.log("error", "rollback: "+err.Error())
				agent.mu.Unlock()
				agent.pushUI()
			}
		}()
	})

	addr := settingsAddr()
	if !isLoopbackListenAddr(addr) {
		log.Fatalf("FLEET_SETTINGS_ADDR must bind loopback (127.0.0.1 / ::1 / localhost), got %q", addr)
	}
	ln, err := listenSettings(addr)
	if err != nil {
		if isHeadlessUnixOS() {
			log.Println("already running")
			return
		}
		log.Println("already running, opening settings")
		openBrowser(settingsURL())
		time.Sleep(400 * time.Millisecond)
		return
	}
	if err := agent.initStorage(dir); err != nil {
		log.Fatalf("open device storage: %v", err)
	}
	defer func() {
		if journal := agent.journal(); journal != nil {
			journal.Close()
		}
	}()
	agent.record(activity.Event{Kind: "device", Phase: "started", Source: "core", Summary: "Fleet Agent started"})

	go settingsNet.serve(ln, roomViewHandler(secureSettingsHandler(mux)))
	if isHeadlessUnixOS() {
		log.Println("headless agent; hub from FLEET_URL + FLEET_TOKEN or", configPath())
	} else {
		log.Println("settings", settingsURL())
	}

	keepalive.StartLoop()
	keepalive.Set(agent.enabled)
	if agent.enabled {
		agent.mu.Lock()
		agent.log("info", "holding idle-sleep while enabled (screen may lock)")
		agent.mu.Unlock()
	}
	go agent.maintain()
	agent.mu.Lock()
	auto := agent.enabled && strings.TrimSpace(agent.hubInput) != ""
	hub := agent.hubInput
	first := strings.TrimSpace(agent.hubInput) == ""
	agent.mu.Unlock()
	if auto {
		go func() { _ = agent.connect(hub) }()
	}
	if !isHeadlessUnixOS() && (first || !tray.Enabled) {
		openBrowser(settingsURL())
	}
	if isHeadlessUnixOS() && first {
		log.Println("no hub set: export FLEET_URL and FLEET_TOKEN, then restart")
	}
	tray.Run(agent)
}

func notifyConsent(cmd string) {
	msg := clip(cmd, 80)
	switch runtime.GOOS {
	case "darwin":
		q := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(msg)
		_ = exec.Command("osascript", "-e",
			`display notification "`+q+`" with title "Fleet Agent" subtitle "Needs approval"`).Start()
	case "linux":
		_ = exec.Command("notify-send", "-a", "Fleet Agent", "Needs approval", msg).Start()
	}
}

func openBrowser(url string) {
	if isHeadlessUnixOS() {
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}
