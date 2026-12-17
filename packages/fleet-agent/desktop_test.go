package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/desktop"
)

type fakeDesk struct {
	img        *image.RGBA
	info       desktop.DisplayInfo
	captureErr error
	shots      int
	clicks     [][]int
	moves      [][]int
	drags      [][]int
	scrolls    [][]int
	typed      []string
	keys       []string
}

func (f *fakeDesk) Capture() (*image.RGBA, desktop.DisplayInfo, error) {
	f.shots++
	if f.captureErr != nil {
		return nil, desktop.DisplayInfo{}, f.captureErr
	}
	if f.img == nil {
		f.img = solid(640, 360, color.RGBA{R: 40, G: 80, B: 120, A: 255})
		f.info = desktop.DisplayInfo{ID: "primary", Width: 640, Height: 360, Scale: 1}
	}
	return f.img, f.info, nil
}
func (f *fakeDesk) Click(button desktop.PointerButton, count, x, y int) error {
	f.clicks = append(f.clicks, []int{int(button), count, x, y})
	return nil
}
func (f *fakeDesk) Move(x, y int) error {
	f.moves = append(f.moves, []int{x, y})
	return nil
}
func (f *fakeDesk) Drag(x, y, x2, y2 int) error {
	f.drags = append(f.drags, []int{x, y, x2, y2})
	return nil
}
func (f *fakeDesk) Scroll(x, y, dx, dy int) error {
	f.scrolls = append(f.scrolls, []int{x, y, dx, dy})
	return nil
}
func (f *fakeDesk) TypeText(text string) error { f.typed = append(f.typed, text); return nil }
func (f *fakeDesk) Key(spec string) error      { f.keys = append(f.keys, spec); return nil }

func TestDesktopPermitOffDoesNotCapture(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitOff, backend: f}
	body := a.desktopScreenshotBody("c1", nil)
	if body["ok"] != false || body["code"] != "permit_off" {
		t.Fatalf("%+v", body)
	}
	if f.shots != 0 {
		t.Fatal("captured while permit=off")
	}
	if _, ok := body["image_b64"]; ok {
		t.Fatal("image on error")
	}
}

func TestDesktopAskConsentHasNoImage(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAsk, backend: f}
	body := a.desktopScreenshotBody("c1", nil)
	if body["ok"] != false || body["code"] != "consent" || body["status"] != "consent" {
		t.Fatalf("%+v", body)
	}
	if f.shots != 0 {
		t.Fatal("captured before consent")
	}
	if _, ok := body["image_b64"]; ok {
		t.Fatal("image on consent")
	}
	if a.desktopPending == nil || a.desktopPending.Kind != pendingKindDesktopShot {
		t.Fatal("expected shot pending")
	}
	a.approve()
	if !a.desktopShotGranted || a.desktopPending != nil {
		t.Fatal("approve should grant shot")
	}
	body = a.desktopScreenshotBody("c2", map[string]any{"max_width": 1280, "max_height": 1280})
	if body["ok"] != true {
		t.Fatalf("after grant %+v", body)
	}
	if f.shots != 1 {
		t.Fatalf("shots %d", f.shots)
	}
}

