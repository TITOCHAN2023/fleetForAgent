package desktop

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Human takeover: a person at the machine always outranks the model.
//
// Detection is cursor-based so it works on every OS without input hooks:
// the agent remembers where it last put the pointer; if the OS cursor is
// somewhere else, a human moved it. Checked before every input action and at
// settle points inside a pointer script (before each button press and every
// takeoverPollEvery of motion). On detection the script aborts, held buttons
// are released (playPointerOn's defer), and every input action is refused
// with interrupted_by_user until the cursor has been still for the quiet
// period. Keyboard-only human input is not detected yet.

const (
	takeoverTolerancePx = 4.0
	takeoverPollEvery   = 50 * time.Millisecond
	// Injected input can land a few ms after we send it (xdotool reads a
	// pipe; the OS event queue may lag). A mismatch is only a human if it
	// does not converge to the expected point within this window.
	takeoverConfirmTries = 8
	takeoverConfirmStep  = 5 * time.Millisecond
)

// cursorAwayFrom reports whether the OS cursor stays away from expect after
// giving our own pending input time to land. It returns the last reading.
func cursorAwayFrom(dev pointerDevice, expect vec2) (vec2, bool, bool) {
	var cur vec2
	for i := 0; i < takeoverConfirmTries; i++ {
		x, y, err := dev.CursorPos()
		if err != nil {
			return cur, false, false
		}
		cur = vec2{x, y}
		if cur.sub(expect).length() <= takeoverTolerancePx {
			return cur, false, true
		}
		time.Sleep(takeoverConfirmStep)
	}
	return cur, true, true
}

var takeoverQuietDefault = 3 * time.Second

type takeoverState struct {
	mu          sync.Mutex
	quietUntil  time.Time
	humanPos    vec2
	interrupted bool
}

var takeover takeoverState

func takeoverQuiet() time.Duration {
	if v := strings.TrimSpace(os.Getenv("FLEET_TAKEOVER_QUIET_MS")); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms >= 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return takeoverQuietDefault
}

// TakeoverEnabled reports whether human input can interrupt or veto the agent
// (FLEET_TAKEOVER is not off).
func TakeoverEnabled() bool { return !takeoverDisabled() }

func takeoverDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_TAKEOVER")))
	return v == "0" || v == "off" || v == "false"
}

func errInterrupted(wait time.Duration) error {
	ms := wait.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	return desktopError{
		code:         "interrupted_by_user",
		msg:          fmt.Sprintf("fleet: a person is using this machine; nothing more was sent. Do not retry before retry_after_ms (%dms); then take a new screenshot and re-plan, and stop if they are still working", ms),
		retryAfterMs: ms,
	}
}

// markHuman records a human cursor position and (re)starts the quiet period.
func markHuman(p vec2) time.Duration {
	q := takeoverQuiet()
	takeover.mu.Lock()
	takeover.quietUntil = time.Now().Add(q)
	takeover.humanPos = p
	takeover.interrupted = true
	takeover.mu.Unlock()
	agentPointer.forget()
	return q
}

// takeoverGate runs before any input action. It refuses while a human is
// active or still inside the quiet period.
func takeoverGate(dev pointerDevice) error {
	if takeoverDisabled() {
		return nil
	}
	x, y, err := dev.CursorPos()
	if err != nil {
		return nil // cannot observe: do not block
	}
	cur := vec2{x, y}
	takeover.mu.Lock()
	interrupted := takeover.interrupted
	humanPos := takeover.humanPos
	until := takeover.quietUntil
	takeover.mu.Unlock()
	if interrupted {
		if cur.sub(humanPos).length() > takeoverTolerancePx {
			return errInterrupted(markHuman(cur))
		}
		if wait := time.Until(until); wait > 0 {
			return errInterrupted(wait)
		}
		takeover.mu.Lock()
		takeover.interrupted = false
		takeover.mu.Unlock()
		return nil
	}
	if agentPointer.known() {
		if p, away, ok := cursorAwayFrom(dev, agentPointer.last(cur)); ok && away {
			return errInterrupted(markHuman(p))
		}
	}
	return nil
}

// takeoverCheck runs inside a pointer script. expect is where the agent last
// moved the pointer.
func takeoverCheck(dev pointerDevice, expect vec2) error {
	if takeoverDisabled() {
		return nil
	}
	if p, away, ok := cursorAwayFrom(dev, expect); ok && away {
		return errInterrupted(markHuman(p))
	}
	return nil
}

// TakeoverGateKeyboard guards type/key actions on the OS backend.
func takeoverGateNative() error {
	dev, _ := nativePointer()
	return takeoverGate(dev)
}
