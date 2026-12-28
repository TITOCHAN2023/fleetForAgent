package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"strings"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/desktop"
	"github.com/TITOCHAN2023/fleetForAgent/internal/hostaudit"
)

const (
	pendingKindDesktopShot  = "desktop_shot"
	pendingKindDesktopInput = "desktop_input"
	desktopTypeMax          = 4 * 1024
	desktopWaitMaxMs        = 5000 // mirrored in fleet-worker/src/presence.mjs
)

func clampWaitMsDesktop(ms int) int {
	if ms < 0 {
		return 0
	}
	if ms > desktopWaitMaxMs {
		return desktopWaitMaxMs
	}
	return ms
}

func pruneTimes(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	cut := now.Add(-window)
	n := 0
	for _, t := range ts {
		if !t.Before(cut) {
			ts[n] = t
			n++
		}
	}
	return ts[:n]
}

func rateLimited(ts *[]time.Time, now time.Time, max int, window time.Duration) bool {
	*ts = pruneTimes(*ts, now, window)
	if len(*ts) >= max {
		return true
	}
	*ts = append(*ts, now)
	return false
}

type desktopKind int

const (
	desktopKindShot desktopKind = iota
	desktopKindInput
)

// desktopInputGrantTTL is how long one mouse/keyboard approval stays valid.
const desktopInputGrantTTL = 10 * time.Minute

func (a *Agent) desktopIO() desktop.Backend {
	if a.backend != nil {
		return a.backend
	}
	if a.osBackend == nil {
		a.osBackend = desktop.NewOSBackend()
	}
	return a.osBackend
}

func (a *Agent) desktopVerdict(kind desktopKind) (permitVerdict, string) {
	if a.storageLocked.Load() {
		return permitRefuse, "fleet: encrypted storage is locked"
	}
	if !a.enabled || a.permit == PermitOff {
		return permitRefuse, "fleet: permit=off — 本机不允许桌面控制"
	}
	if a.permit == PermitAllow {
		return permitProceed, ""
	}
	if a.desktopDeniedOnce {
		a.desktopDeniedOnce = false
		return permitRefuse, "fleet: denied at the machine"
	}
	granted := a.desktopShotGranted
	if kind == desktopKindInput {
		if a.desktopInputGranted && !a.desktopInputExpires.IsZero() && time.Now().After(a.desktopInputExpires) {
			a.desktopInputGranted = false
			a.desktopInputExpires = time.Time{}
		}
		granted = a.desktopInputGranted
	}
	if granted {
		return permitProceed, ""
	}
	if a.desktopPending != nil {
		return permitRefuse, "fleet: another desktop request is waiting for consent"
	}
	return permitAsk, ""
}

func (a *Agent) sendDesktop(ctx context.Context, sink EnvelopeSink, corr string, body map[string]any) {
	_ = sink(ctx, Envelope{
		V: 1, Type: "desktop", ID: fmt.Sprintf("%d", time.Now().UnixNano()),
		Corr: corr, T: time.Now().UnixMilli(), Body: body,
	})
}

func (a *Agent) handleDesktopScreenshot(ctx context.Context, sink EnvelopeSink, env Envelope) {
	a.sendDesktop(ctx, sink, env.Corr, a.desktopScreenshotBody(env.Corr, env.Body))
}

func (a *Agent) handleDesktopBatch(ctx context.Context, sink EnvelopeSink, env Envelope) {
	result := a.desktopBatchBody(env.Body, func(step map[string]any, delivered bool) {
		a.auditDesktopInput(ctx, env.Corr, step, delivered)
	})
	a.sendDesktop(ctx, sink, env.Corr, result)
}

func (a *Agent) handleDesktopAction(ctx context.Context, sink EnvelopeSink, env Envelope) {
	result := a.desktopActionBody(env.Body)
	a.auditDesktopInput(ctx, env.Corr, env.Body, inputDelivered(result))
	a.sendDesktop(ctx, sink, env.Corr, result)
}

// vetoed reports a confirm a person cancelled at the machine.
func vetoed(res map[string]any) bool {
	confirmed, isConfirm := res["confirmed"].(bool)
	return isConfirm && !confirmed
}

