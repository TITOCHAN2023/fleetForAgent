package desktop

import (
	"os"
	"strings"
	"sync"
	"time"
)

// Motion modes for model-driven input. The human-like cursor path is kept as
// the shape; only its timing is scaled.
//
//	human:   original timing (~1.4s per click), for demos and people watching
//	fast:    10% of every wait (~0.17s per click), the default
//	instant: no waits
//
// FLEET_MOTION sets the agent default; a request's motion field overrides it.
const (
	MotionHuman   = "human"
	MotionFast    = "fast"
	MotionInstant = "instant"
)

var (
	motionMu   sync.Mutex // serializes WithMotion so the mode is per call
	motionMode string
)

// NormalizeMotion returns a valid mode, or "" when v is empty or unknown.
func NormalizeMotion(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case MotionHuman:
		return MotionHuman
	case MotionFast:
		return MotionFast
	case MotionInstant:
		return MotionInstant
	}
	return ""
}

func defaultMotion() string {
	if m := NormalizeMotion(os.Getenv("FLEET_MOTION")); m != "" {
		return m
	}
	return MotionFast
}

// WithMotion runs fn with the given motion mode ("" = agent default) and
// returns its result. Calls are serialized: desktop input is one cursor.
func WithMotion[T any](mode string, fn func() T) T {
	motionMu.Lock()
	defer motionMu.Unlock()
	if m := NormalizeMotion(mode); m != "" {
		motionMode = m
	} else {
		motionMode = defaultMotion()
	}
	defer func() { motionMode = "" }()
	return fn()
}

func motionScale(d time.Duration) time.Duration {
	mode := motionMode
	if mode == "" {
		mode = defaultMotion()
	}
	switch mode {
	case MotionInstant:
		return 0
	case MotionFast:
		return d / 10
	}
	return d
}
