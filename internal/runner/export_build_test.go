package runner

import "github.com/elk-work/rein/internal/power"

// BuildTick lets the external tests shorten a build's periodic tick (the
// goal's time cap, the Preview scan).
var BuildTick = &buildTick

// SetBuildClock replaces the clock a build's goal time is measured on, and
// returns the restore.
func SetBuildClock(c power.Clock) (restore func()) {
	old := buildClock
	buildClock = c
	return func() { buildClock = old }
}