// inputDelivered is whether a step's input actually reached the machine: a
// vetoed confirm returns ok but clicked nothing.
func inputDelivered(res map[string]any) bool {
	ok, _ := res["ok"].(bool)
	return ok && !vetoed(res)
}

// auditDesktopInput records one input step in the host audit log. A wait sends
// no input, so it is not recorded.
func (a *Agent) auditDesktopInput(ctx context.Context, corr string, step map[string]any, delivered bool) {
	action := strings.ToLower(strings.TrimSpace(desktop.AsString(step["action"])))
	if action == "wait" {
		return
	}
	emit := a.hostAuditSink(ctx)
	emit(hostaudit.Event{Kind: "input_delivery", Phase: "observed", Corr: corr, Operation: action, Evidence: "desktop_backend_return", Details: map[string]any{"delivered": delivered, "subsequent_effect_causality": false, "target_context_available": false}})
	emit(hostaudit.Event{Kind: "target_context", Phase: "observed", Corr: corr, Evidence: "requested_frame_context", Details: map[string]any{"frame_id": desktop.AsString(step["frame_id"]), "process_target_verified": false, "subsequent_effect_causality": false}})
	emit(hostaudit.Event{Kind: "coverage", Phase: "gap", Corr: corr, Evidence: "backend_health", Reason: "desktop_causality_unavailable"})
}

func (a *Agent) desktopScreenshotBody(corr string, body map[string]any) map[string]any {
	a.mu.Lock()
	v, msg := a.desktopVerdict(desktopKindShot)
	switch v {
	case permitRefuse:
		code := "permit_off"
		if strings.Contains(msg, "denied") {
			code = "denied"
		} else if strings.Contains(msg, "waiting") {
			code = "busy"
		}
		a.mu.Unlock()
		return desktop.Fail(code, msg)
	case permitAsk:
		a.desktopPending = &Pending{
			Corr: corr, Kind: pendingKindDesktopShot, Command: "desktop screenshot (primary display)",
			Requested: time.Now().UnixMilli(),
		}
		a.mu.Unlock()
		notifyConsent("desktop screenshot (primary display)")
		a.pushUI()
		return desktop.Consent()
	}
	if rateLimited(&a.shotTimes, time.Now(), 2, time.Second) {
		a.mu.Unlock()
		return desktop.Fail("rate_limited", "fleet: screenshot rate limited")
	}
	be := a.desktopIO()
	maxW := desktop.AsInt(body["max_width"])
	maxH := desktop.AsInt(body["max_height"])
	a.mu.Unlock()

	capStart := time.Now()
	img, info, err := be.Capture()
	if err != nil {
		return desktop.MapErr(err)
	}
	captureMs := time.Since(capStart).Milliseconds()
	out := a.frameBodyFromCapture(corr, img, info, maxW, maxH)
	if desktop.DevMode() {
		out["capture_ms"] = captureMs
	}
	return out
}

// frameBodyFromCapture turns one capture into a screenshot result and makes it
// the frame later coordinates refer to.
func (a *Agent) frameBodyFromCapture(corr string, img *image.RGBA, info desktop.DisplayInfo, maxW, maxH int) map[string]any {
	if img == nil {
		return desktop.Fail("capture_failed", "fleet: empty capture")
	}
	if desktop.BlankFrame(img) {
		return desktop.Fail("capture_failed", "fleet: blank capture (fullscreen or protected window)")
	}
	sig := desktop.Signature(img)
	encStart := time.Now()
	_, fr, err := desktop.NormalizeDesktop(img, info.ID, info.Scale, maxW, maxH)
	if err != nil {
		return desktop.Fail("capture_failed", "fleet: "+err.Error())
	}
	encodeMs := time.Since(encStart).Milliseconds()
	fr.ID = corr
	if fr.ID == "" {
		fr.ID = fmt.Sprintf("f%d", time.Now().UnixNano())
	}

	a.mu.Lock()
	a.lastSig = &sig
	unchanged := a.lastDigest != "" && a.lastDigest == fr.Digest && a.lastFrame != nil
	if unchanged {
		fr.ID = a.lastFrame.ID
	} else {
		cp := fr
		a.lastFrame = &cp
		a.lastDigest = fr.Digest
	}
	a.log("info", fmt.Sprintf("desktop screenshot %dx%d jpeg %dKB ok", fr.ViewportW, fr.ViewportH, fr.Bytes/1024))
	out := desktop.FrameBody(fr, unchanged)
	out["captured_at"] = time.Now().UnixMilli()
	if !unchanged {
		out["image_b64"] = base64.StdEncoding.EncodeToString(fr.JPEG)
	}
	if desktop.DevMode() {
		out["encode_ms"] = encodeMs
	}
	a.mu.Unlock()
	return out
}

