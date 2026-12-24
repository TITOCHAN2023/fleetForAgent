package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultAndroidBridgeURL = "http://127.0.0.1:17980"
	bridgeHTTPTimeout       = 10 * time.Second
	// bridgeProbeTTL is how long a /v1/health feature probe is trusted.
	bridgeProbeTTL = time.Minute
	// androidShotInterval is just over AccessibilityService.takeScreenshot's
	// minimum interval (333ms on Android 12+). Faster requests fail.
	androidShotInterval = 350 * time.Millisecond
	// androidShotRetry covers Android 11, whose minimum interval is 1s.
	androidShotRetry = time.Second
	// androidCaptureShort is the short side the phone scales screenshots to
	// (as JPEG) when the bridge can report native size. Encoding a full-size
	// PNG on the phone costs hundreds of milliseconds per frame.
	androidCaptureShort = 720
)

// Bridge features, as /v1/health "features" lists them. Older FleetBridge
// builds list none and get the original full-size PNG path.
const (
	bridgeFeatScaledCapture = "scaled_capture"
	bridgeFeatIdle          = "idle"
	bridgeFeatConfirm       = "confirm"
	bridgeFeatElements      = "elements"
	bridgeFeatElementRefs   = "element_refs"
)

type androidBridgeBackend struct {
	baseURL string
	token   string
	client  *http.Client

	mu       sync.Mutex
	probedAt time.Time
	features map[string]bool
	// scale is native pixels per captured pixel of the last frame (1 when not
	// scaled). Only Capture changes it, so a tap uses the scale of the frame
	// its coordinates came from, whatever a later probe says.
	scale    float64
	lastShot time.Time
}

func newAndroidBridgeBackend() Backend {
	b := newAndroidBridge()
	if b == nil {
		return nil
	}
	return b
}

func newAndroidBridge() *androidBridgeBackend {
	rawURL := strings.TrimSpace(os.Getenv("FLEET_ANDROID_BRIDGE"))
	token := readAndroidBridgeToken()
	if rawURL == "" && token == "" {
		return nil
	}
	if rawURL == "" {
		rawURL = defaultAndroidBridgeURL
	}
	return &androidBridgeBackend{
		baseURL: strings.TrimRight(rawURL, "/"),
		token:   token,
		// Per-request deadlines come from contexts (a confirm countdown can
		// outlast bridgeHTTPTimeout). The bridge is on loopback: never proxy it.
		client: &http.Client{Transport: &http.Transport{Proxy: nil}},
		scale:  1,
	}
}

// AndroidBridgeConfigured reports whether this agent drives a phone through
// FleetBridge (FLEET_ANDROID_BRIDGE or a bridge token is set).
func AndroidBridgeConfigured() bool { return newAndroidBridge() != nil }

func readAndroidBridgeToken() string {
	if tok := strings.TrimSpace(os.Getenv("FLEET_ANDROID_BRIDGE_TOKEN")); tok != "" {
		return tok
	}
	home := strings.TrimSpace(os.Getenv("FLEET_HOME"))
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			home = filepath.Join(h, ".fleet-agent")
		}
	}
	if home == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(home, "bridge.token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (b *androidBridgeBackend) do(method, path string, payload any) ([]byte, int, error) {
	data, _, status, err := b.doTimeout(method, path, payload, bridgeHTTPTimeout)
	return data, status, err
}

func (b *androidBridgeBackend) doTimeout(method, path string, payload any, timeout time.Duration) ([]byte, http.Header, int, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, 0, err
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, body)
	if err != nil {
		return nil, nil, 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, nil, 0, desktopError{code: "bridge_offline", msg: "fleet: Android bridge unreachable: " + err.Error()}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, resp.Header, resp.StatusCode, desktopError{code: "bridge_io", msg: "fleet: Android bridge read failed: " + err.Error()}
	}
	if resp.StatusCode >= 400 {
		return data, resp.Header, resp.StatusCode, bridgeHTTPError(resp.StatusCode, data)
	}
	return data, resp.Header, resp.StatusCode, nil
}