func TestDesktopAllowScreenshotBudgetAndMapping(t *testing.T) {
	src := solid(3840, 2160, color.RGBA{R: 30, G: 90, B: 150, A: 255})
	f := &fakeDesk{img: src, info: desktop.DisplayInfo{ID: "primary", Width: 3840, Height: 2160, Scale: 1}}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	body := a.desktopScreenshotBody("shot-1", map[string]any{"max_width": 1280, "max_height": 1280})
	if body["ok"] != true {
		t.Fatalf("%+v", body)
	}
	if body["width"].(int) != 1280 || body["height"].(int) != 720 {
		t.Fatalf("viewport %v %v", body["width"], body["height"])
	}
	b64, _ := body["image_b64"].(string)
	if b64 == "" {
		t.Fatal("missing jpeg")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 120*1024 {
		t.Fatalf("jpeg %d", len(raw))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != body["width"].(int) || cfg.Height != body["height"].(int) {
		t.Fatalf("jpeg %dx%d vs viewport", cfg.Width, cfg.Height)
	}
	click := a.desktopActionBody(map[string]any{"action": "left_click", "x": 1279, "y": 719})
	if click["ok"] != true {
		t.Fatalf("click %+v", click)
	}
	if len(f.clicks) != 1 || f.clicks[0][2] < 3830 {
		t.Fatalf("mapped click %+v", f.clicks)
	}
}

func TestDesktopClickRequiresFrame(t *testing.T) {
	a := &Agent{enabled: true, permit: PermitAllow, backend: &fakeDesk{}}
	body := a.desktopActionBody(map[string]any{"action": "left_click", "x": 1, "y": 1})
	if body["code"] != "no_frame" {
		t.Fatalf("%+v", body)
	}
}

func TestDesktopPointerRequiresCoordinates(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{
		enabled: true, permit: PermitAllow, backend: f,
		lastFrame: &desktop.DesktopFrame{ID: "f", ViewportW: 100, ViewportH: 100, DisplayW: 100, DisplayH: 100, ScaleX: 1, ScaleY: 1},
	}
	if body := a.desktopActionBody(map[string]any{"action": "left_click"}); body["code"] != "bad_request" {
		t.Fatalf("missing x/y %+v", body)
	}
	if body := a.desktopActionBody(map[string]any{"action": "left_click", "x": 4}); body["code"] != "bad_request" {
		t.Fatalf("missing y %+v", body)
	}
	if body := a.desktopActionBody(map[string]any{"action": "left_click_drag", "x": 0, "y": 0, "x2": 9}); body["code"] != "bad_request" {
		t.Fatalf("missing y2 %+v", body)
	}
	if len(f.clicks) != 0 || len(f.drags) != 0 {
		t.Fatalf("hid fired without coords clicks=%v drags=%v", f.clicks, f.drags)
	}
	origin := a.desktopActionBody(map[string]any{"action": "left_click", "x": 0, "y": 0})
	if origin["ok"] != true {
		t.Fatalf("explicit 0,0 %+v", origin)
	}
	if len(f.clicks) != 1 || f.clicks[0][2] != 0 || f.clicks[0][3] != 0 {
		t.Fatalf("origin click %+v", f.clicks)
	}
}

func TestDesktopWaitClampsWithoutFrame(t *testing.T) {
	if clampWaitMsDesktop(-3) != 0 || clampWaitMsDesktop(9000) != 5000 || clampWaitMsDesktop(12) != 12 {
		t.Fatal("clamp")
	}
	a := &Agent{enabled: true, permit: PermitOff, backend: &fakeDesk{}}
	body := a.desktopActionBody(map[string]any{"action": "wait", "duration_ms": 0})
	if body["ok"] != true {
		t.Fatalf("wait should not need permit/frame %+v", body)
	}
}

func TestDesktopAskInputSeparateFromShot(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAsk, backend: f, desktopShotGranted: true, lastFrame: &desktop.DesktopFrame{ID: "f", ViewportW: 10, ViewportH: 10, DisplayW: 10, DisplayH: 10}}
	body := a.desktopActionBody(map[string]any{"action": "left_click", "x": 1, "y": 1})
	if body["code"] != "consent" {
		t.Fatalf("shot grant must not imply input %+v", body)
	}
	if f.clicks != nil {
		t.Fatal("clicked without input grant")
	}
}

func TestDesktopDenyThenDenied(t *testing.T) {
	a := &Agent{enabled: true, permit: PermitAsk, backend: &fakeDesk{}}
	_ = a.desktopScreenshotBody("c", nil)
	a.deny()
	body := a.desktopScreenshotBody("c2", nil)
	if body["code"] != "denied" {
		t.Fatalf("%+v", body)
	}
	body = a.desktopScreenshotBody("c3", nil)
	if body["code"] != "consent" {
		t.Fatalf("after denied once, back to consent %+v", body)
	}
}

func TestDesktopBusy(t *testing.T) {
	a := &Agent{enabled: true, permit: PermitAsk, backend: &fakeDesk{}}
	_ = a.desktopScreenshotBody("c1", nil)
	body := a.desktopScreenshotBody("c2", nil)
	if body["code"] != "busy" {
		t.Fatalf("%+v", body)
	}
}

func TestDesktopLogsOmitImage(t *testing.T) {
	f := &fakeDesk{img: solid(800, 600, color.RGBA{R: 10, G: 20, B: 30, A: 255}), info: desktop.DisplayInfo{ID: "primary", Width: 800, Height: 600, Scale: 1}}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	_ = a.desktopScreenshotBody("c", nil)
	for _, l := range a.logs {
		if strings.Contains(l.Msg, "image_b64") || strings.Contains(l.Msg, "/9j/") {
			t.Fatalf("log leaked image: %s", l.Msg)
		}
	}
}

func TestDesktopDragAndTypeAndKey(t *testing.T) {
	f := &fakeDesk{}
	fr := &desktop.DesktopFrame{ID: "f", ViewportW: 100, ViewportH: 100, DisplayW: 200, DisplayH: 200}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f, lastFrame: fr}
	if body := a.desktopActionBody(map[string]any{"action": "left_click_drag", "x": 0, "y": 0, "x2": 99, "y2": 99}); body["ok"] != true {
		t.Fatalf("drag %+v", body)
	}
	if len(f.drags) != 1 {
		t.Fatalf("drags %+v", f.drags)
	}
	if body := a.desktopActionBody(map[string]any{"action": "type", "text": "hi"}); body["ok"] != true {
		t.Fatalf("type %+v", body)
	}
	if body := a.desktopActionBody(map[string]any{"action": "key", "key": "ctrl+c"}); body["ok"] != true {
		t.Fatalf("key %+v", body)
	}
	if len(f.typed) != 1 || f.keys[0] != "ctrl+c" {
		t.Fatalf("typed=%v keys=%v", f.typed, f.keys)
	}
}

