package runner_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/runner"
)

// After a ship pushes, a read-only session reviews the pushed diff once per
// head sha, reports a `review` event, and on MUST_FIX: yes sends the finding
// to Elk as pr_feedback. Elk, not this Mac, decides whether the builder is
// woken (scout 0957).

const mustFix = "1. The login check is skipped when the token is empty.\nMUST_FIX: yes"

func on() *bool { v := true; return &v }

// fakeDiff makes every pushed range's diff diff.
func fakeDiff(t *testing.T, diff string) {
	t.Cleanup(runner.SetReviewDiff(func(string, string) string { return diff }))
}

// reviewerSpecs are the specs of the sessions that were not the build's own.
func (h *harness) reviewerSpecs() []adapter.RunSpec {
	var out []adapter.RunSpec
	for _, sp := range h.agent.Specs() {
		if !sp.Live {
			out = append(out, sp)
		}
	}
	return out
}

// reviewOn makes reviews possible: this machine can sandbox them, and the
// fake's sessions say they run in the sandbox.
func reviewOn(t *testing.T, h *harness) {
	t.Cleanup(runner.SetReviewSandbox(func() bool { return true }))
	h.agent.Sandbox = true
}

// feedback is every update_build pr_feedback argument.
func (h *harness) feedback() []map[string]any {
	var out []map[string]any
	for _, c := range h.elk.CallsTo("update_build") {
		if f, ok := c.Args["pr_feedback"].(map[string]any); ok {
			out = append(out, f)
		}
	}
	return out
}

// shipOnce asks for a ship after the build's first turn and waits for it.
func shipOnce(t *testing.T, h *harness, b *buildElk, ship *fakeShip, n int) {
	t.Helper()
	b.requestShip()
	waitFor(t, "the ship", func() bool { return ship.n() == n })
}

func TestReviewRunsOncePerHeadSHA(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	reviewOn(t, h)
	h.agent.Result.Summary = "Nothing that would break behaviour.\nMUST_FIX: no"
	h.cfg.Queues[0].Model = "queue-model"
	b := h.buildElk(nil)
	b.prFeedback = on()
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })

	shipOnce(t, h, b, ship, 1)
	waitFor(t, "the review", func() bool { return len(h.reports("review")) == 1 })
	sp := h.reviewerSpecs()[0]
	if sp.PermissionMode != adapter.PermissionReadOnly || sp.Live || !sp.Sandbox || sp.MCPServers != nil ||
		!sp.NoTools || sp.Env != nil || sp.PassEnv != nil || sp.SystemPrompt != "" {
		t.Errorf("reviewer spec = mode %s live %v sandbox %v mcp %v tools off %v env %v pass %v",
			sp.PermissionMode, sp.Live, sp.Sandbox, sp.MCPServers, sp.NoTools, sp.Env, sp.PassEnv)
	}
	if sp.Model != "queue-model" {
		t.Errorf("reviewer model = %q, want the queue's", sp.Model)
	}
	// The diff is in the prompt: the reviewer starts in a fresh folder of
	// its own, never the worktree, and the folder goes with it.
	if build := h.session(0).Spec().WorktreeDir; sp.WorktreeDir == "" || sp.WorktreeDir == build ||
		strings.HasPrefix(sp.WorktreeDir, build+string(filepath.Separator)) {
		t.Errorf("reviewer dir = %q, want a fresh one, not the build's %q", sp.WorktreeDir, build)
	}
	if _, err := os.Stat(sp.WorktreeDir); !os.IsNotExist(err) {
		t.Errorf("reviewer dir %q left behind: %v", sp.WorktreeDir, err)
	}
	if want := "Review `git diff origin/main...sha-1`, below. List only defects that would break behaviour, security or data. " +
		"End with MUST_FIX: yes or MUST_FIX: no.\n\n```diff\n+changed\n```"; sp.Prompt != want {
		t.Errorf("reviewer prompt = %q", sp.Prompt)
	}
	if got := h.reports("review")[0]; got != h.agent.Result.Summary {
		t.Errorf("review body = %q", got)
	}

	// The same head again: no second review.
	shipOnce(t, h, b, ship, 2)
	time.Sleep(300 * time.Millisecond)
	if n := len(h.reviewerSpecs()); n != 1 {
		t.Fatalf("%d reviews for one head", n)
	}

	// A new head: reviewed.
	ship.setHead("sha-2")
	shipOnce(t, h, b, ship, 3)
	waitFor(t, "the second review", func() bool { return len(h.reports("review")) == 2 })
	if n := len(h.feedback()); n != 0 {
		t.Errorf("MUST_FIX: no sent %d pr_feedback", n)
	}
}