const (
	// desktopBatchMax caps how many actions one batch runs. Mirrored in the
	// desktop_batch description (fleet-tool/operator.mjs DESKTOP_BATCH_MAX).
	desktopBatchMax = 40
	// desktopBatchDeadline bounds the steps of one batch. With the final
	// settle (<= desktopSettleMax), one slow last step (Linux typing can take
	// 6s) and transport it stays under the hub's
	// DESKTOP_BATCH_WAIT_MAX_MS (90s), so the reply arrives before the hub
	// gives up on it.
	desktopBatchDeadline = 65 * time.Second
)

// desktopBatchBody runs a sequence of actions locally and returns one
// screenshot (or the first failing step). This is the main latency win: the
// model spends one turn on many steps instead of one turn per step.
//
// body.actions: array of action objects, each like desktop_action (action,
// x, y, text, key, motion, ...), plus optional per-step "until" (none|change|
// stable; default none) and "settle_ms" to pause/watch between steps. A
// top-level motion/frame_id applies to steps that omit their own.
//
// Every step is validated before the first one runs. On a stop the result
// carries batch_failed_at (index of the step that stopped the batch),
// batch_ran (steps whose input was sent; resume from that index only after
// a fresh screenshot), batch_total and batch_failed_phase (action, watch,
// deadline, or vetoed).
//
// onStep, if set, is told about every step that was attempted.
func (a *Agent) desktopBatchBody(body map[string]any, onStep func(step map[string]any, delivered bool)) map[string]any {
	raw, ok := body["actions"].([]any)
	if !ok || len(raw) == 0 {
		return desktop.Fail("bad_request", "fleet: actions required (non-empty array)")
	}
	if len(raw) > desktopBatchMax {
		return desktop.Fail("bad_request", fmt.Sprintf("fleet: too many actions (%d > %d)", len(raw), desktopBatchMax))
	}
	steps := make([]map[string]any, 0, len(raw))
	for i, it := range raw {
		m, ok := it.(map[string]any)
		if !ok {
			return batchStop(desktop.Fail("bad_request", fmt.Sprintf("fleet: actions[%d] not an object", i)), "validate", i, 0, len(raw))
		}
		if msg := validateBatchStep(m); msg != "" {
			return batchStop(desktop.Fail("bad_request", fmt.Sprintf("fleet: actions[%d]: %s", i, msg)), "validate", i, 0, len(raw))
		}
		steps = append(steps, m)
	}
	defMotion := desktop.AsString(body["motion"])
	defFrame := desktop.AsString(body["frame_id"])
	a.mu.Lock()
	be := a.desktopIO()
	a.mu.Unlock()

	total := len(steps)
	stop := func(res map[string]any, phase string, at, ran int) map[string]any {
		a.attachPostActionShot(res, body)
		return batchStop(res, phase, at, ran, total)
	}
	start := time.Now()
	deadline := start.Add(desktopBatchDeadline)
	for i, m := range steps {
		if !time.Now().Before(deadline) {
			return stop(desktop.Fail("batch_deadline", fmt.Sprintf("fleet: batch ran out of time after %d steps; take a screenshot and send the rest as a new batch", i)), "deadline", i, i)
		}
		if m["motion"] == nil && defMotion != "" {
			m["motion"] = defMotion
		}
		if m["frame_id"] == nil && defFrame != "" && i == 0 {
			m["frame_id"] = defFrame // only the first step is tied to the model's frame
		}

		mode, limit := batchStepWatch(m)
		limit = min(limit, time.Until(deadline))
		// "change" and "settle" compare against the screen just before this
		// step, not the frame the model saw: earlier steps may have changed it.
		var base *desktop.Sig
		if mode == "change" || mode == "settle" {
			_, _, sig, err := captureWithSig(be)
			if err != nil {
				return stop(desktop.MapErr(err), "watch", i, i)
			}
			base = &sig
		}

		// The whole batch is one action against the rate limit.
		res := a.desktopStepBody(m, i == 0)
		if onStep != nil {
			onStep(m, inputDelivered(res))
		}
		if ok, _ := res["ok"].(bool); !ok {
			return stop(res, "action", i, i)
		}
		if vetoed(res) {
			// A person said no: never carry on past a veto.
			res["ok"] = false
			res["error"] = "fleet: vetoed at the machine; the remaining steps were not run. Do not retry automatically; ask the user"
			return stop(res, "vetoed", i, i)
		}
		if mode == "" || limit <= 0 {
			continue
		}
		if _, err := watchScreen(be, mode, limit, base); err != nil {
			return stop(desktop.MapErr(err), "watch", i, i+1)
		}
	}
	out := desktop.OK()
	out["batch_ran"], out["batch_total"] = total, total
	out["action_ms"] = time.Since(start).Milliseconds()
	a.attachPostActionShot(out, body)
	return out
}

