package desktop

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAndroidBridgeBackendEndToEnd(t *testing.T) {
	var actions []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthorized","error":"bad token"}`))
			return
		}
		switch r.URL.Path {
		case "/v1/screenshot":
			img := image.NewRGBA(image.Rect(0, 0, 120, 240))
			for y := 0; y < 240; y++ {
				for x := 0; x < 120; x++ {
					img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 90, A: 255})
				}
			}
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				t.Fatal(err)
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(buf.Bytes())
		case "/v1/action":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["key"] == "blocked" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"paused","error":"bridge is paused"}`))
				return
			}
			actions = append(actions, body)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("FLEET_ANDROID_BRIDGE", srv.URL)
	t.Setenv("FLEET_ANDROID_BRIDGE_TOKEN", "test-secret")

	b := NewOSBackend()
	if _, ok := b.(*androidBridgeBackend); !ok {
		t.Fatalf("expected androidBridgeBackend, got %T", b)
	}

	img, info, err := b.Capture()
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if info.ID != "android" || info.Width != 120 || info.Height != 240 || img.Bounds().Dx() != 120 {
		t.Fatalf("unexpected capture info=%+v bounds=%v", info, img.Bounds())
	}

	if err := b.Move(10, 20); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if err := b.Click(pointerLeft, 1, 540, 1200); err != nil {
		t.Fatalf("Click: %v", err)
	}
	if err := b.Click(pointerRight, 1, 540, 1200); err != nil {
		t.Fatalf("RightClick->long_press: %v", err)
	}
	if err := b.Drag(100, 1500, 100, 500); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	if err := b.Scroll(500, 1000, 0, -300); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	if err := b.TypeText("你好 Pixel"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if err := b.Key("home"); err != nil {
		t.Fatalf("Key: %v", err)
	}

	if len(actions) != 6 {
		t.Fatalf("got %d actions, want 6: %+v", len(actions), actions)
	}
	if actions[0]["type"] != "tap" || actions[1]["type"] != "long_press" || actions[2]["type"] != "swipe" ||
		actions[3]["type"] != "scroll" || actions[4]["text"] != "你好 Pixel" || actions[5]["key"] != "home" {
		t.Fatalf("unexpected action sequence: %+v", actions)
	}

	err = b.Key("blocked")
	if err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("expected paused 403 error, got %v", err)
	}
}