// A restart keeps the head already reviewed: the build record carries it.
func TestReviewedHeadSurvivesARestart(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	reviewOn(t, h)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	blob = []byte(strings.Replace(string(blob), `"Add a dark mode toggle"`, `"Claimed Elk run `+"`run-1`"+`\n**Action id:** `+"`act-9`"+`\n",`+
		`"base_ref":"origin/main","pr_feedback":true,"reviewed_sha":"sha-1"`, 1))
	_ = os.WriteFile(path, blob, 0o600)
	h.startLoop(runner.Options{})
	h.session(0)
	shipOnce(t, h, b, ship, 1)
	time.Sleep(300 * time.Millisecond)
	if n := len(h.reviewerSpecs()); n != 0 {
		t.Fatalf("reviewed sha-1 again after the restart (%d)", n)
	}
	ship.setHead("sha-2")
	shipOnce(t, h, b, ship, 2)
	waitFor(t, "the new head's review", func() bool { return len(h.reports("review")) == 1 })
}

func TestMustFixTellsBuilderOnAuto(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	reviewOn(t, h)
	h.agent.Result.Summary = mustFix
	b := h.buildElk(nil)
	b.prFeedback, b.autonomy, b.feedback = on(), "auto", "sent"
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	shipOnce(t, h, b, ship, 1)
	waitFor(t, "the pr_feedback", func() bool { return len(h.feedback()) == 1 })
	f := h.feedback()[0]
	if f["kind"] != "review" || f["signature"] != "sha-1" || f["text"] != mustFix {
		t.Errorf("pr_feedback = %v", f)
	}
	waitFor(t, "the review", func() bool { return len(h.reports("review")) == 1 })
	if got := h.reports("review")[0]; got != mustFix {
		t.Errorf("review body = %q", got)
	}
}

// Rein sends the finding either way and never starts a fix turn itself: Elk
// holds it on autonomy ask, and nothing wakes the build.
func TestAskAutonomyOnlyReports(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	reviewOn(t, h)
	h.agent.Result.Summary = mustFix
	b := h.buildElk(nil)
	b.prFeedback, b.autonomy, b.feedback = on(), "ask", "held"
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	shipOnce(t, h, b, ship, 1)
	waitFor(t, "the review", func() bool { return len(h.reports("review")) == 1 })
	waitFor(t, "the pr_feedback", func() bool { return len(h.feedback()) == 1 })
	time.Sleep(300 * time.Millisecond)
	if sent := h.session(0).Sent(); len(sent) != 0 {
		t.Errorf("the build was told %q", sent)
	}
	if n := len(h.reports("turn_end")); n != 1 {
		t.Errorf("%d turn ends: a turn started", n)
	}
	if n := len(h.agent.Sessions()) - len(h.reviewerSpecs()); n != 1 {
		t.Errorf("%d build sessions", n)
	}
}

// Off on the server (or an Elk too old to say): no reviewer session at all.
func TestNoReviewWithoutPRFeedback(t *testing.T) {
	for name, flag := range map[string]*bool{"off": new(bool), "unsaid": nil} {
		t.Run(name, func(t *testing.T) {
			ship := &fakeShip{}
			ship.install(t)
			fakeDiff(t, "+changed")
			h := newHarness(t)
			reviewOn(t, h)
			reviewOn(t, h)
			h.agent.Result.Summary = mustFix
			b := h.buildElk(nil)
			b.prFeedback = flag
			h.startLoop(runner.Options{})
			waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
			shipOnce(t, h, b, ship, 1)
			waitFor(t, "the ship's step", func() bool { return len(h.reports("step")) > 0 })
			time.Sleep(300 * time.Millisecond)
			if n := len(h.reviewerSpecs()); n != 0 {
				t.Errorf("%d reviewer sessions with the flag %s", n, name)
			}
			if n := len(h.reports("review")) + len(h.feedback()); n != 0 {
				t.Errorf("%d review reports or pr_feedback", n)
			}
		})
	}
}

// An agent whose read-only is not trusted to stop a push gets no review.
func TestNoReviewByAnUntrustedAgent(t *testing.T) {
	t.Cleanup(runner.SetReviewKinds("codex"))
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	reviewOn(t, h)
	h.agent.Result.Summary = mustFix
	b := h.buildElk(nil)
	b.prFeedback = on()
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	shipOnce(t, h, b, ship, 1)
	waitFor(t, "the ship's step", func() bool { return len(h.reports("step")) > 0 })
	time.Sleep(300 * time.Millisecond)
	if n := len(h.reviewerSpecs()); n != 0 {
		t.Errorf("%d reviewer sessions on an untrusted agent", n)
	}
}

// A reviewer that fails is one step line; the build goes on.
func TestReviewerErrorIsAStepLine(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	reviewOn(t, h)
	h.agent.Result = adapter.Result{Status: adapter.StatusFailed}
	h.agent.WaitErr = errors.New("agent exited")
	b := h.buildElk(nil)
	b.prFeedback = on()
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	shipOnce(t, h, b, ship, 1)
	waitFor(t, "the step", func() bool {
		for _, s := range h.reports("step") {
			if s == "The review of the pushed changes didn't run." {
				return true
			}
		}
		return false
	})
	if n := len(h.reports("review")) + len(h.feedback()); n != 0 {
		t.Errorf("%d review reports or pr_feedback after a failed review", n)
	}
	b.push(comment("keep going"))
	waitFor(t, "the next turn", func() bool { return len(h.reports("turn_end")) == 2 })
}