// probe reads the bridge's features (cached for bridgeProbeTTL). An old or
// unreachable bridge reports none.
func (b *androidBridgeBackend) probe() map[string]bool {
	b.mu.Lock()
	if !b.probedAt.IsZero() && time.Since(b.probedAt) < bridgeProbeTTL {
		f := b.features
		b.mu.Unlock()
		return f
	}
	b.mu.Unlock()
	feats, _, _ := b.health()
	return feats
}

// health asks the bridge for its features and its screen size right now (the
// size swaps when the phone is rotated).
func (b *androidBridgeBackend) health() (feats map[string]bool, w, h int) {
	var health struct {
		Features []string `json:"features"`
		ScreenW  int      `json:"screen_w"`
		ScreenH  int      `json:"screen_h"`
	}
	feats = map[string]bool{}
	if data, _, err := b.do(http.MethodGet, "/v1/health", nil); err == nil && json.Unmarshal(data, &health) == nil {
		for _, f := range health.Features {
			feats[f] = true
		}
	}
	b.mu.Lock()
	b.features, b.probedAt = feats, time.Now()
	b.mu.Unlock()
	return feats, health.ScreenW, health.ScreenH
}

func (b *androidBridgeBackend) frameScale() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.scale
}

func (b *androidBridgeBackend) has(feature string) bool {
	return b.probe()[feature]
}

// toNative maps captured-image pixels to the phone's native pixels.
func (b *androidBridgeBackend) toNative(x, y int) (int, int) {
	s := b.frameScale()
	return int(float64(x)*s + 0.5), int(float64(y)*s + 0.5)
}

// fromNative maps native pixels to captured-image pixels.
func (b *androidBridgeBackend) fromNative(x, y int) (int, int) {
	s := b.frameScale()
	return int(float64(x)/s + 0.5), int(float64(y)/s + 0.5)
}

func bridgeHTTPError(status int, body []byte) error {
	var parsed struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	msg := strings.TrimSpace(parsed.Error)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	code := strings.ToLower(strings.TrimSpace(parsed.Code))
	switch {
	case status == http.StatusUnauthorized:
		return desktopError{code: "unauthorized", msg: "fleet: Android bridge token rejected: " + msg}
	case status == http.StatusForbidden:
		if code == "" {
			code = "refused"
		}
		return desktopError{code: code, msg: "fleet: Android bridge refused: " + msg}
	case status == http.StatusServiceUnavailable:
		return desktopError{code: "permission_denied", msg: "fleet: Android accessibility service unavailable: " + msg, permission: "accessibility"}
	default:
		if code == "" {
			code = "bridge_error"
		}
		return desktopError{code: code, msg: "fleet: Android bridge error: " + msg}
	}
}

func rgbaCopy(img image.Image) *image.RGBA {
	if r, ok := img.(*image.RGBA); ok && r.Rect.Min.X == 0 && r.Rect.Min.Y == 0 {
		return r
	}
	bounds := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(dst, dst.Bounds(), img, bounds.Min, draw.Src)
	return dst
}

func (b *androidBridgeBackend) Capture() (*image.RGBA, DisplayInfo, error) {
	rgba, scale, sized, err := b.captureFrame()
	if err == nil && !sized {
		// The phone was rotated between the size probe and the shot.
		rgba, scale, sized, err = b.captureFrame()
	}
	if err != nil {
		return nil, DisplayInfo{}, err
	}
	if !sized {
		return nil, DisplayInfo{}, desktopError{code: "capture_failed", msg: "fleet: the phone is rotating; take the screenshot again"}
	}
	b.mu.Lock()
	b.scale = scale
	b.mu.Unlock()
	bb := rgba.Bounds()
	return rgba, DisplayInfo{ID: "android", Width: bb.Dx(), Height: bb.Dy(), Scale: 1.0}, nil
}