// batchStop marks res as a batch that stopped at step at (phase validate,
// action, watch, deadline or vetoed) after ran steps sent input.
func batchStop(res map[string]any, phase string, at, ran, total int) map[string]any {
	res["batch_failed_at"] = at
	res["batch_ran"] = ran
	res["batch_total"] = total
	res["batch_failed_phase"] = phase
	return res
}

// desktopActionSpec is the shape of one input action: whether it points at
// the last frame, and which coordinates it needs.
type desktopActionSpec struct {
	frame  bool
	coords []string
}

var (
	xy   = []string{"x", "y"}
	xyxy = []string{"x", "y", "x2", "y2"}
	// desktopActions lists every input action runDesktopAction executes,
	// plus confirm and wait, which desktopStepBody handles itself.
	desktopActions = map[string]desktopActionSpec{
		"left_click": {true, xy}, "right_click": {true, xy}, "double_click": {true, xy},
		"middle_click": {true, xy}, "mouse_move": {true, xy}, "scroll": {true, xy},
		"confirm": {true, xy}, "left_click_drag": {true, xyxy},
		"type": {}, "key": {}, "wait": {},
		// Android only (desktop.PhoneBackend).
		"ui": {}, "tap_element": {}, "open_app": {},
	}
)

// validateBatchStep says why a step could never run ("" if it can), so a
// typo in step 5 does not abort the batch after steps 0-4 changed the screen.
func validateBatchStep(m map[string]any) string {
	action := strings.ToLower(strings.TrimSpace(desktop.AsString(m["action"])))
	spec, known := desktopActions[action]
	switch {
	case action == "":
		return "action required"
	case !known:
		return "unsupported action " + action + " (screenshot is not a batch step)"
	case action == "type" && desktop.AsString(m["text"]) == "":
		return "type needs text"
	case action == "type" && len(desktop.AsString(m["text"])) > desktopTypeMax:
		return "text longer than 4KiB"
	case action == "key" && strings.TrimSpace(desktop.AsString(m["key"])) == "" && m["keys"] == nil:
		return "key needs key or keys"
	case action == "tap_element" && elementQuery(m).Empty():
		return "tap_element needs ref (from ui), text, desc or id"
	case action == "open_app" && strings.TrimSpace(desktop.AsString(m["package"])) == "":
		return "open_app needs package"
	}
	for _, k := range spec.coords {
		if _, err := desktop.RequiredInt(m, k); err != nil {
			return action + " needs " + k
		}
	}
	switch strings.ToLower(strings.TrimSpace(desktop.AsString(m["until"]))) {
	case "", "none", "change", "stable":
	default:
		return "until must be none, change or stable"
	}
	if mo := desktop.AsString(m["motion"]); mo != "" && desktop.NormalizeMotion(mo) == "" {
		return "motion must be fast, instant or human"
	}
	return ""
}

