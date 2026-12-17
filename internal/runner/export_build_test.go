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
// pull request's URL or the problem sentence, and the sha it pushed, and
// returns the restore.
func SetShip(ship func(branch, title, actionID string) (prURL, problem, head string)) (restore func()) {
	old := shipFunc
	shipFunc = func(_ context.Context, _ GitHubLanding, wt *worktree.Worktree, title, _, actionID string,
		_ []string, _ []elk.BuildChange, _ func(string) string) shipResult {
		url, problem, head := ship(wt.Branch, title, actionID)
		return shipResult{PRURL: url, Problem: problem, HeadSHA: head}
	}
	return func() { shipFunc = old }
}

// SetMerge replaces Merge's gh pr merge with merge, which returns whether
// the branch's pull request merged and the refusal's sentence, and returns
// the restore.
func SetMerge(merge func(branch string) (merged bool, problem string)) (restore func()) {
	old := mergeFunc
	mergeFunc = func(_ context.Context, _ GitHubLanding, wt *worktree.Worktree, _ func(string) string) mergeResult {
		merged, problem := merge(wt.Branch)
		return mergeResult{Merged: merged, Problem: problem}
	}
	return func() { mergeFunc = old }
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

// ParseReviewVerdict is parseVerdict, for the table test.
var ParseReviewVerdict = parseVerdict

// SetReviewKinds replaces the agents a ship is reviewed by, and returns the
// restore.
func SetReviewKinds(kinds ...string) (restore func()) {
	old := reviewKinds
	reviewKinds = map[string]bool{}
	for _, k := range kinds {
		reviewKinds[k] = true
	}
	return func() { reviewKinds = old }
}

// SetReviewDiff replaces the reviewer's git diff with diff, and returns the
// restore.
func SetReviewDiff(diff func(base, sha string) string) (restore func()) {
	old := reviewDiff
	reviewDiff = func(_ context.Context, _ *worktree.Worktree, base, sha string) (string, error) {
		return diff(base, sha), nil
	}
	return func() { reviewDiff = old }
}

// SetReviewSandbox says whether this machine can sandbox a build's review.
func SetReviewSandbox(can func() bool) (restore func()) {
	old := reviewSandboxed
	reviewSandboxed = can
	return func() { reviewSandboxed = old }
}
