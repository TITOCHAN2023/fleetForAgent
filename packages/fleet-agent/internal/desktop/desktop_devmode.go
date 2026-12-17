package desktop

// DevMode reports whether FLEET_DEV is set. In dev mode the agent attaches a
// per-phase latency breakdown (capture_ms, encode_ms, settle_frames) to
// desktop results so the real cost of a step can be measured, not guessed.
func DevMode() bool { return envFlag("FLEET_DEV", false) }