// batchStepWatch says how a batch step waits for the screen after it ran:
// settle_ms > 0 watches up to that long (mode from until, else "settle");
// until alone watches up to desktopSettleMax. "" means no watch.
func batchStepWatch(step map[string]any) (string, time.Duration) {
	until := strings.ToLower(strings.TrimSpace(desktop.AsString(step["until"])))
	if until != "change" && until != "stable" {
		until = ""
	}
	if ms, has := desktop.IntFrom(step["settle_ms"]); has && ms > 0 {
		limit := time.Duration(ms) * time.Millisecond
		if limit > desktopSettleMax {
			limit = desktopSettleMax
		}
		if until == "" {
			return "settle", limit
		}
		return until, limit
	}
	if until != "" {
		return until, desktopSettleMax
	}
	return "", 0
}

// desktopActionBody runs one action and, if asked, attaches the screen it
// left behind (a wait looks right away: it already waited).
func (a *Agent) desktopActionBody(body map[string]any) map[string]any {
	out := a.desktopStepBody(body, true)
	if ok, _ := out["ok"].(bool); ok && desktop.AsBool(body["return_screenshot"]) {
		shotBody := body
		if strings.EqualFold(strings.TrimSpace(desktop.AsString(body["action"])), "wait") {
			shotBody = map[string]any{"settle_ms": 0, "max_width": body["max_width"], "max_height": body["max_height"]}
		}
		a.attachPostActionShot(out, shotBody)
	}
	return out
}

// desktopStepBody runs one action, without a screenshot. countRate=false
// skips the per-second action limit (later steps of a batch, which counted
// once as a whole).
func (a *Agent) desktopStepBody(body map[string]any, countRate bool) map[string]any {
	action := strings.ToLower(strings.TrimSpace(desktop.AsString(body["action"])))
	if action == "" {
		return desktop.Fail("bad_request", "fleet: action required")
	}
	if action == "screenshot" {
		return desktop.Fail("unsupported_action", "fleet: screenshot goes through desktop_screenshot")
	}
	if action == "wait" {
		ms := clampWaitMsDesktop(desktop.AsInt(body["duration_ms"]))
		if ms > 0 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
		return desktop.OK()
	}
	if action == "ui" {
		return a.desktopUIBody(body)
	}
	spec, known := desktopActions[action]
	if !known {
		return desktop.Fail("unsupported_action", "fleet: unsupported action "+action)
	}

	a.mu.Lock()
	v, msg := a.desktopVerdict(desktopKindInput)
	switch v {
	case permitRefuse:
		code := "permit_off"
		if strings.Contains(msg, "denied") {
			code = "denied"
		} else if strings.Contains(msg, "waiting") {
			code = "busy"
		}
		a.mu.Unlock()
		return desktop.Fail(code, msg)
	case permitAsk:
		a.desktopPending = &Pending{
			Corr: "", Kind: pendingKindDesktopInput, Command: "desktop mouse/keyboard",
			Requested: time.Now().UnixMilli(),
		}
		a.mu.Unlock()
		notifyConsent("desktop mouse/keyboard")
		a.pushUI()
		return desktop.Consent()
	}
	if countRate && rateLimited(&a.actTimes, time.Now(), 20, time.Second) {
		a.mu.Unlock()
		return desktop.Fail("rate_limited", "fleet: action rate limited")
	}
	frame := a.lastFrame
	be := a.desktopIO()
	a.mu.Unlock()

	if spec.frame {
		if frame == nil {
			return desktop.Fail("no_frame", "fleet: screenshot first")
		}
		if fid := desktop.AsString(body["frame_id"]); fid != "" && fid != frame.ID {
			return desktop.Fail("stale_frame", "fleet: stale frame_id")
		}
	}

	motion := desktop.AsString(body["motion"])
	if action == "confirm" {
		return desktop.WithMotion(motion, func() map[string]any { return a.desktopConfirmBody(be, frame, body) })
	}
	start := time.Now()
	err := desktop.WithMotion(motion, func() error { return a.runDesktopAction(be, frame, action, body) })
	if err != nil {
		return desktop.MapErr(err)
	}
	a.mu.Lock()
	a.log("info", "desktop action "+action)
	a.mu.Unlock()
	out := desktop.OK()
	out["action_ms"] = time.Since(start).Milliseconds()
	return out
}

