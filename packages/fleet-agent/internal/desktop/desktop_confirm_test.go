package desktop

import (
	"testing"
	"time"
)

func TestConfirmVetoFiresWhenCursorLeaves(t *testing.T) {
	// Cursor sits away from the target the whole time: a human is present.
	dev := &fakePointer{pos: vec2{900, 900}}
	at := vec2{100, 100}
	vetoed, who := confirmVeto(dev, at, 200*time.Millisecond)
	if !vetoed {
		t.Fatal("expected veto when cursor is away from target")
	}
	if who.sub(vec2{900, 900}).length() > 1 {
		t.Fatalf("reported human pos %+v", who)
	}
}

func TestConfirmVetoPassesWhenCursorStays(t *testing.T) {
	// Cursor rests on the target: no human, the window elapses and we proceed.
	at := vec2{100, 100}
	dev := &fakePointer{pos: at}
	start := time.Now()
	vetoed, _ := confirmVeto(dev, at, 120*time.Millisecond)
	if vetoed {
		t.Fatal("did not expect a veto when cursor stays on target")
	}
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatalf("returned too early (%v): the countdown must run its full window", waited)
	}
}

func TestConfirmVetoRespectsDisableFlag(t *testing.T) {
	t.Setenv("FLEET_TAKEOVER", "off")
	dev := &fakePointer{pos: vec2{900, 900}} // away, but takeover disabled
	at := vec2{100, 100}
	if vetoed, _ := confirmVeto(dev, at, 100*time.Millisecond); vetoed {
		t.Fatal("with takeover disabled there is no veto")
	}
}

func TestClampConfirmMs(t *testing.T) {
	if got := ClampConfirmMs(0); got != ConfirmDefaultMs {
		t.Fatalf("zero -> %d, want default %d", got, ConfirmDefaultMs)
	}
	if got := ClampConfirmMs(99999); got != ConfirmMaxMs {
		t.Fatalf("huge -> %d, want max %d", got, ConfirmMaxMs)
	}
	if got := ClampConfirmMs(800); got != 800 {
		t.Fatalf("in-range -> %d, want 800", got)
	}
}

func TestDevModeEnv(t *testing.T) {
	t.Setenv("FLEET_DEV", "1")
	if !DevMode() {
		t.Fatal("FLEET_DEV=1 should enable dev mode")
	}
	t.Setenv("FLEET_DEV", "")
	if DevMode() {
		t.Fatal("empty FLEET_DEV should disable dev mode")
	}
}

func TestInterruptedCarriesRetryAfter(t *testing.T) {
	out := MapErr(errInterrupted(2500 * time.Millisecond))
	if out["code"] != "interrupted_by_user" || out["retry_after_ms"] != int64(2500) {
		t.Fatalf("got %v", out)
	}
}
