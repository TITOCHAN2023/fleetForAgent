package desktop

import "time"

// Model-initiated confirm countdown (inspired by Skydive's `confirm MS X,Y`).
//
// For a sensitive action the model can ask for a visible veto window instead of
// clicking outright: the agent moves the cursor to the target, holds for a
// countdown, and clicks only if no human intervenes. If a person moves the
// cursor during the window the click is cancelled (not an error) and the human
// takeover quiet period starts, exactly as with any other takeover. This gives
// a human at the machine a guaranteed, framed chance to stop a risky click.

// ConfirmDefaultMs/ConfirmMaxMs are mirrored in fleet-worker/src/presence.mjs
// (desktopWaitBudgetMs): change both together.
const (
	confirmPoll      = takeoverPollEvery
	ConfirmDefaultMs = 1500
	ConfirmMaxMs     = 15000
	confirmLandGrace = 60 * time.Millisecond
)

// ClampConfirmMs keeps the countdown within a sane range.
func ClampConfirmMs(ms int) int {
	if ms <= 0 {
		return ConfirmDefaultMs
	}
	if ms > ConfirmMaxMs {
		return ConfirmMaxMs
	}
	return ms
}

// confirmVeto waits window, polling dev. It returns vetoed=true with the human
// position if the cursor leaves `at` during the countdown, else false at the end.
func confirmVeto(dev pointerDevice, at vec2, window time.Duration) (bool, vec2) {
	deadline := time.Now().Add(window)
	for {
		if !takeoverDisabled() {
			if p, away, ok := cursorAwayFrom(dev, at); ok && away {
				return true, p
			}
		}
		if !time.Now().Before(deadline) {
			return false, vec2{}
		}
		time.Sleep(confirmPoll)
	}
}

// pointerConfirmAt moves to (x,y), runs the veto countdown, and clicks if the
// window elapsed untouched. Returns confirmed=false (no error) when vetoed.
func pointerConfirmAt(x, y int, window time.Duration) (bool, error) {
	dev, overlay := nativePointer()
	if err := takeoverGate(dev); err != nil {
		return false, err
	}
	from := resolvePointerStart(dev)
	to := vec2{float64(x), float64(y)}
	if err := playPointerOn(dev, overlay, planMoveScript(from, to, nativeMotionBounds())); err != nil {
		return false, err
	}
	// Let our own move settle before we start reading the cursor for a human.
	time.Sleep(confirmLandGrace)
	if vetoed, who := confirmVeto(dev, to, window); vetoed {
		markHuman(who)
		return false, nil
	}
	if err := playPointerOn(dev, overlay, planClickScript(to, to, nativeMotionBounds(), pointerLeft, 1)); err != nil {
		return false, err
	}
	return true, nil
}