// confirmBackend is implemented by the OS backend. It is optional so test and
// non-desktop backends need not provide the veto-countdown click.
type confirmBackend interface {
	ConfirmClick(x, y int, window time.Duration) (bool, error)
}

// desktopConfirmBody runs the model-initiated confirm countdown: move to the
// target, hold a veto window, and click only if no human intervenes. A veto is
// a normal outcome (ok=true, confirmed=false, status="vetoed"), not an error.
func (a *Agent) desktopConfirmBody(be desktop.Backend, frame *desktop.DesktopFrame, body map[string]any) map[string]any {
	cb, ok := be.(confirmBackend)
	if !ok {
		return desktop.Fail("unsupported_action", "fleet: confirm not supported on this backend")
	}
	x, err := desktop.RequiredInt(body, "x")
	if err != nil {
		return desktop.MapErr(err)
	}
	y, err := desktop.RequiredInt(body, "y")
	if err != nil {
		return desktop.MapErr(err)
	}
	nx, ny, err := desktop.MapViewportToNative(*frame, x, y)
	if err != nil {
		return desktop.MapErr(err)
	}
	ms := desktop.ClampConfirmMs(desktop.AsInt(body["duration_ms"]))
	start := time.Now()
	confirmed, err := cb.ConfirmClick(nx, ny, time.Duration(ms)*time.Millisecond)
	if err != nil {
		return desktop.MapErr(err)
	}
	a.mu.Lock()
	a.log("info", fmt.Sprintf("desktop confirm at %d,%d window=%dms confirmed=%v", x, y, ms, confirmed))
	a.mu.Unlock()
	out := desktop.OK()
	out["confirmed"] = confirmed
	out["countdown_ms"] = ms
	out["action_ms"] = time.Since(start).Milliseconds()
	// false: FLEET_TAKEOVER is off, so nobody could have vetoed this.
	out["veto_available"] = desktop.TakeoverEnabled()
	if !confirmed {
		out["status"] = "vetoed"
		out["code"] = "vetoed_by_user"
	}
	return out
}

// Post-action settle: instead of a fixed sleep, watch the screen. Return as
// soon as it changed (versus the frame the model last saw) and then held
// still, or after watchQuietNoChange with no change at all, or at settle_ms.
//
// desktopSettleDefault/Max are mirrored in fleet-worker/src/presence.mjs
// (desktopWaitBudgetMs): change both together.
const (
	desktopSettleDefault = 1500 * time.Millisecond
	desktopSettleMax     = 10 * time.Second
	watchPoll            = 40 * time.Millisecond
	watchQuietNoChange   = 400 * time.Millisecond
)

type watchResult struct {
	img     *image.RGBA
	info    desktop.DisplayInfo
	changed bool
	stable  bool
	box     [4]float64
	waited  time.Duration
	frames  int
}

// captureWithSig grabs one frame and its tile signature. A nil image is an
// error: some backends return one without an error.
func captureWithSig(be desktop.Backend) (*image.RGBA, desktop.DisplayInfo, desktop.Sig, error) {
	img, info, err := be.Capture()
	if err != nil {
		return nil, info, desktop.Sig{}, err
	}
	if img == nil {
		return nil, info, desktop.Sig{}, desktop.Err("capture_failed", "fleet: empty capture")
	}
	return img, info, desktop.Signature(img), nil
}

// lastSigCopy is the signature of the frame the model last saw, or nil.
func (a *Agent) lastSigCopy() *desktop.Sig {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastSig == nil {
		return nil
	}
	cp := *a.lastSig
	return &cp
}