func TestAskGrantsDieWithSocketClose(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAsk, backend: f, desktopShotGranted: true, desktopInputGranted: true, lastFrame: &desktop.DesktopFrame{ID: "f", ViewportW: 10, ViewportH: 10, DisplayW: 10, DisplayH: 10}}
	a.clearDesktopSessionLocked()
	body := a.desktopScreenshotBody("n", nil)
	if body["code"] != "consent" {
		t.Fatalf("shot after WS drop %+v", body)
	}
	a.desktopPending = nil
	body = a.desktopActionBody(map[string]any{"action": "left_click", "x": 1, "y": 1})
	if body["code"] != "consent" && body["code"] != "no_frame" {
		t.Fatalf("input after WS drop %+v", body)
	}
}

func TestAgentCapsAdvertiseComputerUse(t *testing.T) {
	caps := agentCaps()
	if desktop.Supported() && !containsStr(caps, "computer_use") {
		t.Fatalf("%v", caps)
	}
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func solid(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func TestInputGrantExpires(t *testing.T) {
	a := &Agent{enabled: true, permit: PermitAsk, desktopInputGranted: true, desktopInputExpires: time.Now().Add(-time.Second)}
	if v, _ := a.desktopVerdict(desktopKindInput); v != permitAsk {
		t.Fatalf("expired input grant verdict = %v, want ask", v)
	}
	if a.desktopInputGranted {
		t.Fatal("expired grant not cleared")
	}
	a.desktopInputGranted = true
	a.desktopInputExpires = time.Now().Add(time.Minute)
	if v, _ := a.desktopVerdict(desktopKindInput); v != permitProceed {
		t.Fatalf("live input grant verdict = %v, want proceed", v)
	}
}

func TestApproveDesktopInputSetsExpiry(t *testing.T) {
	a := &Agent{enabled: true, permit: PermitAsk, desktopPending: &Pending{Kind: pendingKindDesktopInput, Command: "desktop input"}}
	a.approve()
	if !a.desktopInputGranted || a.desktopInputExpires.IsZero() || time.Until(a.desktopInputExpires) > desktopInputGrantTTL {
		t.Fatalf("granted=%v expires=%v", a.desktopInputGranted, a.desktopInputExpires)
	}
}

func TestDesktopBatchRunsAllAndReturnsOneShot(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	// seed a frame the batch's coordinates refer to
	a.desktopScreenshotBody("f0", map[string]any{})
	res := a.desktopBatchBody(map[string]any{
		"frame_id": "f0",
		"motion":   "instant",
		"actions": []any{
			map[string]any{"action": "left_click", "x": 10, "y": 10},
			map[string]any{"action": "type", "text": "hi"},
			map[string]any{"action": "key", "key": "Return"},
		},
	}, nil)
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("batch failed: %v", res)
	}
	if res["batch_ran"] != 3 {
		t.Fatalf("batch_ran=%v want 3", res["batch_ran"])
	}
	if len(f.clicks) != 1 || len(f.typed) != 1 || len(f.keys) != 1 {
		t.Fatalf("not all actions ran: clicks=%v typed=%v keys=%v", f.clicks, f.typed, f.keys)
	}
	if _, ok := res["frame_id"]; !ok {
		t.Fatalf("batch result missing post-action screenshot: %v", res)
	}
}

func TestDesktopBatchStopsAtStaleFrame(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	res := a.desktopBatchBody(map[string]any{
		"frame_id": "wrong",
		"actions":  []any{map[string]any{"action": "left_click", "x": 1, "y": 1}},
	}, nil)
	if res["code"] != "stale_frame" {
		t.Fatalf("code=%v want stale_frame", res["code"])
	}
	if len(f.clicks) != 0 {
		t.Fatalf("stale batch should not click, got %v", f.clicks)
	}
}

func TestWatchSignatureDetectsChange(t *testing.T) {
	a := solid(640, 360, color.RGBA{R: 10, G: 10, B: 10, A: 255})
	sa := desktop.Signature(a)
	if d := desktop.Diff(sa, sa); d.Changed != 0 {
		t.Fatalf("identical frames differ: %d", d.Changed)
	}
	b := solid(640, 360, color.RGBA{R: 200, G: 200, B: 200, A: 255})
	if d := desktop.Diff(sa, desktop.Signature(b)); d.Changed < 100 {
		t.Fatalf("full repaint only changed %d tiles", d.Changed)
	}
}

func TestDesktopBatchCountsOnceAgainstRateLimit(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	steps := make([]any, 30)
	for i := range steps {
		steps[i] = map[string]any{"action": "key", "key": "Tab"}
	}
	attempted := 0
	res := a.desktopBatchBody(map[string]any{"motion": "instant", "settle_ms": 0, "actions": steps}, func(map[string]any, bool) { attempted++ })
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("batch failed: %v", res)
	}
	if len(f.keys) != 30 || attempted != 30 {
		t.Fatalf("keys=%d attempted=%d, want 30 each", len(f.keys), attempted)
	}
}

