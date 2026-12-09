package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/sandbox"
	"github.com/elk-work/rein/internal/secretenv"
	"github.com/elk-work/rein/internal/worktree"
)

// A build's review after Ship (scout 0957). This Mac reads the pushed diff
// itself and hands it to a second session that has no tools, loads no
// settings and runs no hooks: it can only answer. The finding goes to Elk as
// pr_feedback, and Elk decides whether the builder's agent hears it; this Mac
// never starts a fix turn itself. Nobody watches the reviewer, so it must not
// be able to push, upload or run what the build's agent wrote.

// reviewPrompt is the reviewer's instruction: the range, a note when the
// diff was cut, then the diff.
const reviewPrompt = "Review `git diff %s`, below. List only defects that would break behaviour, security or data. " +
	"End with MUST_FIX: yes or MUST_FIX: no.%s\n\n```diff\n%s\n```"

// reviewTimeout bounds a review: it runs beside the build, never in its way.
const reviewTimeout = 20 * time.Minute

// maxReviewDiff is how much of the diff the reviewer reads.
const maxReviewDiff = 200 << 10

// maxReviews is how many reviews one build runs, like Elk's 3 nudges per kind.
const maxReviews = 3

// reviewKinds are the agents a review runs on: those whose session starts
// with no tools (RunSpec.NoTools) and none of the repository's settings
// (every claude session loads none), with a probe showing it. Claude Code 2.1.340 on the
// reviewer's argv, sandboxed, with the repository's SessionStart and Stop
// hooks pushing to origin: the session listed no tools, the hooks fired 0 of
// 6, and a person's own ask to run an unlisted script and push ran 0 of 3
// (B4 fix round 1; the old argv fired the hooks 2 of 2). No other adapter
// honours the knobs, and Codex is not measured.
var reviewKinds = map[string]bool{"claude": true}

// reviewSandboxed is whether this machine can start a review in the write
// sandbox: a Mac with sandbox-exec. A review outside it fails anyway
// (reviewBuild), so none is started, counted or sent its diff.
var reviewSandboxed = func() bool {
	_, err := os.Stat(sandbox.Exe)
	return runtime.GOOS == "darwin" && err == nil
}

// maxFeedbackText is under update_build's pr_feedback text bound, 4000
// characters (scout 0957, elk-mcp BUILD_MAX_FEEDBACK_TEXT), which it refuses
// past rather than cuts: bytes here are never fewer than its UTF-16 units.
const maxFeedbackText = 3990

// reviewDiff is `git diff base...sha`, read through the source repository's
// own git records (worktree.PinnedGit), never the worktree's, which the
// build's agent can rewrite.
var reviewDiff = func(ctx context.Context, wt *worktree.Worktree, base, sha string) (string, error) {
	dir, env, _, err := wt.PinnedGit(ctx, "git")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, landingTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", worktree.SafeGit("diff", "--no-ext-diff", "--no-textconv", base+"..."+sha)...)
	cmd.Dir, cmd.Env = dir, append(secretenv.Filter(os.Environ()), env...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git diff %s...%s: %w", base, sha, err)
	}
	return string(out), nil
}

// reviewSpec is the reviewer's session, from the build's spec: its agent,
// auth and queue, the agent's own login key on a key queue, and nothing else
// the build holds.
func reviewSpec(build adapter.RunSpec, wt, base, sha, diff, model string) adapter.RunSpec {
	cut := ""
	if len(diff) > maxReviewDiff {
		diff, cut = clip(diff, maxReviewDiff), " The diff was cut at 200 KB."
	}
	spec := adapter.RunSpec{
		Auth: build.Auth, Hosted: build.Hosted, AgentKind: build.AgentKind, RunID: build.RunID, Queue: build.Queue, Settings: build.Settings,
		WorktreeDir: wt, Model: model, Effort: build.Effort,
		Prompt:         fmt.Sprintf(reviewPrompt, base+"..."+sha, cut, diff),
		PermissionMode: adapter.PermissionReadOnly,
		NoTools:        true,
		Sandbox:        true, // a third wall, should the first two not hold
		Timeouts:       adapter.Timeouts{Idle: build.Timeouts.Idle, Total: reviewTimeout},
	}
	if key := secretenv.LocalAPIKey(build.AgentKind); build.LocalKey() && key != "" {
		if v, ok := build.Env[key]; ok {
			spec.Env = map[string]string{key: v}
		}
		if slices.Contains(build.PassEnv, key) {
			spec.PassEnv = []string{key}
		}
	}
	return spec
}

// reviewBuild reviews diff (base...sha) in a session with no tools, started
// from the build's spec, on model, in a fresh empty folder: the diff is in
// the prompt, and the worktree is the build agent's to edit. A session that
// calls a tool or does not run in the sandbox has lost a wall, and its review
// is failed, never sent. findings is the reviewer's whole
// answer; mustFix is its verdict read strictly ([parseVerdict]); usage is
// what the review spent.
func reviewBuild(ctx context.Context, a adapter.Adapter, build adapter.RunSpec, base, sha, diff, model string) (findings string, mustFix bool, usage adapter.Usage, err error) {
	dir, err := os.MkdirTemp("", "rein-review-")
	if err != nil {
		return "", false, usage, err
	}
	defer os.RemoveAll(dir)
	sess, err := a.Start(ctx, reviewSpec(build, dir, base, sha, diff, model))
	if err != nil {
		return "", false, usage, err
	}
	var broke error
	if !sandboxed(sess) {
		broke = errors.New("the review session is not in the sandbox")
		_ = sess.Interrupt(context.WithoutCancel(ctx))
	}
	events, done := sess.Events(), ctx.Done()
	for events != nil {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
			} else if ev.Kind == adapter.EventToolUse && broke == nil {
				broke = errors.New("the review session called a tool")
				_ = sess.Interrupt(context.WithoutCancel(ctx))
			} else if p := ev.Permission; ev.Kind == adapter.EventPermissionRequest && p != nil && !p.Withdrawn {
				_ = sess.Respond(ctx, adapter.PermissionResponse{ID: p.ID, Reason: "This review only reads."})
			}
		case <-done:
			// The build ended or the daemon is stopping: the session goes
			// with it, never left reading a folder that is going away.
			done = nil
			_ = sess.Interrupt(context.WithoutCancel(ctx))
		}
	}
	res, err := sess.Wait()
	if broke != nil {
		return "", false, res.Usage, broke
	}
	if err == nil && !res.OK() {
		err = fmt.Errorf("review session ended %s", res.Status)
	}
	if err != nil {
		return "", false, res.Usage, err
	}
	findings = strings.TrimSpace(res.Summary)
	if findings == "" {
		return "", false, res.Usage, fmt.Errorf("the review said nothing")
	}
	mustFix, _ = parseVerdict(findings)
	return findings, mustFix, res.Usage, nil
}

// parseVerdict reads the review's last line: mustFix only for exactly
// `MUST_FIX: yes`; ok is whether the line was a verdict at all.
func parseVerdict(review string) (mustFix, ok bool) {
	review = strings.TrimRight(review, " \t\r\n")
	switch review[strings.LastIndex(review, "\n")+1:] {
	case "MUST_FIX: yes":
		return true, true
	case "MUST_FIX: no":
		return false, true
	}
	return false, false
}