// watchScreen polls captures. mode "settle": changed-then-stable or quiet;
// "change": first change; "stable": two consecutive near-identical captures.
// "changed" is measured against base (nil: never changed).
func watchScreen(be desktop.Backend, mode string, limit time.Duration, base *desktop.Sig) (watchResult, error) {
	if iw, ok := be.(desktop.IdleWaiter); ok && mode != "change" {
		res, err := watchIdle(iw, be, limit, base)
		if !errors.Is(err, desktop.ErrIdleUnsupported) {
			return res, err
		}
	}
	start := time.Now()
	var res watchResult
	var prev *desktop.Sig
	for {
		img, info, sig, err := captureWithSig(be)
		if err != nil {
			return res, err
		}
		res.img, res.info, res.frames = img, info, res.frames+1
		res.waited = time.Since(start)
		if base != nil {
			if d := desktop.Diff(*base, sig); d.Significant() {
				res.changed, res.box = true, d.Box
			}
		}
		if prev != nil {
			res.stable = !desktop.Diff(*prev, sig).Significant()
		}
		switch mode {
		case "change":
			if res.changed {
				return res, nil
			}
		case "stable":
			if res.stable {
				return res, nil
			}
		default: // settle
			if res.stable && (res.changed || res.waited >= watchQuietNoChange) {
				return res, nil
			}
		}
		if res.waited >= limit {
			return res, nil
		}
		prev = &sig
		time.Sleep(watchPoll)
	}
}

// watchIdleQuiet is how long the UI must go without accessibility events to
// count as settled.
const watchIdleQuiet = 300 * time.Millisecond

// watchIdle waits for the UI to go quiet by its own signal (no screenshot
// polling: Android limits screenshots to about three a second), then takes
// one capture.
func watchIdle(iw desktop.IdleWaiter, be desktop.Backend, limit time.Duration, base *desktop.Sig) (watchResult, error) {
	start := time.Now()
	idle, err := iw.WaitIdle(watchIdleQuiet, limit)
	if err != nil {
		return watchResult{}, err
	}
	img, info, sig, err := captureWithSig(be)
	if err != nil {
		return watchResult{}, err
	}
	res := watchResult{img: img, info: info, stable: idle, frames: 1, waited: time.Since(start)}
	if base != nil {
		if d := desktop.Diff(*base, sig); d.Significant() {
			res.changed, res.box = true, d.Box
		}
	}
	return res, nil
}

// attachPostActionShot adds a fresh screenshot to a successful action result
// so the model sees the outcome without a second tool call (and model turn).
func (a *Agent) attachPostActionShot(out map[string]any, body map[string]any) {
	settle := desktopSettleDefault
	if v, ok := desktop.IntFrom(body["settle_ms"]); ok && v >= 0 {
		settle = time.Duration(v) * time.Millisecond
	}
	if settle > desktopSettleMax {
		settle = desktopSettleMax
	}
	a.mu.Lock()
	v, _ := a.desktopVerdict(desktopKindShot)
	be := a.desktopIO()
	a.mu.Unlock()
	if v != permitProceed {
		// ask/off: go through the normal screenshot path (prompts or refuses).
		shot := a.desktopScreenshotBody("", body)
		mergeShot(out, shot)
		return
	}
	res, err := watchScreen(be, "settle", settle, a.lastSigCopy())
	if err != nil {
		out["screenshot_error"] = err.Error()
		return
	}
	shot := a.frameBodyFromCapture("", res.img, res.info, desktop.AsInt(body["max_width"]), desktop.AsInt(body["max_height"]))
	mergeShot(out, shot)
	out["settled_ms"] = res.waited.Milliseconds()
	out["screen_changed"] = res.changed
	out["screen_stable"] = res.stable
	if res.changed {
		out["changed_box"] = res.box
	}
	if desktop.DevMode() {
		out["settle_frames"] = res.frames
	}
}

func mergeShot(out, shot map[string]any) {
	if ok, _ := shot["ok"].(bool); !ok {
		out["screenshot_error"] = shot["error"]
		out["screenshot_code"] = shot["code"]
		return
	}
	for k, v := range shot {
		switch k {
		case "ok", "status", "code", "error":
			continue
		}
		out[k] = v
	}
}

