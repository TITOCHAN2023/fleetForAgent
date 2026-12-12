package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	livenessEvery        = 25 * time.Second
	androidLivenessEvery = 60 * time.Second
	pingWait             = 10 * time.Second
	pingRetryDelay       = 5 * time.Second
	livenessMaxMisses    = 2
	wsWriteTimeout       = 15 * time.Second
	wsDialTimeout        = 20 * time.Second
)

func livenessInterval() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("FLEET_PING_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			if d < 15*time.Second {
				return 15 * time.Second
			}
			if d > 90*time.Second {
				return 90 * time.Second
			}
			return d
		}
	}
	if osKind() == "android" {
		return androidLivenessEvery
	}
	return livenessEvery
}

// nextHeartbeatAt picks a random instant in the next clock hour after after.
// A report at 5:20 schedules the next one somewhere in [6:00, 7:00).
func nextHeartbeatAt(after time.Time) time.Time {
	start := after.Truncate(time.Hour).Add(time.Hour)
	return start.Add(time.Duration(rand.Int63n(int64(time.Hour))))
}

// heartbeatLoop reports presence once on connect, then once per following
// clock hour at a client-chosen random time so devices do not stampede the hub.
// A cheap websocket Ping still runs often enough to notice half-open TCP.
func (a *Agent) heartbeatLoop(ctx context.Context, c *websocket.Conn) {
	go a.livenessLoop(ctx, c)
	if !a.reportBeat(ctx, c) {
		return
	}
	for {
		next := nextHeartbeatAt(time.Now())
		wait := time.Until(next)
		if wait < 0 {
			wait = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if !a.reportBeat(ctx, c) {
			return
		}
	}
}

func nextLivenessDelay(base time.Duration, misses int) time.Duration {
	if misses > 0 && pingRetryDelay < base {
		return pingRetryDelay
	}
	return base
}

func (a *Agent) livenessLoop(ctx context.Context, c *websocket.Conn) {
	base := livenessInterval()
	misses := 0
	t := time.NewTimer(base)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ok, fatal := a.livenessPingAttempt(ctx, c, &misses)
			if !ok && fatal {
				return
			}
			t.Reset(nextLivenessDelay(base, misses))
		}
	}
}

func (a *Agent) livenessPing(ctx context.Context, c *websocket.Conn) bool {
	misses := livenessMaxMisses - 1
	ok, _ := a.livenessPingAttempt(ctx, c, &misses)
	return ok
}

// livenessPingAttempt runs one bounded WS control ping. A real socket error or
// cancelled context closes immediately; a single transient ping timeout is
// tolerated up to livenessMaxMisses consecutive misses so brief host stalls or
// wireless blips do not flap the device offline.
func (a *Agent) livenessPingAttempt(ctx context.Context, c *websocket.Conn, misses *int) (ok bool, fatal bool) {
	a.mu.Lock()
	live := a.ws == c
	a.mu.Unlock()
	if !live {
		return false, true
	}
	pingCtx, cancel := context.WithTimeout(ctx, pingWait)
	err := c.Ping(pingCtx)
	cancel()
	if err == nil {
		if misses != nil {
			*misses = 0
		}
		return true, false
	}
	// If the parent context is done or the error is not a pure ping timeout,
	// fail fast and let maintain() reconnect immediately.
	isTimeout := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	if isTimeout && misses != nil {
		*misses++
		if *misses < livenessMaxMisses {
			a.mu.Lock()
			a.log("warn", fmt.Sprintf("heartbeat ping slow (%d/%d): %v", *misses, livenessMaxMisses, err))
			a.mu.Unlock()
			return false, false
		}
	}
	a.mu.Lock()
	a.log("warn", "heartbeat ping: "+err.Error())
	a.mu.Unlock()
	_ = c.Close(websocket.StatusGoingAway, "heartbeat timeout")
	return false, true
}

func presenceEnvelope() Envelope {
	return Envelope{
		V:    1,
		Type: "ping",
		ID:   fmt.Sprintf("%d", time.Now().UnixNano()),
		T:    time.Now().UnixMilli(),
		Body: map[string]any{"agent_ver": agentVersion},
	}
}

func (a *Agent) sendPresence(ctx context.Context, c *websocket.Conn) bool {
	writeCtx, cancel := withWriteTimeout(ctx)
	err := wsjson.Write(writeCtx, c, presenceEnvelope())
	cancel()
	if err != nil {
		a.mu.Lock()
		a.log("warn", "heartbeat send: "+err.Error())
		a.mu.Unlock()
		_ = c.Close(websocket.StatusGoingAway, "heartbeat send")
		return false
	}
	return true
}

func (a *Agent) reportBeat(ctx context.Context, c *websocket.Conn) bool {
	if !a.livenessPing(ctx, c) {
		return false
	}
	return a.sendPresence(ctx, c)
}

func withWriteTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), wsWriteTimeout)
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, wsWriteTimeout)
}