// typeRepaints changes the screen on every TypeText; other input leaves it alone.
type typeRepaints struct{ fakeDesk }

func (f *typeRepaints) TypeText(text string) error {
	f.img = solid(640, 360, color.RGBA{R: uint8(len(f.typed) * 50), G: 200, B: 10, A: 255})
	return f.fakeDesk.TypeText(text)
}

func TestDesktopBatchUntilChangeComparesAgainstPreviousStep(t *testing.T) {
	f := &typeRepaints{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	start := time.Now()
	res := a.desktopBatchBody(map[string]any{"motion": "instant", "settle_ms": 0, "actions": []any{
		map[string]any{"action": "type", "text": "url"},
		// Return does not repaint: the watch must wait out settle_ms instead
		// of seeing the typed text as the change.
		map[string]any{"action": "key", "key": "Return", "until": "change", "settle_ms": 300},
	}}, nil)
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("batch failed: %v", res)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("until:change returned after %v: compared against the stale frame", waited)
	}
}

type nilCapture struct{ fakeDesk }

func (f *nilCapture) Capture() (*image.RGBA, desktop.DisplayInfo, error) {
	return nil, desktop.DisplayInfo{}, nil
}

func TestWatchScreenNilCaptureIsAnError(t *testing.T) {
	if _, err := watchScreen(&nilCapture{}, "settle", 100*time.Millisecond, nil); err == nil {
		t.Fatal("nil capture should be an error, not a panic or success")
	}
}

func TestDesktopBatchWatchFailureReportsProgress(t *testing.T) {
	f := &fakeDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	res := a.desktopBatchBody(map[string]any{"motion": "instant", "actions": []any{
		map[string]any{"action": "key", "key": "a"},
		map[string]any{"action": "key", "key": "b", "until": "stable"},
	}}, func(step map[string]any, _ bool) {
		if step["key"] == "b" {
			f.captureErr = desktop.Err("capture_failed", "fleet: gone")
		}
	})
	if ok, _ := res["ok"].(bool); ok {
		t.Fatalf("want failure, got %v", res)
	}
	if res["batch_failed_at"] != 1 || res["batch_ran"] != 2 || res["batch_total"] != 2 {
		t.Fatalf("progress fields wrong: %v", res)
	}
}

// vetoDesk is a backend whose confirm countdown is always cancelled by a person.
type vetoDesk struct{ fakeDesk }

func (f *vetoDesk) ConfirmClick(x, y int, window time.Duration) (bool, error) { return false, nil }

func TestDesktopBatchStopsAtVetoedConfirm(t *testing.T) {
	f := &vetoDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	var delivered []bool
	res := a.desktopBatchBody(map[string]any{"motion": "instant", "settle_ms": 0, "actions": []any{
		map[string]any{"action": "confirm", "x": 10, "y": 10},
		map[string]any{"action": "key", "key": "Return"},
	}}, func(_ map[string]any, d bool) { delivered = append(delivered, d) })
	if ok, _ := res["ok"].(bool); ok || res["status"] != "vetoed" || res["batch_failed_phase"] != "vetoed" {
		t.Fatalf("veto should stop the batch: %v", res)
	}
	if res["batch_ran"] != 0 || len(f.keys) != 0 {
		t.Fatalf("ran past a veto: batch_ran=%v keys=%v", res["batch_ran"], f.keys)
	}
	if len(delivered) != 1 || delivered[0] {
		t.Fatalf("vetoed confirm must be audited as not delivered: %v", delivered)
	}
}

