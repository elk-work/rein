package runner

import (
	"context"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/power"
	"github.com/elk-work/rein/internal/worktree"
)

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

// SetShip replaces Ship's push and pull request with ship, which returns the
// pull request's URL or the problem sentence, and returns the restore.
func SetShip(ship func(branch, title, actionID string) (prURL, problem string)) (restore func()) {
	old := shipFunc
	shipFunc = func(_ context.Context, _ GitHubLanding, wt *worktree.Worktree, title, _, actionID string,
		_ []string, _ []elk.BuildChange, _ func(string) string) shipResult {
		url, problem := ship(wt.Branch, title, actionID)
		return shipResult{PRURL: url, Problem: problem}
	}
	return func() { shipFunc = old }
}

// TakeSnapshot is takeSnapshot, for the argv test.
var TakeSnapshot = takeSnapshot

// SetPreviewScan replaces the look for a build's Preview with scan, and
// returns the restore.
func SetPreviewScan(scan func(dir string) (port int, url string)) (restore func()) {
	old := previewScan
	previewScan = func(_ context.Context, dir string) preview {
		port, url := scan(dir)
		return preview{port, url}
	}
	return func() { previewScan = old }
}