// A reviewer that calls a tool, or that does not run in the sandbox, has
// broken its walls: its findings are not sent, and the build goes on.
func TestReviewFailsOnAToolCallOrNoSandbox(t *testing.T) {
	for name, set := range map[string]func(h *harness){
		"tool call": func(h *harness) {
			h.agent.Script = []adapter.Event{{Kind: adapter.EventToolUse, Tool: &adapter.ToolUse{ID: "t1", Name: "Bash"}}}
		},
		"not sandboxed": func(h *harness) { h.agent.Sandbox = false },
	} {
		t.Run(name, func(t *testing.T) {
			ship := &fakeShip{}
			ship.install(t)
			fakeDiff(t, "+changed")
			h := newHarness(t)
			reviewOn(t, h)
			h.agent.Result.Summary = mustFix
			set(h)
			b := h.buildElk(nil)
			b.prFeedback, b.autonomy, b.feedback = on(), "auto", "sent"
			h.startLoop(runner.Options{})
			waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
			shipOnce(t, h, b, ship, 1)
			waitFor(t, "the step", func() bool {
				return slices.Contains(h.reports("step"), "The review of the pushed changes didn't run.")
			})
			if n := len(h.reports("review")) + len(h.feedback()); n != 0 {
				t.Errorf("%d review reports or pr_feedback", n)
			}
			if !strings.Contains(h.log.String(), "reviewing sha-1") {
				t.Errorf("no log line: %s", h.log.String())
			}
		})
	}
}

// A machine that cannot sandbox a review runs none: one log line, no
// session, no diff sent, and nothing spent, so the same head is reviewed
// once it can.
func TestNoReviewWithoutASandbox(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	fakeDiff(t, "+changed")
	h := newHarness(t)
	h.agent.Sandbox = true
	var can atomic.Bool
	t.Cleanup(runner.SetReviewSandbox(can.Load))
	h.agent.Result.Summary = mustFix
	b := h.buildElk(nil)
	b.prFeedback = on()
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	shipOnce(t, h, b, ship, 1)
	waitFor(t, "the ship's step", func() bool { return len(h.reports("step")) > 0 })
	time.Sleep(300 * time.Millisecond)
	if n := len(h.reviewerSpecs()); n != 0 {
		t.Errorf("%d reviewer sessions with no sandbox", n)
	}
	if slices.Contains(h.reports("step"), "The review of the pushed changes didn't run.") {
		t.Error("a review was spent")
	}
	can.Store(true)
	shipOnce(t, h, b, ship, 2)
	waitFor(t, "the review once it can", func() bool { return len(h.reports("review")) == 1 })
	// Read after the review's report: the log line was written before it.
	if !strings.Contains(h.log.String(), "no review after the ship: this machine cannot run it in the write sandbox") {
		t.Errorf("no log line: %s", h.log.String())
	}
}

func TestParseReviewVerdict(t *testing.T) {
	for in, want := range map[string]bool{
		"1. A bug.\nMUST_FIX: yes":       true,
		"1. A bug.\nMUST_FIX: yes\n\n  ": true,
		"MUST_FIX: yes":                  true,
		"Nothing.\nMUST_FIX: no":         false,
		"MUST_FIX: yes\nMUST_FIX: no":    false,
		"MUST_FIX: yes\nmore after":      false,
		"must_fix: yes":                  false,
		"MUST_FIX: yes.":                 false,
		"MUST_FIX: Yes":                  false,
		"MUST_FIX: yes, probably":        false,
		"":                               false,
	} {
		if got, ok := runner.ParseReviewVerdict(in); got != want {
			t.Errorf("parseVerdict(%q) = %v (%v), want %v", in, got, ok, want)
		}
	}
	for in, want := range map[string]bool{"a\nMUST_FIX: no": true, "a\nMUST_FIX: yes": true, "a": false, "MUST_FIX: maybe": false} {
		if _, ok := runner.ParseReviewVerdict(in); ok != want {
			t.Errorf("parseVerdict(%q) well-formed = %v, want %v", in, ok, want)
		}
	}
}

// At most three reviews per build, and none for an empty diff.
func TestReviewsStopAtThreeAndSkipAnEmptyDiff(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	t.Cleanup(runner.SetReviewDiff(func(_, sha string) string {
		if sha == "sha-empty" {
			return "\n"
		}
		return "+" + sha
	}))
	h := newHarness(t)
	reviewOn(t, h)
	h.agent.Result.Summary = "Fine.\nMUST_FIX: no"
	b := h.buildElk(nil)
	b.prFeedback = on()
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	for i, sha := range []string{"sha-empty", "sha-1", "sha-2", "sha-3", "sha-4"} {
		ship.setHead(sha)
		shipOnce(t, h, b, ship, i+1)
		if n := i; n >= 1 && n <= 3 {
			waitFor(t, "review "+sha, func() bool { return len(h.reports("review")) == n })
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(h.reviewerSpecs()); n != 3 {
		t.Errorf("%d reviews, want 3", n)
	}
	for _, sp := range h.reviewerSpecs() {
		if strings.Contains(sp.Prompt, "sha-empty") || strings.Contains(sp.Prompt, "sha-4") {
			t.Errorf("reviewed %q", sp.Prompt[:60])
		}
	}
}