// captureFrame takes one frame at the size the screen has now and reports its
// scale. sized=false: the frame does not have the orientation just probed, so
// the scale is not known.
func (b *androidBridgeBackend) captureFrame() (rgba *image.RGBA, scale float64, sized bool, err error) {
	path, scale, w, h := "/v1/screenshot", 1.0, 0, 0
	// Only a bridge that can scale needs its size read before every frame.
	if b.has(bridgeFeatScaledCapture) {
		_, w, h = b.health()
		if short := min(w, h); short > androidCaptureShort {
			maxW := int(float64(w)*androidCaptureShort/float64(short) + 0.5)
			scale = float64(w) / float64(maxW)
			path = fmt.Sprintf("/v1/screenshot?fmt=jpeg&q=88&max_w=%d", maxW)
		}
	}
	data, err := b.screenshot(path)
	if err != nil {
		return nil, 0, false, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, false, desktopError{code: "capture_failed", msg: "fleet: decode Android screenshot: " + err.Error()}
	}
	rgba = rgbaCopy(img)
	bb := rgba.Bounds()
	return rgba, scale, scale == 1 || (bb.Dx() > bb.Dy()) == (w > h), nil
}

// screenshot fetches one frame, spacing requests to the platform's minimum
// interval and retrying once if the phone still says it is too soon.
func (b *androidBridgeBackend) screenshot(path string) ([]byte, error) {
	b.mu.Lock()
	if wait := androidShotInterval - time.Since(b.lastShot); wait > 0 {
		time.Sleep(wait)
	}
	defer func() { b.lastShot = time.Now(); b.mu.Unlock() }()
	data, _, err := b.do(http.MethodGet, path, nil)
	if de, ok := err.(desktopError); ok && de.code == "rate_limited" {
		time.Sleep(androidShotRetry)
		data, _, err = b.do(http.MethodGet, path, nil)
	}
	return data, err
}

func (b *androidBridgeBackend) action(payload map[string]any) error {
	_, _, err := b.do(http.MethodPost, "/v1/action", payload)
	return err
}

func (b *androidBridgeBackend) Click(button PointerButton, count, x, y int) error {
	action := "tap"
	if button == pointerRight {
		action = "long_press"
	}
	if count < 1 {
		count = 1
	}
	nx, ny := b.toNative(x, y)
	return b.action(map[string]any{"type": action, "x": nx, "y": ny, "count": count})
}

func (b *androidBridgeBackend) Move(x, y int) error {
	// Touchscreens have no hover cursor; keep Move a benign no-op.
	return nil
}

func (b *androidBridgeBackend) Drag(x, y, x2, y2 int) error {
	nx, ny := b.toNative(x, y)
	nx2, ny2 := b.toNative(x2, y2)
	return b.action(map[string]any{"type": "swipe", "x1": nx, "y1": ny, "x2": nx2, "y2": ny2, "duration_ms": 300})
}

func (b *androidBridgeBackend) Scroll(x, y, dx, dy int) error {
	nx, ny := b.toNative(x, y)
	return b.action(map[string]any{"type": "scroll", "x": nx, "y": ny, "dx": dx, "dy": dy})
}

func (b *androidBridgeBackend) TypeText(text string) error {
	return b.action(map[string]any{"type": "type", "text": text})
}

func (b *androidBridgeBackend) Key(spec string) error {
	return b.action(map[string]any{"type": "key", "key": spec})
}

// ErrIdleUnsupported is returned by WaitIdle when the backend cannot tell.
var ErrIdleUnsupported = errors.New("idle wait unsupported")

// IdleWaiter is implemented by backends that can tell when the UI stopped
// changing without taking screenshots (Android accessibility events).
type IdleWaiter interface {
	WaitIdle(quiet, limit time.Duration) (bool, error)
}

