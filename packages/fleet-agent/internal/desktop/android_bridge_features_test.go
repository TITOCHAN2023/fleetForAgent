package desktop

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeBridge is a FleetBridge with every feature: a 1440px-wide screen it
// scales to androidCaptureShort, one rate-limited screenshot, idle, confirm
// and element taps.
type fakeBridge struct {
	mu        sync.Mutex
	shots     []time.Time
	limitOnce bool
	actions   []map[string]any
	confirms  []map[string]any
	idleQuery string
}

func (f *fakeBridge) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"screen_w":1440,"screen_h":3120,"features":["scaled_capture","idle","confirm","elements","element_refs"]}`))
		case "/v1/screenshot":
			f.shots = append(f.shots, time.Now())
			if f.limitOnce {
				f.limitOnce = false
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"code":"rate_limited","error":"screenshot rate-limited"}`))
				return
			}
			if r.URL.Query().Get("fmt") != "jpeg" || r.URL.Query().Get("max_w") != "720" {
				t.Errorf("screenshot query = %q, want scaled jpeg", r.URL.RawQuery)
			}
			img := image.NewRGBA(image.Rect(0, 0, 720, 1560))
			for y := 0; y < 1560; y += 4 {
				for x := 0; x < 720; x += 4 {
					img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 90, A: 255})
				}
			}
			var buf bytes.Buffer
			_ = jpeg.Encode(&buf, img, nil)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(buf.Bytes())
		case "/v1/idle":
			f.idleQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"idle":true,"waited_ms":310}`))
		case "/v1/confirm":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.confirms = append(f.confirms, body)
			_, _ = w.Write([]byte(`{"confirmed":false,"reason":"cancelled"}`))
		case "/v1/ui":
			_, _ = w.Write([]byte(`{"package":"com.example","nodes":[{"text":"Send","cx":1000,"cy":2000,"bounds":[900,1900,1100,2100],"click":true}]}`))
		case "/v1/action":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.actions = append(f.actions, body)
			if body["ref"] == "u1.9" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"code":"stale_target","error":"element u1.9 changed (moved); call ui again"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newFakeBridge(t *testing.T) (*fakeBridge, *androidBridgeBackend) {
	f := &fakeBridge{}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	t.Setenv("FLEET_ANDROID_BRIDGE", srv.URL)
	t.Setenv("FLEET_ANDROID_BRIDGE_TOKEN", "x")
	return f, newAndroidBridge()
}

func TestAndroidScaledCaptureMapsTapsBackToNative(t *testing.T) {
	f, b := newFakeBridge(t)
	img, info, err := b.Capture()
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 720 || info.Width != 720 {
		t.Fatalf("captured %v info %+v, want the 720px scaled frame", img.Bounds(), info)
	}
	// A tap at the captured image's (360, 780) is native (720, 1560): 1440/720 = 2x.
	if err := b.Click(pointerLeft, 1, 360, 780); err != nil {
		t.Fatal(err)
	}
	got := f.actions[0]
	if got["x"] != float64(720) || got["y"] != float64(1560) {
		t.Fatalf("tap sent at %v,%v, want native 720,1560", got["x"], got["y"])
	}
}

func TestAndroidCaptureSpacesAndRetriesRateLimit(t *testing.T) {
	f, b := newFakeBridge(t)
	if _, _, err := b.Capture(); err != nil {
		t.Fatal(err)
	}
	f.limitOnce = true
	if _, _, err := b.Capture(); err != nil {
		t.Fatalf("a rate-limited shot should be retried: %v", err)
	}
	if len(f.shots) != 3 {
		t.Fatalf("shots=%d, want 3 (ok, limited, retry)", len(f.shots))
	}
	if gap := f.shots[1].Sub(f.shots[0]); gap < androidShotInterval-10*time.Millisecond {
		t.Fatalf("second shot after %v, want >= %v", gap, androidShotInterval)
	}
}

func TestAndroidIdleConfirmAndElements(t *testing.T) {
	f, b := newFakeBridge(t)
	// Coordinates belong to a frame: take one first, as the agent does.
	if _, _, err := b.Capture(); err != nil {
		t.Fatal(err)
	}
	idle, err := b.WaitIdle(300*time.Millisecond, 2*time.Second)
	if err != nil || !idle || f.idleQuery != "quiet_ms=300&timeout_ms=2000" {
		t.Fatalf("idle=%v err=%v query=%q", idle, err, f.idleQuery)
	}
	confirmed, err := b.ConfirmClick(100, 200, 1500*time.Millisecond)
	if err != nil || confirmed {
		t.Fatalf("confirmed=%v err=%v, want a cancelled confirm", confirmed, err)
	}
	if c := f.confirms[0]; c["x"] != float64(200) || c["y"] != float64(400) || c["duration_ms"] != float64(1500) {
		t.Fatalf("confirm body %v, want native 200,400 for 1500ms", c)
	}
	tree, err := b.UIElements(0)
	if err != nil {
		t.Fatal(err)
	}
	node := tree["nodes"].([]any)[0].(map[string]any)
	if node["cx"] != 500 || node["cy"] != 1000 {
		t.Fatalf("element centre %v,%v, want captured-image 500,1000", node["cx"], node["cy"])
	}
	if err := b.TapElement(ElementQuery{Text: "Send"}); err != nil {
		t.Fatal(err)
	}
	if a := f.actions[0]; a["type"] != "tap_element" || a["text"] != "Send" {
		t.Fatalf("tap_element body %v", a)
	}
}

func TestOldBridgeWithoutFeaturesKeepsPNGPathAndRefusesNewVerbs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound) // no /v1/health features at all
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FLEET_ANDROID_BRIDGE", srv.URL)
	b := newAndroidBridge()
	if _, err := b.WaitIdle(time.Millisecond, time.Millisecond); err != ErrIdleUnsupported {
		t.Fatalf("WaitIdle err=%v, want ErrIdleUnsupported", err)
	}
	if _, err := b.ConfirmClick(1, 1, time.Second); err == nil {
		t.Fatal("confirm on an old bridge should be refused")
	}
	if x, y := b.toNative(10, 20); x != 10 || y != 20 {
		t.Fatalf("old bridge must not scale taps: %d,%d", x, y)
	}
}

func TestAndroidTapElementByRef(t *testing.T) {
	f, b := newFakeBridge(t)
	if err := b.TapElement(ElementQuery{Ref: "u1.2", Text: "ignored"}); err != nil {
		t.Fatal(err)
	}
	if a := f.actions[0]; a["ref"] != "u1.2" || a["text"] != nil {
		t.Fatalf("ref tap body %v, want only the ref", a)
	}
	err := b.TapElement(ElementQuery{Ref: "u1.9"})
	if got := MapErr(err)["code"]; got != "stale_target" {
		t.Fatalf("stale ref: code=%v err=%v", got, err)
	}
}

func TestAndroidRefNeedsElementRefsFeature(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"features":["elements"]}`))
			return
		}
		t.Errorf("unexpected %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FLEET_ANDROID_BRIDGE", srv.URL)
	err := newAndroidBridge().TapElement(ElementQuery{Ref: "u1.1"})
	if got := MapErr(err)["code"]; got != "unsupported_action" {
		t.Fatalf("ref on an old bridge: code=%v", got)
	}
}