func TestDesktopBatchRejectsBadStepBeforeRunning(t *testing.T) {
	for name, bad := range map[string]map[string]any{
		"unknown action": {"action": "screenshot"},
		"missing x":      {"action": "left_click", "y": 1},
		"until typo":     {"action": "key", "key": "a", "until": "changed"},
		"motion typo":    {"action": "key", "key": "a", "motion": "quick"},
		"empty type":     {"action": "type"},
	} {
		f := &fakeDesk{}
		a := &Agent{enabled: true, permit: PermitAllow, backend: f}
		a.desktopScreenshotBody("f0", map[string]any{})
		res := a.desktopBatchBody(map[string]any{"actions": []any{
			map[string]any{"action": "key", "key": "Tab"},
			bad,
		}}, nil)
		if res["code"] != "bad_request" || res["batch_failed_at"] != 1 || res["batch_ran"] != 0 {
			t.Errorf("%s: %v", name, res)
		}
		if len(f.keys) != 0 {
			t.Errorf("%s: step 0 ran before validation: %v", name, f.keys)
		}
	}
}

// phoneDesk is a backend with the Android extras: idle waits and the UI tree.
type phoneDesk struct {
	fakeDesk
	idleCalls int
	tapped    []desktop.ElementQuery
	opened    []string
}

func (f *phoneDesk) WaitIdle(quiet, limit time.Duration) (bool, error) {
	f.idleCalls++
	return true, nil
}
func (f *phoneDesk) UIElements(limit int) (map[string]any, error) {
	return map[string]any{"package": "com.example", "nodes": []any{
		map[string]any{"text": "Send", "cx": 320, "cy": 180, "click": true},
	}}, nil
}
func (f *phoneDesk) TapElement(q desktop.ElementQuery) error {
	f.tapped = append(f.tapped, q)
	return nil
}
func (f *phoneDesk) OpenApp(pkg string) error { f.opened = append(f.opened, pkg); return nil }

func TestPhoneSettleUsesIdleNotScreenshotPolling(t *testing.T) {
	f := &phoneDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	before := f.shots
	res := a.desktopActionBody(map[string]any{"action": "left_click", "x": 5, "y": 5, "return_screenshot": true})
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("click failed: %v", res)
	}
	if f.idleCalls != 1 || f.shots-before != 1 {
		t.Fatalf("idle calls=%d captures=%d, want one idle wait and one capture", f.idleCalls, f.shots-before)
	}
}

func TestPhoneUIAndElementActions(t *testing.T) {
	f := &phoneDesk{}
	a := &Agent{enabled: true, permit: PermitAllow, backend: f}
	a.desktopScreenshotBody("f0", map[string]any{})
	ui := a.desktopActionBody(map[string]any{"action": "ui"})
	el := ui["elements"].([]any)[0].(map[string]any)
	if el["x"] == nil || ui["frame_id"] == nil {
		t.Fatalf("ui should give frame coordinates: %v", ui)
	}
	res := a.desktopBatchBody(map[string]any{"settle_ms": 0, "actions": []any{
		map[string]any{"action": "open_app", "package": "com.example"},
		map[string]any{"action": "tap_element", "text": "Send"},
		map[string]any{"action": "tap_element", "ref": " u4.2 "},
	}}, nil)
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("batch failed: %v", res)
	}
	if len(f.opened) != 1 || len(f.tapped) != 2 || f.tapped[0].Text != "Send" || f.tapped[1].Ref != "u4.2" {
		t.Fatalf("opened=%v tapped=%v", f.opened, f.tapped)
	}
	bad := a.desktopBatchBody(map[string]any{"actions": []any{map[string]any{"action": "tap_element"}}}, nil)
	if bad["code"] != "bad_request" {
		t.Fatalf("tap_element without a query should be rejected: %v", bad)
	}
	desk := &Agent{enabled: true, permit: PermitAllow, backend: &fakeDesk{}}
	desk.desktopScreenshotBody("f0", map[string]any{})
	if r := desk.desktopActionBody(map[string]any{"action": "open_app", "package": "x"}); r["code"] != "unsupported_action" {
		t.Fatalf("open_app on a desktop should be unsupported: %v", r)
	}
}