// WaitIdle waits until the phone's UI has had no accessibility events for
// quiet, or limit passes. idle=false means it was still changing at limit.
func (b *androidBridgeBackend) WaitIdle(quiet, limit time.Duration) (bool, error) {
	if !b.has(bridgeFeatIdle) {
		return false, ErrIdleUnsupported
	}
	path := fmt.Sprintf("/v1/idle?quiet_ms=%d&timeout_ms=%d", quiet.Milliseconds(), limit.Milliseconds())
	data, _, _, err := b.doTimeout(http.MethodGet, path, nil, limit+bridgeHTTPTimeout)
	if err != nil {
		return false, err
	}
	var res struct {
		Idle bool `json:"idle"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return false, desktopError{code: "bridge_io", msg: "fleet: Android idle reply: " + err.Error()}
	}
	return res.Idle, nil
}

// ConfirmClick shows an on-screen countdown with a Cancel button at (x, y)
// and taps only if nobody cancels it (or leaves the app) within window.
func (b *androidBridgeBackend) ConfirmClick(x, y int, window time.Duration) (bool, error) {
	if !b.has(bridgeFeatConfirm) {
		return false, desktopError{code: "unsupported_action", msg: "fleet: confirm needs a newer FleetBridge app"}
	}
	nx, ny := b.toNative(x, y)
	data, _, _, err := b.doTimeout(http.MethodPost, "/v1/confirm",
		map[string]any{"x": nx, "y": ny, "duration_ms": window.Milliseconds()}, window+bridgeHTTPTimeout)
	if err != nil {
		return false, err
	}
	var res struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return false, desktopError{code: "bridge_io", msg: "fleet: Android confirm reply: " + err.Error()}
	}
	return res.Confirmed, nil
}

// ElementQuery picks one on-screen element: by Ref, as the last ui listing
// numbered it (checked again before the tap; stale_target if it changed), or
// by its text, content description or view id (substring, case-insensitive;
// exact text wins). Index is 1-based among several matches; 0 requires a
// unique match.
type ElementQuery struct {
	Ref   string `json:"ref,omitempty"`
	Text  string `json:"text,omitempty"`
	Desc  string `json:"desc,omitempty"`
	ID    string `json:"id,omitempty"`
	Index int    `json:"index,omitempty"`
}

// Empty reports a query that names no element.
func (q ElementQuery) Empty() bool { return q.Ref == "" && q.Text == "" && q.Desc == "" && q.ID == "" }

// PhoneBackend is implemented by backends that see the UI tree (Android).
type PhoneBackend interface {
	UIElements(limit int) (map[string]any, error)
	TapElement(q ElementQuery) error
	OpenApp(pkg string) error
}

// UIElements lists visible, interesting UI nodes with their centre in
// captured-image pixels (the space Click takes).
func (b *androidBridgeBackend) UIElements(limit int) (map[string]any, error) {
	if limit <= 0 {
		limit = 180
	}
	data, _, err := b.do(http.MethodGet, fmt.Sprintf("/v1/ui?limit=%d", limit), nil)
	if err != nil {
		return nil, err
	}
	var tree map[string]any
	if err := json.Unmarshal(data, &tree); err != nil {
		return nil, desktopError{code: "bridge_io", msg: "fleet: Android UI tree: " + err.Error()}
	}
	nodes, _ := tree["nodes"].([]any)
	for _, n := range nodes {
		node, ok := n.(map[string]any)
		if !ok {
			continue
		}
		node["cx"], node["cy"] = b.fromNative(AsInt(node["cx"]), AsInt(node["cy"]))
		if bounds, ok := node["bounds"].([]any); ok && len(bounds) == 4 {
			l, t := b.fromNative(AsInt(bounds[0]), AsInt(bounds[1]))
			r, btm := b.fromNative(AsInt(bounds[2]), AsInt(bounds[3]))
			node["bounds"] = []int{l, t, r, btm}
		}
	}
	return tree, nil
}

// TapElement clicks the matching element through accessibility (no
// coordinates, so it survives scrolling and layout changes).
func (b *androidBridgeBackend) TapElement(q ElementQuery) error {
	if !b.has(bridgeFeatElements) {
		return desktopError{code: "unsupported_action", msg: "fleet: tap_element needs a newer FleetBridge app"}
	}
	if q.Ref != "" {
		if !b.has(bridgeFeatElementRefs) {
			return desktopError{code: "unsupported_action", msg: "fleet: tap_element ref needs a newer FleetBridge app; match by text, desc or id"}
		}
		return b.action(map[string]any{"type": "tap_element", "ref": q.Ref})
	}
	return b.action(map[string]any{"type": "tap_element", "text": q.Text, "desc": q.Desc, "id": q.ID, "index": q.Index})
}

func (b *androidBridgeBackend) OpenApp(pkg string) error {
	return b.action(map[string]any{"type": "open_app", "package": pkg})
}
