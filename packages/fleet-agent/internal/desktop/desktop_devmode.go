package desktop

import (
	"os"
	"strings"
)

// DevMode reports whether FLEET_DEV is set. In dev mode the agent attaches a
// per-phase latency breakdown (capture_ms, encode_ms, settle_ms, settle_frames)
// to desktop results so the real cost of a step can be measured, not guessed.
func DevMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_DEV"))) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}
