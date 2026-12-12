package desktop

import (
	"bytes"
	"encoding/json"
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
	"time"
)

const (
	defaultAndroidBridgeURL = "http://127.0.0.1:17980"
	bridgeHTTPTimeout       = 10 * time.Second
)

type androidBridgeBackend struct {
	baseURL string
	token   string
	client  *http.Client
}

func newAndroidBridgeBackend() Backend {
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
		client: &http.Client{
			Timeout:   bridgeHTTPTimeout,
			Transport: &http.Transport{Proxy: nil},
		},
	}
}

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
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, b.baseURL+path, body)
	if err != nil {
		return nil, 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, 0, desktopError{code: "bridge_offline", msg: "fleet: Android bridge unreachable: " + err.Error()}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, resp.StatusCode, desktopError{code: "bridge_io", msg: "fleet: Android bridge read failed: " + err.Error()}
	}
	if resp.StatusCode >= 400 {
		return data, resp.StatusCode, bridgeHTTPError(resp.StatusCode, data)
	}
	return data, resp.StatusCode, nil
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
	data, _, err := b.do(http.MethodGet, "/v1/screenshot", nil)
	if err != nil {
		return nil, DisplayInfo{}, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, DisplayInfo{}, desktopError{code: "capture_failed", msg: "fleet: decode Android screenshot: " + err.Error()}
	}
	rgba := rgbaCopy(img)
	bb := rgba.Bounds()
	return rgba, DisplayInfo{ID: "android", Width: bb.Dx(), Height: bb.Dy(), Scale: 1.0}, nil
}

func (b *androidBridgeBackend) Click(button PointerButton, count, x, y int) error {
	action := "tap"
	if button == pointerRight {
		action = "long_press"
	}
	if count < 1 {
		count = 1
	}
	_, _, err := b.do(http.MethodPost, "/v1/action", map[string]any{
		"type":  action,
		"x":     x,
		"y":     y,
		"count": count,
	})
	return err
}

func (b *androidBridgeBackend) Move(x, y int) error {
	// Touchscreens have no hover cursor; keep Move a benign no-op.
	return nil
}

func (b *androidBridgeBackend) Drag(x, y, x2, y2 int) error {
	_, _, err := b.do(http.MethodPost, "/v1/action", map[string]any{
		"type":        "swipe",
		"x1":          x,
		"y1":          y,
		"x2":          x2,
		"y2":          y2,
		"duration_ms": 300,
	})
	return err
}

func (b *androidBridgeBackend) Scroll(x, y, dx, dy int) error {
	_, _, err := b.do(http.MethodPost, "/v1/action", map[string]any{
		"type": "scroll",
		"x":    x,
		"y":    y,
		"dx":   dx,
		"dy":   dy,
	})
	return err
}

func (b *androidBridgeBackend) TypeText(text string) error {
	_, _, err := b.do(http.MethodPost, "/v1/action", map[string]any{
		"type": "type",
		"text": text,
	})
	return err
}

func (b *androidBridgeBackend) Key(spec string) error {
	_, _, err := b.do(http.MethodPost, "/v1/action", map[string]any{
		"type": "key",
		"key":  spec,
	})
	return err
}