func (a *Agent) runDesktopAction(be desktop.Backend, frame *desktop.DesktopFrame, action string, body map[string]any) error {
	mapXY := func(xKey, yKey string) (int, int, error) {
		x, err := desktop.RequiredInt(body, xKey)
		if err != nil {
			return 0, 0, err
		}
		y, err := desktop.RequiredInt(body, yKey)
		if err != nil {
			return 0, 0, err
		}
		return desktop.MapViewportToNative(*frame, x, y)
	}
	switch action {
	case "left_click":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		return be.Click(desktop.ButtonLeft, 1, x, y)
	case "right_click":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		return be.Click(desktop.ButtonRight, 1, x, y)
	case "middle_click":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		return be.Click(desktop.ButtonMiddle, 1, x, y)
	case "double_click":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		return be.Click(desktop.ButtonLeft, 2, x, y)
	case "mouse_move":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		return be.Move(x, y)
	case "left_click_drag":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		x2, y2, err := mapXY("x2", "y2")
		if err != nil {
			return err
		}
		return be.Drag(x, y, x2, y2)
	case "scroll":
		x, y, err := mapXY("x", "y")
		if err != nil {
			return err
		}
		return be.Scroll(x, y, desktop.AsInt(body["scroll_x"]), desktop.AsInt(body["scroll_y"]))
	case "type":
		text := desktop.AsString(body["text"])
		if text == "" {
			return desktop.Err("bad_request", "fleet: text required")
		}
		if len(text) > desktopTypeMax {
			return desktop.Err("bad_request", "fleet: text longer than 4KiB")
		}
		return be.TypeText(text)
	case "key":
		spec := strings.TrimSpace(desktop.AsString(body["key"]))
		if spec == "" {
			if keys, ok := body["keys"].([]any); ok {
				parts := make([]string, 0, len(keys))
				for _, k := range keys {
					parts = append(parts, desktop.AsString(k))
				}
				spec = strings.Join(parts, "+")
			} else {
				spec = desktop.AsString(body["keys"])
			}
		}
		if spec == "" {
			return desktop.Err("bad_request", "fleet: key required")
		}
		return be.Key(spec)
	case "tap_element", "open_app":
		pb, ok := be.(desktop.PhoneBackend)
		if !ok {
			return desktop.Err("unsupported_action", "fleet: "+action+" works only on Android (FleetBridge)")
		}
		if action == "open_app" {
			return pb.OpenApp(strings.TrimSpace(desktop.AsString(body["package"])))
		}
		return pb.TapElement(elementQuery(body))
	default:
		return desktop.Err("unsupported_action", "fleet: unsupported action "+action)
	}
}

func elementQuery(body map[string]any) desktop.ElementQuery {
	return desktop.ElementQuery{
		Ref:   strings.TrimSpace(desktop.AsString(body["ref"])),
		Text:  strings.TrimSpace(desktop.AsString(body["text"])),
		Desc:  strings.TrimSpace(desktop.AsString(body["desc"])),
		ID:    strings.TrimSpace(desktop.AsString(body["id"])),
		Index: desktop.AsInt(body["index"]),
	}
}

// desktopUIBody lists the phone's on-screen elements. When the model has a
// frame, each element also gets x,y in that frame's pixels so it can click
// it; tap_element needs no coordinates at all.
func (a *Agent) desktopUIBody(body map[string]any) map[string]any {
	a.mu.Lock()
	v, msg := a.desktopVerdict(desktopKindShot)
	frame := a.lastFrame
	be := a.desktopIO()
	a.mu.Unlock()
	if v != permitProceed {
		if v == permitAsk {
			// Same consent as a screenshot: the UI tree shows the screen.
			return a.desktopScreenshotBody("", body)
		}
		return desktop.Fail("permit_off", msg)
	}
	pb, ok := be.(desktop.PhoneBackend)
	if !ok {
		return desktop.Fail("unsupported_action", "fleet: ui works only on Android (FleetBridge)")
	}
	tree, err := pb.UIElements(desktop.AsInt(body["limit"]))
	if err != nil {
		return desktop.MapErr(err)
	}
	nodes, _ := tree["nodes"].([]any)
	for _, n := range nodes {
		node, ok := n.(map[string]any)
		if !ok || frame == nil {
			continue
		}
		if x, y, ok := desktop.MapNativeToViewport(*frame, desktop.AsInt(node["cx"]), desktop.AsInt(node["cy"])); ok {
			node["x"], node["y"] = x, y
		}
	}
	out := desktop.OK()
	out["package"] = tree["package"]
	out["elements"] = nodes
	if frame != nil {
		out["frame_id"] = frame.ID
	} else {
		out["note"] = "no screenshot yet: x,y are omitted; use tap_element, or take a screenshot first"
	}
	return out
}
