package main

import (
	"context"
	"testing"
	"time"
)

func TestNextHeartbeatAtNextClockHour(t *testing.T) {
	after := time.Date(2026, 8, 22, 5, 20, 0, 0, time.UTC)
	start := time.Date(2026, 8, 22, 6, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	seen := map[int]bool{}
	for i := 0; i < 80; i++ {
		next := nextHeartbeatAt(after)
		if next.Before(start) || !next.Before(end) {
			t.Fatalf("after %s got %s, want [%s, %s)", after, next, start, end)
		}
		seen[next.Minute()] = true
	}
	if len(seen) < 8 {
		t.Fatalf("expected jitter across the hour, got %d distinct minutes", len(seen))
	}
}

func TestPresenceEnvelopeIncludesAgentVer(t *testing.T) {
	env := presenceEnvelope()
	if env.V != 1 || env.Type != "ping" {
		t.Fatalf("presence envelope %+v", env)
	}
	got, _ := env.Body["agent_ver"].(string)
	if got != agentVersion || got == "" {
		t.Fatalf("agent_ver=%q want %q", got, agentVersion)
	}
}

func TestNextHeartbeatAtOnTheHour(t *testing.T) {
	after := time.Date(2026, 8, 22, 6, 0, 0, 0, time.UTC)
	start := time.Date(2026, 8, 22, 7, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	next := nextHeartbeatAt(after)
	if next.Before(start) || !next.Before(end) {
		t.Fatalf("after %s got %s, want [%s, %s)", after, next, start, end)
	}
}

func TestWithWriteTimeoutAppliesDefaultDeadline(t *testing.T) {
	ctx, cancel := withWriteTimeout(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected default write deadline")
	}
	rem := time.Until(dl)
	if rem <= 0 || rem > wsWriteTimeout+time.Second {
		t.Fatalf("unexpected remaining deadline: %v", rem)
	}

	parent, pCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pCancel()
	pDL, _ := parent.Deadline()
	child, cCancel := withWriteTimeout(parent)
	defer cCancel()
	cDL, _ := child.Deadline()
	if !cDL.Equal(pDL) {
		t.Fatalf("existing deadline should be preserved: got %v want %v", cDL, pDL)
	}
}

func TestNextLivenessDelayFastReprobe(t *testing.T) {
	if got := nextLivenessDelay(25*time.Second, 0); got != 25*time.Second {
		t.Fatalf("healthy delay = %v, want 25s", got)
	}
	if got := nextLivenessDelay(25*time.Second, 1); got != pingRetryDelay {
		t.Fatalf("miss retry delay = %v, want %v", got, pingRetryDelay)
	}
	if got := nextLivenessDelay(60*time.Second, 1); got != pingRetryDelay {
		t.Fatalf("android miss retry delay = %v, want %v", got, pingRetryDelay)
	}
	if got := nextLivenessDelay(2*time.Second, 1); got != 2*time.Second {
		t.Fatalf("short base delay should not increase: got %v want 2s", got)
	}
}