// The phone is turned between two screenshots, within bridgeProbeTTL: the
// second frame and the taps on it must use the new size.
func TestAndroidRotationUpdatesScale(t *testing.T) {
	var mu sync.Mutex
	w0, h0 := 1080, 2400
	turnBeforeShot := false
	var tap map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"screen_w": w0, "screen_h": h0, "features": []string{"scaled_capture"}})
		case "/v1/screenshot":
			if turnBeforeShot {
				turnBeforeShot = false
				w0, h0 = h0, w0
			}
			maxW, _ := strconv.Atoi(r.URL.Query().Get("max_w"))
			iw, ih := w0, h0
			if maxW > 0 && maxW < w0 {
				iw, ih = maxW, h0*maxW/w0
			}
			_ = jpeg.Encode(w, image.NewRGBA(image.Rect(0, 0, iw, ih)), nil)
		case "/v1/action":
			_ = json.NewDecoder(r.Body).Decode(&tap)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FLEET_ANDROID_BRIDGE", srv.URL)
	t.Setenv("FLEET_ANDROID_BRIDGE_TOKEN", "x")
	b := newAndroidBridge()

	check := func(when string, wantW, wantH int) {
		t.Helper()
		_, info, err := b.Capture()
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if info.Width != wantW || info.Height != wantH {
			t.Fatalf("%s: frame %dx%d, want %dx%d", when, info.Width, info.Height, wantW, wantH)
		}
		if err := b.Click(pointerLeft, 1, info.Width/2, info.Height/2); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if tap["x"] != float64(w0/2) || tap["y"] != float64(h0/2) {
			t.Fatalf("%s: centre tap sent at %v,%v on a %dx%d screen", when, tap["x"], tap["y"], w0, h0)
		}
	}
	check("portrait", 720, 1600)
	mu.Lock()
	w0, h0 = h0, w0
	mu.Unlock()
	check("landscape", 1600, 720)
	mu.Lock()
	turnBeforeShot = true
	mu.Unlock()
	check("turned between probe and shot", 720, 1600)
}

func TestAndroidConfirmWithoutOverlayIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			_, _ = w.Write([]byte(`{"features":["confirm"]}`))
			return
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"code":"confirm_unavailable","error":"could not show the confirm countdown"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FLEET_ANDROID_BRIDGE", srv.URL)
	t.Setenv("FLEET_ANDROID_BRIDGE_TOKEN", "x")
	ok, err := newAndroidBridge().ConfirmClick(1, 1, time.Second)
	if de, is := err.(desktopError); ok || !is || de.code != "confirm_unavailable" {
		t.Fatalf("confirmed=%v err=%v, want confirm_unavailable", ok, err)
	}
}
