package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/fake"
	"github.com/elk-work/rein/internal/elk/elktest"
	"github.com/elk-work/rein/internal/power"
	"github.com/elk-work/rein/internal/runner"
)

// Elk V2 builds: a claim carrying `build` is one live session the builder
// steers through run_inbox, turn by turn, never submitted.

const buildBranch = "elk/add-dark-mode-1a2b"

// buildElk scripts the build half of Elk: a claim that hands one build over
// once, and a run_inbox whose answers the test queues.
type buildElk struct {
	mu    sync.Mutex
	inbox []map[string]any
	cur   int
	step  int
	// goal is the build's goal, handed to a poll that passes an older
	// goal_rev, as Elk does.
	goal map[string]any
	// ship is the builder's Ship, on every reply until a pull request (or a
	// refusal) ends it or a message cancels it, as Elk does.
	ship bool
	// merge is the builder's Merge, on every reply to a poll passing
	// goal_rev until merge_done ends it or a message cancels it, as Elk does.
	merge bool
	// snapshots is the builder's snapshots switch, on the claim and on every
	// run_inbox reply, as Elk says it.
	snapshots bool
	// autonomy is the build's on the claim: "ask" unless a test sets it, so
	// the ask tests' installs still reach the builder.
	autonomy string
	// prFeedback is the claim's build_pr_feedback flag, left off the claim
	// when unset, as an Elk from before it does; feedback is what
	// update_build's pr_feedback answers (sent, held, ...).
	prFeedback *bool
	feedback   string
}

func (b *buildElk) setSnapshots(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snapshots = on
}

func (b *buildElk) requestShip() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ship = true
}

func (b *buildElk) requestMerge() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.merge = true
}

// setGoal is the builder setting (or, with "", removing) the build's goal.
func (b *buildElk) setGoal(rev int, text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.goal = map[string]any{"rev": rev, "text": text}
}

// push queues one run_inbox answer. An answer carrying `answer` is held
// back until a poll passes ask_step, and lands on the step after it, as
// Elk's release of the ask at that step does.
func (b *buildElk) push(reply map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if reply["comments"] != nil {
		b.ship = false  // a message cancels a ship
		b.merge = false // and a merge
	}
	b.inbox = append(b.inbox, reply)
}

func (h *harness) buildElk(sessionID any) *buildElk {
	b := &buildElk{autonomy: "ask"}
	var once sync.Once
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		once.Do(func() {
			b.mu.Lock()
			snapshots, autonomy, prFeedback := b.snapshots, b.autonomy, b.prFeedback
			b.mu.Unlock()
			build := map[string]any{"id": "bld-1", "branch": buildBranch, "repository": "scout", "session_id": sessionID,
				"snapshots": snapshots, "autonomy": autonomy}
			if prFeedback != nil {
				build["pr_feedback"] = *prFeedback
			}
			reply = elktest.Reply{Text: order("run-1"), Structured: map[string]any{"run_id": "run-1", "build": build}}
		})
		return reply
	})
	// report_progress on a build says which step the event landed on.
	h.elk.Handle("report_progress", func(map[string]any) elktest.Reply {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.step++
		return elktest.Reply{Text: "Progress recorded on `run-1`. Lease refreshed.", Structured: map[string]any{"step": b.step}}
	})
	h.elk.Handle("run_inbox", func(args map[string]any) elktest.Reply {
		askStep, _ := args["ask_step"].(float64)
		b.mu.Lock()
		var next map[string]any
		if len(b.inbox) > 0 && (askStep > 0 || b.inbox[0]["answer"] == nil) {
			next, b.inbox = b.inbox[0], b.inbox[1:]
			if a, ok := next["answer"].(map[string]any); ok {
				a["step"] = int(askStep) + 1
			}
		}
		if next != nil && next["comments"] != nil {
			b.cur++
		}
		if rev, ok := args["goal_rev"].(float64); ok && b.goal != nil && b.goal["rev"].(int) > int(rev) && next == nil {
			next = map[string]any{"goal": b.goal}
		}
		cur := b.cur
		ship, merge := b.ship, b.merge
		snapshots := b.snapshots
		b.mu.Unlock()
		if next == nil {
			time.Sleep(10 * time.Millisecond)
			next = map[string]any{}
		}
		if next["status"] == nil {
			next["status"] = "running"
		}
		next["cursor"] = cur
		if next["snapshots"] == nil {
			next["snapshots"] = snapshots
		}
		if _, ok := args["goal_rev"]; ok {
			next["ship"] = ship
			next["merge"] = merge
		}
		return elktest.Reply{Text: "inbox", Structured: next}
	})
	h.elk.Handle("update_build", func(args map[string]any) elktest.Reply {
		if args["pr_url"] != nil || args["ship_done"] != nil {
			b.mu.Lock()
			b.ship = false
			b.mu.Unlock()
		}
		if args["merge_done"] != nil {
			b.mu.Lock()
			b.merge = false
			b.mu.Unlock()
		}
		if args["pr_feedback"] != nil {
			b.mu.Lock()
			outcome := b.feedback
			b.mu.Unlock()
			if outcome == "" {
				outcome = "sent"
			}
			return elktest.Reply{Text: "Build `bld-1` feedback " + outcome + ".", Structured: map[string]any{"pr_feedback": outcome}}
		}
		return elktest.Reply{Text: "Build updated."}
	})
	return b
}

// startLoop runs the daemon until the returned stop is called.
func (h *harness) startLoop(opts runner.Options) (stop func() error) {
	h.t.Helper()
	_, stop = h.startRunner(opts)
	return stop
}

// startRunner is startLoop that also hands back the runner.
func (h *harness) startRunner(opts runner.Options) (r *runner.Runner, stop func() error) {
	h.t.Helper()
	if opts.StateDir == "" {
		opts.StateDir = h.state()
	}
	r, err := runner.New(h.prepare(opts))
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- r.Run(ctx) }()
	var once sync.Once
	var runErr error
	stop = func() error {
		once.Do(func() { cancel(); runErr = <-errc })
		return runErr
	}
	h.t.Cleanup(func() { _ = stop() })
	return r, stop
}

func (h *harness) state() string {
	dir := filepath.Join(filepath.Dir(h.cfg.WorkDir), "state")
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

// reports is every report_progress of kind on run-1.
func (h *harness) reports(kind string) []string {
	var out []string
	for _, c := range h.elk.CallsTo("report_progress") {
		if c.Arg("run_id") == "run-1" && c.Arg("kind") == kind {
			out = append(out, c.Arg("body"))
		}
	}
	return out
}

func (h *harness) session(i int) *fake.Session {
	h.t.Helper()
	waitFor(h.t, "session start", func() bool { return len(h.agent.Sessions()) > i })
	return h.agent.Sessions()[i]
}

func comment(text string) map[string]any {
	return map[string]any{"comments": "New comment on this task:\n" + text}
}

func TestBuildTwoSteersOneSession(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	stop := h.startLoop(runner.Options{})

	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.push(comment("Use the system setting as the default"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	b.push(comment("Keep the toggle label short"))
	waitFor(t, "the third turn's end", func() bool { return len(h.reports("turn_end")) == 3 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	if n := len(h.agent.Sessions()); n != 1 {
		t.Fatalf("sessions = %d, want one across three turns", n)
	}
	spec := h.agent.Specs()[0]
	if !spec.Live || spec.SessionID == "" || spec.ResumeID != "" || spec.PermissionMode != adapter.PermissionFull {
		t.Errorf("spec = live %v session %q resume %q mode %s", spec.Live, spec.SessionID, spec.ResumeID, spec.PermissionMode)
	}
	if req := h.wts.lastRequest(); req.Branch != buildBranch || req.BuildID != "bld-1" {
		t.Errorf("worktree request = branch %q build %q, want the build's", req.Branch, req.BuildID)
	}
	if sent := h.session(0).Sent(); len(sent) != 2 || !strings.Contains(sent[1], "Keep the toggle label short") {
		t.Errorf("sent = %q", sent)
	}
	ups := h.elk.CallsTo("update_build")
	if len(ups) == 0 || ups[0].Arg("session_id") != h.session(0).ID() {
		t.Errorf("the session id was not reported once: %v", ups)
	}
	if n := len(h.elk.CallsTo("submit_deliverable")); n != 0 {
		t.Errorf("a build submitted %d deliverables", n)
	}
	for _, c := range h.elk.CallsTo("report_progress") {
		if strings.Contains(c.Arg("body"), "Rein") {
			t.Errorf("a build report says Rein: %q", c.Arg("body"))
		}
	}
	if got := h.reports("turn_end"); got[0] != "Done for now" {
		t.Errorf("turn end body = %q", got[0])
	}
}

// askTurn is a turn that asks before installing and waits.
func askTurn(id string) adapter.Event {
	return adapter.Event{Kind: adapter.EventPermissionRequest, Permission: &adapter.PermissionRequest{
		ID: id, Tool: "Bash", Kind: "install", Summary: "npm install " + id}}
}

func TestBuildAskRoundTrip(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	h.startLoop(runner.Options{})
	s := h.session(0)

	for i, answer := range []map[string]any{
		{"step": 5, "kind": "answer", "body": "allow"},
		{"step": 7, "kind": "answer", "body": "deny"},
		{"step": 9, "kind": "retract", "body": ""},
		{"step": 11, "kind": "answer", "body": "something else"},
	} {
		id := "p" + string(rune('1'+i))
		if i > 0 {
			_ = s.Emit(askTurn(id))
		}
		waitFor(t, "ask "+id, func() bool { return len(h.reports("ask")) == i+1 })
		if got := h.reports("ask")[i]; got != "Install something this project needs.\n\nnpm install "+id {
			t.Errorf("ask body = %q", got)
		}
		b.push(map[string]any{"answer": answer})
		waitFor(t, "the answer to "+id, func() bool { return len(s.Responses()) == i+1 })
		r := s.Responses()[i]
		wantAllow := i == 0
		if r.ID != id || r.Allow != wantAllow || (!wantAllow && r.Reason != "Not now") {
			t.Errorf("response %d = %+v", i, r)
		}
	}
	// Each answer was read with the step its ask landed on.
	askSteps := map[float64]bool{}
	for _, c := range h.elk.CallsTo("run_inbox") {
		if v, ok := c.Args["ask_step"].(float64); ok && v > 0 {
			askSteps[v] = true
		}
	}
	if len(askSteps) != 4 {
		t.Errorf("ask steps polled = %v, want one per ask", askSteps)
	}
}

// An ask the agent withdraws (Stop while it waited) is retracted in Elk with
// report_progress kind retract, and no longer read for an answer.
func TestWithdrawnAskIsRetracted(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	_ = s.Emit(adapter.Event{Kind: adapter.EventPermissionRequest, Permission: &adapter.PermissionRequest{ID: "p1", Withdrawn: true}})
	waitFor(t, "the retract", func() bool { return len(h.reports("retract")) == 1 })
	n := len(h.elk.CallsTo("run_inbox"))
	waitFor(t, "a poll after the retract", func() bool { return len(h.elk.CallsTo("run_inbox")) > n+1 })
	calls := h.elk.CallsTo("run_inbox")
	if v, ok := calls[len(calls)-1].Args["ask_step"]; ok {
		t.Errorf("polling still passes ask_step %v after the retract", v)
	}
	if n := len(h.elk.CallsTo("ask_elk")); n != 0 {
		t.Errorf("retracted through ask_elk %d times; it reads only questions and gates", n)
	}
}

func TestAskTextIsRedacted(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event {
		return []adapter.Event{{Kind: adapter.EventPermissionRequest, Permission: &adapter.PermissionRequest{
			ID: "p1", Tool: "Bash", Kind: "network", Summary: "curl -H 'Authorization: " + token + "' https://x"}}}
	}
	h.startLoop(runner.Options{})
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	if got := h.reports("ask")[0]; strings.Contains(got, token) || !strings.Contains(got, "[redacted") {
		t.Errorf("ask body = %q", got)
	}
}

func TestOpenAskPausesStall(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	h.startLoop(runner.Options{StallAfter: 50 * time.Millisecond})
	s := h.session(0)
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	time.Sleep(300 * time.Millisecond)
	b.push(map[string]any{"answer": map[string]any{"step": 3, "kind": "answer", "body": "allow"}})
	waitFor(t, "the answer", func() bool { return len(s.Responses()) == 1 })
	if s.Interrupts() != 0 || len(h.agent.Sessions()) != 1 {
		t.Errorf("the open ask was treated as a stall: interrupts %d, sessions %d", s.Interrupts(), len(h.agent.Sessions()))
	}
}

// Review Focus 1: the Mac sleeps while an ask is open. After it wakes the ask
// is still there exactly once, and answering it lets Elk carry on.
func TestBuildAskSurvivesSleep(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	clock := &sleepClock{wall: time.Date(2026, 12, 3, 5, 20, 40, 0, time.UTC), awake: time.Hour}
	watch := power.NewSleepWatch(clock)
	h.startLoop(runner.Options{SleepWatch: watch})
	s := h.session(0)
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })

	watch.Observe()
	clock.sleep(20 * time.Minute)
	watch.Observe()
	time.Sleep(200 * time.Millisecond)

	b.push(map[string]any{"answer": map[string]any{"step": 3, "kind": "answer", "body": "allow"}})
	waitFor(t, "the answer", func() bool { return len(s.Responses()) == 1 })
	if n := len(h.reports("ask")); n != 1 {
		t.Errorf("asks posted = %d, want 1", n)
	}
}

func TestBuildStopTurn(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(in string) []adapter.Event {
		return []adapter.Event{{Kind: adapter.EventText, Text: "installing"}} // never ends by itself
	}
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the say", func() bool { return len(h.reports("say")) == 1 })
	b.push(map[string]any{"stop_turn": true})
	waitFor(t, "the stopped turn end", func() bool { return len(h.reports("turn_end")) == 1 })
	if got := h.reports("turn_end")[0]; got != "Stopped" {
		t.Errorf("turn end = %q", got)
	}
	if s.StopTurns() != 1 || s.Interrupts() != 0 {
		t.Errorf("stops %d, interrupts %d", s.StopTurns(), s.Interrupts())
	}
}

func TestBuildHoldsNoSlotBetweenTurns(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	assertion, starts, _ := countingAssertion()
	h.startLoop(runner.Options{Assertion: assertion, PollInterval: 20 * time.Millisecond, MaxConcurrent: 1})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	waitFor(t, "the power hold to go", func() bool { return !assertion.Held() })
	if *starts == 0 {
		t.Error("the turn held no power assertion")
	}
	// The machine's one slot is free between turns: an ordinary run claimed
	// now is driven and submitted while the build waits for its builder.
	var once sync.Once
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		once.Do(func() { reply = elktest.Reply{Text: order("run-2")} })
		return reply
	})
	waitFor(t, "an ordinary run submitted beside the idle build", func() bool {
		return len(h.elk.CallsTo("submit_deliverable")) == 1
	})
	b.push(comment("again"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	waitFor(t, "the power hold to go again", func() bool { return !assertion.Held() })
}

func TestBuildDropRemovesWorktreeKeepsBranch(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	record := filepath.Join(h.state(), "builds", "run-1.json")
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("no build record: %v", err)
	}
	b.push(map[string]any{"status": "cancelled"})
	waitFor(t, "the worktree removed", func() bool {
		h.wts.mu.Lock()
		defer h.wts.mu.Unlock()
		return len(h.wts.removed) == 1
	})
	if _, reaped := h.wts.counts(); reaped != 0 {
		t.Error("the build's worktree was reaped, which deletes its branch")
	}
	if s.Interrupts() == 0 {
		t.Error("the session was not ended")
	}
	waitFor(t, "the record deleted", func() bool { _, err := os.Stat(record); return os.IsNotExist(err) })
}

func writeRecord(t *testing.T, h *harness, wt string) {
	t.Helper()
	_ = os.MkdirAll(wt, 0o700)
	rec := map[string]any{"run_id": "run-1", "build_id": "bld-1", "session_id": "sess-1", "worktree_dir": wt,
		"branch": buildBranch, "repo": filepath.Join(filepath.Dir(h.cfg.WorkDir), "scout"), "base_sha": "abc",
		"queue": queue, "cursor": 4, "camp_instructions": "Ship small.", "first_prompt": "Add a dark mode toggle"}
	blob, _ := json.Marshal(rec)
	dir := filepath.Join(h.state(), "builds")
	_ = os.MkdirAll(dir, 0o700)
	if err := os.WriteFile(filepath.Join(dir, "run-1.json"), blob, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResumeBuildsAfterRestart(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	h.startLoop(runner.Options{})
	s := h.session(0)
	if sp := s.Spec(); sp.ResumeID != "sess-1" || sp.WorktreeDir != wt || !sp.Live {
		t.Fatalf("resume spec = resume %q dir %q live %v", sp.ResumeID, sp.WorktreeDir, sp.Live)
	}
	if sp := s.Spec(); !strings.Contains(sp.SystemPrompt, "## This camp\n\nShip small.") {
		t.Errorf("a resumed build lost its camp's instructions:\n%s", sp.SystemPrompt)
	}
	b.push(comment("carry on"))
	waitFor(t, "the message", func() bool { return len(s.Sent()) == 1 })
	if created, _ := h.wts.counts(); created != 0 {
		t.Error("a resumed build made a new worktree")
	}
	for _, c := range h.elk.CallsTo("run_inbox") {
		if c.Arg("run_id") != "run-1" {
			t.Errorf("inbox for %s", c.Arg("run_id"))
		}
	}
	if n := len(h.elk.CallsTo("submit_deliverable")); n != 0 {
		t.Errorf("a resumed build submitted %d deliverables", n)
	}
}

// Shutting down keeps the build: the worktree, its branch and the record
// stay for the next start, and nothing is handed back.
func TestBuildShutdownKeepsWorktreeAndRecord(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	stop := h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.state(), "builds", "run-1.json")); err != nil {
		t.Errorf("the record is gone: %v", err)
	}
	h.wts.mu.Lock()
	defer h.wts.mu.Unlock()
	if len(h.wts.reaped)+len(h.wts.removed) != 0 {
		t.Error("shutdown removed the build's worktree")
	}
	if n := len(h.elk.CallsTo("submit_deliverable")); n != 0 {
		t.Errorf("shutdown submitted %d", n)
	}
}

func TestDeadSessionResumesOnNextMessage(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	first := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	first.End(errors.New("claude crashed"))
	b.push(comment("still there?"))
	second := h.session(1)
	if sp := second.Spec(); sp.ResumeID != first.ID() {
		t.Errorf("resume id = %q, want the first session's %q", sp.ResumeID, first.ID())
	}
	waitFor(t, "the message in the resumed session", func() bool { return len(second.Sent()) == 1 })
}

func TestNonBuildRunUnchanged(t *testing.T) {
	h := newHarness(t)
	h.elk.Text("claim_run", order("run-1"))
	if err := h.run(runner.Options{}); err != nil {
		t.Fatalf("%v\nlog:\n%s", err, h.log)
	}
	if h.agent.Specs()[0].Live {
		t.Error("an ordinary run was started live")
	}
	if got := h.submitted().Arg("status"); got != "ready" {
		t.Errorf("submitted %q, want ready", got)
	}
}

// Review Focus 4: the subscription limit runs out mid-turn. The build says
// when it resets and offers Try again; Rein neither resumes nor calls it
// crashed, and the next turn clears it.
func TestLimitTurnSetsTroubleNotCrash(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	until := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	first := true
	h.agent.Turn = func(string) []adapter.Event {
		if first {
			first = false
			return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{LimitUntil: until}}}
		}
		return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
	}
	h.startLoop(runner.Options{})
	waitFor(t, "the limit", func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("trouble") == "limit" {
				return c.Arg("trouble_until") == until.UTC().Format(time.RFC3339)
			}
		}
		return false
	})
	want := "Your usage limit resets at " + until.Local().Format("3:04 PM") + "."
	if got := h.reports("turn_end"); len(got) != 1 || got[0] != want {
		t.Errorf("turn end = %q, want %q", got, want)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(h.agent.Sessions()); n != 1 {
		t.Errorf("sessions = %d; a limit is not a crash to resume from", n)
	}
	for _, c := range h.elk.CallsTo("update_build") {
		if c.Arg("trouble") == "crashed" {
			t.Error("a limit was reported as a crash")
		}
	}
	b.push(comment("Carry on."))
	waitFor(t, "trouble cleared by the next turn", func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if v, ok := c.Args["trouble"]; ok && v == nil {
				return true
			}
		}
		return false
	})
}

// A turn the provider refused for its rate shows the provider's words and
// sets the limit trouble with no reset time, never no_key; a turn that failed
// otherwise shows its words and sets no trouble (fix round 1, Important 5).
func TestARateLimitedOrFailedTurnShowsItsWords(t *testing.T) {
	for _, c := range []struct {
		te      adapter.TurnEnd
		trouble string
	}{
		{adapter.TurnEnd{Text: "Rate limit exceeded. Try again later.", RateLimited: true}, "limit"},
		{adapter.TurnEnd{Text: "Internal error", Failed: true}, ""},
	} {
		t.Run(c.te.Text, func(t *testing.T) { rateLimitedOrFailed(t, c.te, c.trouble) })
	}
}

func rateLimitedOrFailed(t *testing.T, te adapter.TurnEnd, trouble string) {
	{
		h := newHarness(t)
		h.buildElk(nil)
		h.agent.Turn = func(string) []adapter.Event {
			return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &te}}
		}
		h.startLoop(runner.Options{})
		waitFor(t, "the turn end", func() bool { return len(h.reports("turn_end")) == 1 })
		if got := h.reports("turn_end"); got[0] != te.Text {
			t.Errorf("turn end = %q, want the provider's words %q", got[0], te.Text)
		}
		time.Sleep(50 * time.Millisecond)
		var troubles []string
		for _, call := range h.elk.CallsTo("update_build") {
			if v, ok := call.Args["trouble"]; ok && v != nil {
				troubles = append(troubles, call.Arg("trouble"))
				if call.Arg("trouble_until") != "" {
					t.Errorf("%q: a reset time nobody gave: %q", te.Text, call.Arg("trouble_until"))
				}
			}
		}
		if trouble == "" && len(troubles) > 0 || trouble != "" && (len(troubles) != 1 || troubles[0] != trouble) {
			t.Errorf("%q: troubles %v, want %q", te.Text, troubles, trouble)
		}
	}
}

func TestCrashAfterFailedResumeSetsCrashed(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	h.agent.StartErr = errors.New("claude will not start")
	s.End(errors.New("claude crashed"))
	waitFor(t, "crashed", func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("trouble") == "crashed" {
				return true
			}
		}
		return false
	})
}

// A message sent mid-turn goes in at once (a steer). Claude answers it as a
// turn of its own after the first ends; the driver follows it as a turn.
func TestBuildSteerMidTurn(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	assertion, _, _ := countingAssertion()
	h.agent.Turn = func(in string) []adapter.Event {
		if strings.Contains(in, "steer") {
			return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}},
				{Kind: adapter.EventText, Text: "on the steer"}, {Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
		}
		return []adapter.Event{{Kind: adapter.EventText, Text: "working"}}
	}
	h.startLoop(runner.Options{Assertion: assertion})
	s := h.session(0)
	waitFor(t, "the first say", func() bool { return len(h.reports("say")) == 1 })
	b.push(comment("steer: keep it short"))
	waitFor(t, "two turn ends", func() bool { return len(h.reports("turn_end")) == 2 })
	if got := h.reports("say"); len(got) != 2 || got[1] != "on the steer" {
		t.Errorf("says = %q", got)
	}
	if len(s.Sent()) != 1 {
		t.Errorf("sent = %q", s.Sent())
	}
	waitFor(t, "the power hold to go", func() bool { return !assertion.Held() })
}

// A comment Elk hands back on a report reply, not on run_inbox, still
// reaches the session.
func TestBuildTakesCommentsFromReportReplies(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	var once sync.Once
	h.elk.Handle("report_progress", func(args map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: "Progress recorded on `run-1`. Lease refreshed."}
		if args["kind"] == "say" {
			once.Do(func() { reply.Text += "\n" + commentBlock })
		}
		return reply
	})
	h.agent.Turn = func(in string) []adapter.Event { return []adapter.Event{{Kind: adapter.EventText, Text: "working"}} }
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the comment in the session", func() bool { return len(s.Sent()) == 1 })
}

// A build dropped while this Mac was off ends at the next start: its
// worktree goes, its branch and nothing else stays.
func TestResumeOfADroppedBuildEndsIt(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	writeRecord(t, h, filepath.Join(t.TempDir(), "wt"))
	b.push(map[string]any{"status": "cancelled"})
	h.startLoop(runner.Options{})
	waitFor(t, "the worktree removed", func() bool {
		h.wts.mu.Lock()
		defer h.wts.mu.Unlock()
		return len(h.wts.removed) == 1
	})
	waitFor(t, "the record deleted", func() bool {
		_, err := os.Stat(filepath.Join(h.state(), "builds", "run-1.json"))
		return os.IsNotExist(err)
	})
}

// The session id is the agent's own, whatever its shape: Claude is handed a
// UUID with --session-id, and Rein reports what the session says it is.
func TestBuildReportsTheSessionsOwnID(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Result.SessionID = "thread_not-a-uuid"
	h.startLoop(runner.Options{})
	waitFor(t, "the session id", func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("session_id") == "thread_not-a-uuid" {
				return true
			}
		}
		return false
	})
	if minted := h.agent.Specs()[0].SessionID; len(minted) != 36 {
		t.Errorf("claude was not handed a UUID: %q", minted)
	}
}

// A first start that failed leaves no session: the next message (Try again's
// "Carry on.") starts one with the builder's sentence first, never instead
// of it, and keeps doing so until a session is established.
func TestFailedFirstStartRetriesFreshWithTheSentence(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.StartErr = errors.New("claude is not signed in")
	h.startLoop(runner.Options{})
	waitFor(t, "the failed start", func() bool { return len(h.reports("turn_end")) == 1 })
	b.push(comment("Carry on."))
	waitFor(t, "the second failure", func() bool { return len(h.reports("turn_end")) == 2 })
	h.agent.StartErr = nil
	b.push(comment("Carry on."))
	s := h.session(0)
	if sp := s.Spec(); sp.ResumeID != "" || !strings.Contains(sp.Prompt, "Claimed Elk run") {
		t.Fatalf("retry = resume %q prompt %q, want a fresh start on the sentence", sp.ResumeID, sp.Prompt)
	}
	waitFor(t, "Carry on. after the sentence", func() bool {
		sent := s.Sent()
		return len(sent) == 1 && strings.Contains(sent[0], "Carry on.")
	})
}

// A resume of a session the agent no longer has starts a new one in the same
// worktree, sentence first, and says so on the build.
func TestMissingSessionStartsANewOne(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	h.startLoop(runner.Options{})
	h.session(0).End(fmt.Errorf("%w: gone", adapter.ErrSessionNotFound))
	b.push(comment("Use the system setting"))
	fresh := h.session(1)
	if sp := fresh.Spec(); sp.ResumeID != "" || sp.Prompt != "Add a dark mode toggle" || sp.WorktreeDir != wt {
		t.Fatalf("fallback = resume %q prompt %q dir %q", sp.ResumeID, sp.Prompt, sp.WorktreeDir)
	}
	waitFor(t, "the message after the sentence", func() bool { return len(fresh.Sent()) == 1 })
	waitFor(t, "the note", func() bool {
		for _, body := range h.reports("turn_end") {
			if body == "Started a new session; the earlier conversation is in the build." {
				return true
			}
		}
		return false
	})
	if n := len(h.agent.Sessions()); n != 2 {
		t.Errorf("sessions = %d, want the dead resume and one fresh start", n)
	}
}

// A session that dies as it starts is resumed once, not for ever: the
// second death reports crashed and waits for the builder.
func TestResumeCrashLoopStopsAfterOneResume(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	s.End(errors.New("claude crashed"))
	deadline := time.Now().Add(time.Second)
	ended := 1
	for time.Now().Before(deadline) {
		ss := h.agent.Sessions()
		for ; ended < len(ss); ended++ {
			ss[ended].End(errors.New("claude crashed again"))
		}
		time.Sleep(time.Millisecond)
	}
	if n := len(h.agent.Sessions()); n != 2 {
		t.Fatalf("sessions started in 1s of crashing: %d, want the first and one resume", n)
	}
	crashed := func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("trouble") == "crashed" {
				return true
			}
		}
		return false
	}
	waitFor(t, "crashed", crashed)
	// The builder's next message tries again.
	b.push(comment("Carry on."))
	waitFor(t, "a resume for the message", func() bool { return len(h.agent.Sessions()) == 3 })
}

// liveless is an agent whose adapter cannot keep a session open.
type liveless struct{ adapter.Adapter }

func TestBuildRefusesAnAgentWithoutLiveSessions(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	adapter.Unregister(kind)
	if err := adapter.Register(liveless{h.agent}); err != nil {
		t.Fatal(err)
	}
	h.startLoop(runner.Options{})
	waitFor(t, "the refusal", func() bool { return len(h.reports("turn_end")) == 1 })
	if got := h.reports("turn_end")[0]; strings.Contains(got, "Rein") || got == "" {
		t.Errorf("refusal = %q", got)
	}
	if n := len(h.agent.Sessions()); n != 0 {
		t.Errorf("sessions = %d, want none", n)
	}
	waitFor(t, "crashed", func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("trouble") == "crashed" {
				return true
			}
		}
		return false
	})
}

// An upgrade restart does not wait for a builder who may never answer: an
// open turn is stopped, its ask retracted, its slot and power hold given
// back, and the build is left in its record for the new Rein to resume.
func TestUpgradeDuringATurnLeavesTheBuildForTheNextStart(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	assertion, _, _ := countingAssertion()
	r, stop := h.startRunner(runner.Options{Assertion: assertion})
	s := h.session(0)
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	r.DrainForTest("test: a newer Rein is installed")
	// The loop ends by itself; stop only collects what Run returned.
	waitFor(t, "the build to let go", func() bool { return !assertion.Held() && len(h.reports("retract")) == 1 })
	if err := stop(); !errors.Is(err, runner.ErrRestartForUpgrade) {
		t.Fatalf("Run returned %v, want the restart", err)
	}
	if s.StopTurns() != 1 {
		t.Errorf("stops = %d, want the turn stopped", s.StopTurns())
	}
	if assertion.Held() {
		t.Error("the power hold outlived the build's loop")
	}
	blob, err := os.ReadFile(filepath.Join(h.state(), "builds", "run-1.json"))
	if err != nil || !strings.Contains(string(blob), `"in_turn": true`) {
		t.Errorf("record = %s (%v), want the build kept with its turn open", blob, err)
	}
}

// While the builder thinks about an ask, the turn holds no slot: an
// ordinary run claimed meanwhile is driven and submitted.
func TestOpenAskGivesTheSlotBack(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	h.startLoop(runner.Options{PollInterval: 20 * time.Millisecond, MaxConcurrent: 1})
	s := h.session(0)
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	var once sync.Once
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		once.Do(func() { reply = elktest.Reply{Text: order("run-2")} })
		return reply
	})
	waitFor(t, "an ordinary run submitted beside the open ask", func() bool {
		return len(h.elk.CallsTo("submit_deliverable")) == 1
	})
	b.push(map[string]any{"answer": map[string]any{"kind": "answer", "body": "allow"}})
	waitFor(t, "the answer", func() bool { return len(s.Responses()) == 1 })
}

// A record that says an ask was open is retracted on resume, whatever step
// it holds.
func TestResumeRetractsAnOpenAskWithNoStep(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	blob = []byte(strings.Replace(string(blob), `"queue"`, `"open_ask":true,"queue"`, 1))
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	h.startLoop(runner.Options{})
	waitFor(t, "the retract", func() bool { return len(h.reports("retract")) == 1 })
}

// A build re-issued under a new run id shares its folder with the new run.
// The old run's record, resumed and found cancelled, must not take the
// folder the new run is using.
func TestSupersededRunKeepsTheSharedBuildFolder(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	newer := map[string]any{"run_id": "run-2", "build_id": "bld-1", "session_id": "sess-1", "worktree_dir": wt,
		"branch": buildBranch, "queue": "another-queue"}
	blob, _ := json.Marshal(newer)
	if err := os.WriteFile(filepath.Join(h.state(), "builds", "run-2.json"), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	b.push(map[string]any{"status": "cancelled"})
	h.startLoop(runner.Options{})
	waitFor(t, "the old record gone", func() bool {
		_, err := os.Stat(filepath.Join(h.state(), "builds", "run-1.json"))
		return os.IsNotExist(err)
	})
	h.wts.mu.Lock()
	defer h.wts.mu.Unlock()
	if len(h.wts.removed) != 0 {
		t.Error("the old run removed the folder the new run uses")
	}
}

// Only a drop (cancelled) removes a build's folder; a run that ended some
// other way leaves it, since nobody said the build is over.
func TestABuildEndedOtherwiseKeepsItsFolder(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	writeRecord(t, h, filepath.Join(t.TempDir(), "wt"))
	b.push(map[string]any{"status": "failed"})
	h.startLoop(runner.Options{})
	waitFor(t, "the record gone", func() bool {
		_, err := os.Stat(filepath.Join(h.state(), "builds", "run-1.json"))
		return os.IsNotExist(err)
	})
	h.wts.mu.Lock()
	defer h.wts.mu.Unlock()
	if len(h.wts.removed) != 0 {
		t.Error("a build that was not dropped lost its folder")
	}
}

// A build waiting for a slot does not hold up an upgrade restart: the wait
// ends with the drain, and the build lets go.
func TestUpgradeEndsABuildsWaitForASlot(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
	r, stop := h.startRunner(runner.Options{PollInterval: 20 * time.Millisecond, MaxConcurrent: 1})
	defer func() { _ = stop() }()
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	// An ordinary run takes the one slot the open ask gave back, and keeps it.
	h.agent.Delay = 3 * time.Second
	var once sync.Once
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		once.Do(func() { reply = elktest.Reply{Text: order("run-2")} })
		return reply
	})
	waitFor(t, "the ordinary run", func() bool { return len(h.agent.Sessions()) == 2 })
	b.push(map[string]any{"answer": map[string]any{"kind": "answer", "body": "allow"}})
	// The build takes the answer and waits for the slot.
	waitFor(t, "the answer taken", func() bool {
		for _, c := range h.elk.CallsTo("run_inbox") {
			if v, _ := c.Args["ask_step"].(float64); v > 0 {
				return true
			}
		}
		return false
	})
	time.Sleep(1500 * time.Millisecond)
	r.DrainForTest("test: a newer Rein is installed")
	deadline := time.Now().Add(2 * time.Second)
	for len(h.reports("retract")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(h.reports("retract")) == 0 {
		t.Fatal("the build kept waiting for a slot through the drain")
	}
	if n := len(h.session(0).Responses()); n != 0 {
		t.Errorf("the answer was delivered (%d) while the ordinary run held the slot", n)
	}
}

// Continue after Drop: a new run on the same build, its record gone with the
// old run. The claim's session id resumes the same conversation in the
// build's own folder.
func TestContinueAfterDropResumesSameSession(t *testing.T) {
	h := newHarness(t)
	h.buildElk("sess-1")
	h.startLoop(runner.Options{})
	s := h.session(0)
	if sp := s.Spec(); sp.ResumeID != "sess-1" || sp.WorktreeDir != filepath.Join(h.wts.root, "bld-1") {
		t.Errorf("continue = resume %q dir %q, want sess-1 in the build's folder", sp.ResumeID, sp.WorktreeDir)
	}
}

// A merged pull request ends the build's run as done: the build is over,
// like a drop, so its folder goes and its branch stays.
func TestMergedBuildEndsLikeADrop(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.push(map[string]any{"status": "done"})
	waitFor(t, "the worktree removed", func() bool {
		h.wts.mu.Lock()
		defer h.wts.mu.Unlock()
		return len(h.wts.removed) == 1 && len(h.wts.stopped) == 1
	})
}

// Sprint 1b: Add a goal.

const goalText = "The settings page has dark mode and the tests pass"

func goalCheck(note string) adapter.Event {
	return adapter.Event{Kind: adapter.EventGoalCheck, GoalCheck: &adapter.GoalCheck{Note: note}}
}

func goalTurnEnd(goal string) adapter.Event {
	return adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Goal: goal}}
}

// goalStates is every goal_state update_build sent.
func (h *harness) goalStates() []string {
	var out []string
	for _, c := range h.elk.CallsTo("update_build") {
		if v := c.Arg("goal_state"); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// onGoal scripts the goal's turn; every other message ends its turn at once.
func onGoal(evs ...adapter.Event) func(string) []adapter.Event {
	return func(in string) []adapter.Event {
		if strings.HasPrefix(in, "/goal ") {
			return evs
		}
		return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
	}
}

func TestGoalFromInboxStartsATurn(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	assertion, _, _ := countingAssertion()
	h.agent.Turn = onGoal(adapter.Event{Kind: adapter.EventText, Text: "working on it"})
	h.startLoop(runner.Options{Assertion: assertion})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	s := h.session(0)
	waitFor(t, "the goal set", func() bool { return len(s.Goals()) == 1 })
	if got := s.Goals()[0]; got != goalText {
		t.Errorf("goal = %q", got)
	}
	waitFor(t, "working", func() bool { return slices.Contains(h.goalStates(), "working") })
	if !assertion.Held() {
		t.Error("the goal's turn holds no power assertion")
	}
	waitFor(t, "a poll passing the new revision", func() bool {
		calls := h.elk.CallsTo("run_inbox")
		return calls[len(calls)-1].Args["goal_rev"] == float64(1)
	})
	if n := len(s.Goals()); n != 1 {
		t.Errorf("the goal was set %d times", n)
	}
}

func TestGoalChecksRelay(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal(goalCheck("two tests fail"), goalCheck("token: "+token), goalTurnEnd("met"))
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	waitFor(t, "the goal's end", func() bool { return len(h.reports("turn_end")) == 2 })
	got := h.reports("goal_check")
	if len(got) != 2 || got[0] != "two tests fail" || strings.Contains(got[1], token) {
		t.Errorf("goal checks = %q, want both, the second redacted", got)
	}
}

func TestGoalMetSetsMet(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal(goalCheck("not yet"), goalTurnEnd("met"))
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	waitFor(t, "the goal's end", func() bool { return len(h.reports("turn_end")) == 2 })
	if got := h.reports("turn_end")[1]; got != "Goal met" {
		t.Errorf("turn end = %q", got)
	}
	waitFor(t, "met", func() bool { return slices.Contains(h.goalStates(), "met") })
	if n := h.session(0).Clears(); n != 0 {
		t.Errorf("a met goal was cleared %d times", n)
	}
}

// Review Focus 3: a goal that never converges stops after 25 checks, once,
// with the cap's sentence as its one turn end.
func TestGoalCapStopsAndClears(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	var evs []adapter.Event
	for i := 0; i < 30; i++ {
		evs = append(evs, goalCheck(fmt.Sprintf("check %d", i)))
	}
	h.agent.Turn = onGoal(evs...)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	waitFor(t, "the cap", func() bool { return len(h.reports("turn_end")) == 2 })
	if got := h.reports("turn_end")[1]; got != "Stopped after 25 checks on the goal." {
		t.Errorf("turn end = %q", got)
	}
	time.Sleep(100 * time.Millisecond)
	if n := h.session(0).Clears(); n != 1 {
		t.Errorf("clears = %d, want 1", n)
	}
	if n := len(h.reports("goal_check")); n != 25 {
		t.Errorf("checks relayed = %d, want 25", n)
	}
	if n := len(h.reports("turn_end")); n != 2 {
		t.Errorf("turn ends = %q, want the cap's alone", h.reports("turn_end"))
	}
	if states := h.goalStates(); states[len(states)-1] != "stopped" {
		t.Errorf("goal states = %q", states)
	}
}

// Review Focus 3: a model that never tries to stop writes no checks; the
// time cap bounds it, counted on the awake clock while the turn works.
func TestGoalTimeCapBoundsANonStopper(t *testing.T) {
	clock := &sleepClock{wall: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), awake: time.Hour}
	t.Cleanup(runner.SetBuildClock(clock))
	old := *runner.BuildTick
	*runner.BuildTick = 10 * time.Millisecond
	t.Cleanup(func() { *runner.BuildTick = old })
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal(adapter.Event{Kind: adapter.EventText, Text: "still going"})
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	waitFor(t, "working", func() bool { return slices.Contains(h.goalStates(), "working") })
	clock.mu.Lock()
	clock.awake += 2*time.Hour + time.Minute
	clock.mu.Unlock()
	waitFor(t, "the cap", func() bool { return len(h.reports("turn_end")) == 2 })
	if got := h.reports("turn_end")[1]; got != "Stopped after 2 hours on the goal." {
		t.Errorf("turn end = %q", got)
	}
	if n := h.session(0).Clears(); n != 1 {
		t.Errorf("clears = %d, want 1", n)
	}
}

// An ask during a goal holds the turn like any other; the answer lets the
// goal go on, and nothing restarts it.
func TestGoalAskWaitsWithoutRestarting(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal(askTurn("p1"))
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
	b.push(map[string]any{"answer": map[string]any{"kind": "answer", "body": "allow"}})
	s := h.session(0)
	waitFor(t, "the answer", func() bool { return len(s.Responses()) == 1 })
	if len(s.Goals()) != 1 || s.Clears() != 0 || len(h.agent.Sessions()) != 1 {
		t.Errorf("goals %q clears %d sessions %d", s.Goals(), s.Clears(), len(h.agent.Sessions()))
	}
}

func TestEmptyGoalClears(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal(adapter.Event{Kind: adapter.EventText, Text: "working"})
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	s := h.session(0)
	waitFor(t, "the goal set", func() bool { return len(s.Goals()) == 1 })
	b.setGoal(2, "")
	waitFor(t, "the goal cleared", func() bool { return s.Clears() == 1 })
	if len(s.Goals()) != 1 {
		t.Errorf("goals = %q", s.Goals())
	}
}

// A goal still set when its turn ends (a Stop, a limit) is stopped in Elk
// and cleared in the session, so the next message does not pick it up again.
func TestGoalLeftOpenIsStoppedAndCleared(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal(goalTurnEnd("open"))
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.setGoal(1, goalText)
	waitFor(t, "the goal's end", func() bool { return len(h.reports("turn_end")) == 2 })
	waitFor(t, "stopped", func() bool { return slices.Contains(h.goalStates(), "stopped") })
	waitFor(t, "the clear", func() bool { return h.session(0).Clears() == 1 })
	if got := h.reports("turn_end")[1]; got != "Done for now" {
		t.Errorf("turn end = %q", got)
	}
}

// Sprint 1b: Ship.

const prURL = "https://github.com/elk-work/elk-v2-dummy/pull/7"

// fakeShip records each ship and opens prURL.
type fakeShip struct {
	mu    sync.Mutex
	calls []string
	gate  chan struct{}
	// head is the sha each ship pushes, "sha-1" unless a test moves it.
	head string
	// problem, when set, is every ship's refusal instead of a pull request.
	problem string
}

func (f *fakeShip) install(t *testing.T) {
	t.Cleanup(runner.SetShip(func(branch, title, actionID string) (string, string, string) {
		f.mu.Lock()
		f.calls = append(f.calls, branch+" "+actionID)
		gate, head, problem := f.gate, orSHA(f.head), f.problem
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		if problem != "" {
			return "", problem, ""
		}
		return prURL, "", head
	}))
}

func orSHA(s string) string {
	if s == "" {
		return "sha-1"
	}
	return s
}

func (f *fakeShip) setHead(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head = sha
}

func (f *fakeShip) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestInboxShipWaitsForTurnEnd(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{{Kind: adapter.EventText, Text: "working"}} }
	h.startLoop(runner.Options{})
	waitFor(t, "the say", func() bool { return len(h.reports("say")) == 1 })
	b.requestShip()
	time.Sleep(300 * time.Millisecond)
	if ship.n() != 0 {
		t.Fatal("shipped mid-turn")
	}
	_ = h.session(0).Emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}})
	waitFor(t, "the ship", func() bool { return ship.n() == 1 })
	waitFor(t, "the pull request on the build", func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("pr_url") == prURL {
				return true
			}
		}
		return false
	})
	waitFor(t, "the step", func() bool { return slices.Contains(h.reports("step"), "Opened a pull request: "+prURL) })
	time.Sleep(200 * time.Millisecond)
	if n := ship.n(); n != 1 {
		t.Errorf("shipped %d times", n)
	}
	if ship.calls[0] != buildBranch+" act-1" {
		t.Errorf("ship = %q", ship.calls[0])
	}
}

func TestMessageBeforeTurnEndDropsShip(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(in string) []adapter.Event {
		if strings.Contains(in, "one more thing") {
			return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
		}
		return []adapter.Event{{Kind: adapter.EventText, Text: "working"}}
	}
	h.startLoop(runner.Options{})
	waitFor(t, "the say", func() bool { return len(h.reports("say")) == 1 })
	b.requestShip()
	time.Sleep(100 * time.Millisecond)
	b.push(comment("one more thing"))
	waitFor(t, "the turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	time.Sleep(300 * time.Millisecond)
	if n := ship.n(); n != 0 {
		t.Errorf("shipped %d times after a message cancelled it", n)
	}
}

// Every confirmed Ship says how it went, in the build and in the log: a
// refused ship tapped again posts its problem again (2026-12-14, a repository
// with no origin: the second tap showed nothing and Ship came straight back).
func TestEveryShipSaysItsProblem(t *testing.T) {
	const problem = "This repository has no remote named origin, so Elk can't push it."
	ship := &fakeShip{problem: problem}
	ship.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	stop := h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.requestShip()
	waitFor(t, "the first problem", func() bool { return countOf(h.reports("step"), problem) == 1 })
	b.requestShip()
	waitFor(t, "the second problem", func() bool { return countOf(h.reports("step"), problem) == 2 })
	_ = stop()
	if n := strings.Count(h.log.String(), problem); n != 2 {
		t.Errorf("logged the problem %d times, want 2:\n%s", n, h.log)
	}
}

func countOf(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

// fakeMerge stands in for gh pr merge.
type fakeMerge struct {
	mu    sync.Mutex
	calls []string
	// problem, when set, is every merge's refusal.
	problem string
}

func (f *fakeMerge) install(t *testing.T) {
	t.Cleanup(runner.SetMerge(func(branch string) (bool, string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, branch)
		return f.problem == "", f.problem
	}))
}

func (f *fakeMerge) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func mergeDones(h *harness) int {
	n := 0
	for _, c := range h.elk.CallsTo("update_build") {
		if c.Args["merge_done"] == true {
			n++
		}
	}
	return n
}

// Merge (scout 1014) waits for the turn to end, merges the build's branch
// once, and ends the request; the merge itself is GitHub's to report, so
// nothing is posted for it.
func TestInboxMergeWaitsForTurnEndAndEndsTheRequest(t *testing.T) {
	merge := &fakeMerge{}
	merge.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{{Kind: adapter.EventText, Text: "working"}} }
	h.startLoop(runner.Options{})
	waitFor(t, "the say", func() bool { return len(h.reports("say")) == 1 })
	b.requestMerge()
	time.Sleep(300 * time.Millisecond)
	if merge.n() != 0 {
		t.Fatal("merged mid-turn")
	}
	_ = h.session(0).Emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}})
	waitFor(t, "the merge", func() bool { return merge.n() == 1 })
	waitFor(t, "merge_done", func() bool { return mergeDones(h) == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := merge.n(); n != 1 {
		t.Errorf("merged %d times", n)
	}
	if merge.calls[0] != buildBranch {
		t.Errorf("merged %q, want the build's branch", merge.calls[0])
	}
	for _, c := range h.elk.CallsTo("update_build") {
		if c.Args["pr_url"] != nil || c.Args["ship_done"] != nil {
			t.Errorf("the merge recorded more than merge_done: %v", c.Args)
		}
	}
}

// A refused merge says GitHub's reason, every time, and still ends the
// request.
func TestEveryRefusedMergeSaysWhy(t *testing.T) {
	const problem = "GitHub didn't merge the pull request: Pull request o/r#7 is not mergeable: the base branch policy prohibits the merge."
	merge := &fakeMerge{problem: problem}
	merge.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.requestMerge()
	waitFor(t, "the first reason", func() bool { return countOf(h.reports("step"), problem) == 1 })
	waitFor(t, "the first merge_done", func() bool { return mergeDones(h) == 1 })
	b.requestMerge()
	waitFor(t, "the second reason", func() bool { return countOf(h.reports("step"), problem) == 2 })
	waitFor(t, "the second merge_done", func() bool { return mergeDones(h) == 2 })
}

// Nothing merges without merge: true — not a build's end of turn, and not a
// Ship.
func TestNoMergeWithoutTheRequest(t *testing.T) {
	merge := &fakeMerge{}
	merge.install(t)
	ship := &fakeShip{}
	ship.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.requestShip()
	waitFor(t, "the ship", func() bool { return ship.n() == 1 })
	time.Sleep(300 * time.Millisecond)
	if n := merge.n(); n != 0 {
		t.Errorf("merged %d times with no Merge", n)
	}
	if n := mergeDones(h); n != 0 {
		t.Errorf("merge_done sent %d times with no Merge", n)
	}
}

// A message in the same reply as the Merge drops it, as it drops a Ship.
func TestMessageDropsMerge(t *testing.T) {
	merge := &fakeMerge{}
	merge.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(in string) []adapter.Event {
		if strings.Contains(in, "one more thing") {
			return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
		}
		return []adapter.Event{{Kind: adapter.EventText, Text: "working"}}
	}
	h.startLoop(runner.Options{})
	waitFor(t, "the say", func() bool { return len(h.reports("say")) == 1 })
	b.requestMerge()
	time.Sleep(100 * time.Millisecond)
	b.push(comment("one more thing"))
	waitFor(t, "the turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	time.Sleep(300 * time.Millisecond)
	if n := merge.n(); n != 0 {
		t.Errorf("merged %d times after a message cancelled it", n)
	}
}

// Ship holds no slot: an ordinary run is driven and submitted while a ship
// is under way.
func TestShipDoesNotTakeASlot(t *testing.T) {
	ship := &fakeShip{gate: make(chan struct{})}
	ship.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{PollInterval: 20 * time.Millisecond, MaxConcurrent: 1})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.requestShip()
	waitFor(t, "the ship under way", func() bool { return ship.n() == 1 })
	var once sync.Once
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		once.Do(func() { reply = elktest.Reply{Text: order("run-2")} })
		return reply
	})
	waitFor(t, "an ordinary run submitted beside the ship", func() bool {
		return len(h.elk.CallsTo("submit_deliverable")) == 1
	})
	close(ship.gate)
}

// A build resumed from a 1a record still knows its task for Closes elk:.
func TestShipFromARecordKnowsItsTask(t *testing.T) {
	ship := &fakeShip{}
	ship.install(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	blob = []byte(strings.Replace(string(blob), `"Add a dark mode toggle"`, `"Claimed Elk run `+"`run-1`"+`\n**Action id:** `+"`act-9`"+`\n"`, 1))
	_ = os.WriteFile(path, blob, 0o600)
	h.startLoop(runner.Options{})
	h.session(0)
	b.requestShip()
	waitFor(t, "the ship", func() bool { return ship.n() == 1 })
	if ship.calls[0] != buildBranch+" act-9" {
		t.Errorf("ship = %q", ship.calls[0])
	}
}

// A goal in the record when the build resumes is stopped, and cleared in the
// resumed session before anything else, which may still hold it.
func TestResumeClearsAStaleGoal(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	writeRecord(t, h, filepath.Join(t.TempDir(), "wt"))
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	_ = os.WriteFile(path, []byte(strings.Replace(string(blob), `"queue"`, `"goal":"tests pass","goal_rev":3,"queue"`, 1)), 0o600)
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the clear", func() bool { return s.Clears() == 1 })
	waitFor(t, "stopped", func() bool { return slices.Contains(h.goalStates(), "stopped") })
	if len(s.Sent()) != 0 {
		t.Errorf("something reached the session before the clear: %q", s.Sent())
	}
}

// Sprint 2: a build's tasks and its two Elk tools.

// A task title naming another repository does not move the build.
func TestBuildRepositoryIgnoresWorkOrderText(t *testing.T) {
	h := newHarness(t)
	h.cfg.Repos["other"] = filepath.Join(t.TempDir(), "other")
	h.buildElk(nil)
	var once sync.Once
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		reply := elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		once.Do(func() {
			reply = elktest.Reply{Text: order("run-1") + "repo: other\nhttps://github.com/elk-work/other\n", Structured: map[string]any{
				"run_id": "run-1", "build": map[string]any{"id": "bld-1", "branch": buildBranch, "repository": "scout"}}}
		})
		return reply
	})
	h.startLoop(runner.Options{})
	h.session(0)
	if got := h.wts.lastRequest().Repo; got != h.cfg.Repos["scout"] {
		t.Errorf("repo = %q, want the build's own %q", got, h.cfg.Repos["scout"])
	}
}

// A queue with no Elk connector still runs its builds, without the tools.
func TestBuildWithoutConnectorConfigStarts(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if sp := h.agent.Specs()[0]; len(sp.MCPServers) != 0 {
		t.Errorf("servers = %v, want none", sp.MCPServers)
	}
}

// The task list goes with every message to a session that has not seen it:
// a resumed one, or after the list changed.
func TestTaskListReachesAResumedSession(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	blob = []byte(strings.Replace(string(blob), `"queue"`, `"tasks":[{"id":"act-7","ref":"#7","title":"Dark mode toggle","state":"active"},`+
		`{"id":"act-8","ref":"#8","title":"System default","state":"todo"}],"queue"`, 1))
	_ = os.WriteFile(path, blob, 0o600)
	h.startLoop(runner.Options{})
	s := h.session(0)
	b.push(comment("carry on"))
	waitFor(t, "the message", func() bool { return len(s.Sent()) == 1 })
	got := s.Sent()[0]
	for _, want := range []string{"## Tasks in this build", "- #7 Dark mode toggle (task id act-7) ← now",
		"- #8 System default (task id act-8)", "call finish_build_task"} {
		if !strings.Contains(got, want) {
			t.Errorf("message lacks %q:\n%s", want, got)
		}
	}
	b.push(comment("and again"))
	waitFor(t, "the second message", func() bool { return len(s.Sent()) == 2 })
	if strings.Contains(s.Sent()[1], "## Tasks in this build") {
		t.Error("an unchanged list was sent again")
	}
}

// set_build_steps reaches Elk only as the pair on Rein's next report for the
// build's own run, whatever run the session names; the call itself never does.
func TestBuildStepsRideTheNextReport(t *testing.T) {
	h := connectorHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	srv, _ := h.agent.Specs()[0].MCPServers[adapter.RunConnectorName].(map[string]any)
	url, _ := srv["url"].(string)
	call := func(args string) string {
		resp, err := http.Post(url, "application/json", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_build_steps","arguments":`+args+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	if body := call(`{"done":0,"total":1000}`); !strings.Contains(body, "Not recorded") {
		t.Fatalf("out of range = %s", body)
	}
	if body := call(`{"done":2,"total":5,"run_id":"run-other"}`); !strings.Contains(body, "Step 2 of 5 recorded.") {
		t.Fatalf("set_build_steps = %s", body)
	}
	b.push(comment("carry on"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	var pairs [][2]any
	for _, c := range h.elk.CallsTo("report_progress") {
		if c.Args["step_total"] != nil {
			if c.Arg("run_id") != "run-1" {
				t.Errorf("the pair went to run %q", c.Arg("run_id"))
			}
			pairs = append(pairs, [2]any{c.Args["step_number"], c.Args["step_total"]})
		}
	}
	if len(pairs) != 1 || pairs[0] != [2]any{float64(2), float64(5)} {
		t.Errorf("pairs sent = %v, want 2 of 5 once", pairs)
	}
	if n := len(h.elk.CallsTo("set_build_steps")); n != 0 {
		t.Errorf("Elk saw set_build_steps %d times", n)
	}
}

// ask_person reaches Elk as one redacted question on the build's own run,
// never as a tool line or an ask; the reply is the next message.
func TestAskPersonPostsAQuestion(t *testing.T) {
	h := connectorHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	s := h.session(0)
	srv, _ := h.agent.Specs()[0].MCPServers[adapter.RunConnectorName].(map[string]any)
	url, _ := srv["url"].(string)
	q, _ := json.Marshal("Which key, " + token + " or a new one?")
	resp, err := http.Post(url, "application/json", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_person","arguments":{"question":`+string(q)+`,"run_id":"run-other"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Asked. Stop here") {
		t.Fatalf("ask_person = %s", body)
	}
	waitFor(t, "the question", func() bool { return len(h.reports("question")) == 1 })
	if got := h.reports("question"); len(got) != 1 || strings.Contains(got[0], token) || !strings.Contains(got[0], "[redacted") {
		t.Errorf("questions = %q, want one, redacted", got)
	}
	_ = s.Emit(adapter.Event{Kind: adapter.EventToolUse, Text: "ask_person", Tool: &adapter.ToolUse{Name: "mcp__elk__ask_person"}})
	b.push(comment("A new one."))
	waitFor(t, "the reply as the next message", func() bool { return len(s.Sent()) == 1 })
	for _, line := range h.reports("tool") {
		if strings.Contains(line, "ask_person") {
			t.Errorf("the ask_person call became a feed line: %q", line)
		}
	}
	if n := len(h.reports("ask")); n != 0 {
		t.Errorf("posted %d asks; a question is not an ask", n)
	}
	if n := len(h.elk.CallsTo("ask_person")); n != 0 {
		t.Errorf("Elk saw ask_person %d times", n)
	}
	for _, c := range h.elk.CallsTo("run_inbox") {
		if _, ok := c.Args["ask_step"]; ok {
			t.Errorf("a poll passed ask_step %v for a question", c.Args["ask_step"])
		}
	}
}

// askPersonVia calls ask_person through the build's own connector.
func askPersonVia(t *testing.T, h *harness, args string) string {
	t.Helper()
	srv, _ := h.agent.Specs()[0].MCPServers[adapter.RunConnectorName].(map[string]any)
	url, _ := srv["url"].(string)
	resp, err := http.Post(url, "application/json", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_person","arguments":`+args+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// Sprint 3: a question with a kind reaches Elk as one question whose needs
// names it, so Elk asks whoever holds that call.
func TestAskPersonWithKindPostsNeeds(t *testing.T) {
	h := connectorHarness(t)
	h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if body := askPersonVia(t, h, `{"question":"Which shade of pine?","kind":"taste"}`); !strings.Contains(body, "Asked. Stop here") {
		t.Fatalf("ask_person = %s", body)
	}
	waitFor(t, "the question", func() bool { return len(h.reports("question")) == 1 })
	for _, c := range h.elk.CallsTo("report_progress") {
		if c.Arg("kind") == "question" && c.Arg("needs") != "taste" {
			t.Errorf("needs = %v, want taste", c.Args["needs"])
		}
	}
}

func TestAskPersonWithoutKindSendsNoNeeds(t *testing.T) {
	h := connectorHarness(t)
	h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if body := askPersonVia(t, h, `{"question":"Which shade of pine?"}`); !strings.Contains(body, "Asked. Stop here") {
		t.Fatalf("ask_person = %s", body)
	}
	waitFor(t, "the question", func() bool { return len(h.reports("question")) == 1 })
	for _, c := range h.elk.CallsTo("report_progress") {
		if _, ok := c.Args["needs"]; ok {
			t.Errorf("a %s report carried needs %v", c.Arg("kind"), c.Args["needs"])
		}
	}
}

// On autonomy auto an install or a network call is allowed at once and never
// reaches the builder; a delete still asks. An inbox that says "ask" puts the
// next install to the builder again, mid-build.
func TestAutonomyAutoAllowsInstallsAndNetwork(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	b.autonomy = ""
	ask := func(id, kind string) adapter.Event {
		return adapter.Event{Kind: adapter.EventPermissionRequest, Permission: &adapter.PermissionRequest{
			ID: id, Tool: "Bash", Kind: kind, Summary: kind + " " + id, Unattended: kind != "delete"}}
	}
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{ask("p1", "install")} }
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the install allowed", func() bool { return len(s.Responses()) == 1 })
	_ = s.Emit(ask("p2", "network"))
	waitFor(t, "the network call allowed", func() bool { return len(s.Responses()) == 2 })
	for i, r := range s.Responses() {
		if !r.Allow || r.ID != fmt.Sprintf("p%d", i+1) {
			t.Errorf("response %d = %+v, want allowed", i, r)
		}
	}
	_ = s.Emit(ask("p3", "delete"))
	waitFor(t, "the delete asked", func() bool { return len(h.reports("ask")) == 1 })
	if got := h.reports("ask"); got[0] != "Deletes files that were here before this build.\ndelete p3" {
		t.Errorf("asks = %q, want only the delete", got)
	}
	b.push(map[string]any{"answer": map[string]any{"kind": "answer", "body": "deny"}})
	waitFor(t, "the delete answered", func() bool { return len(s.Responses()) == 3 })

	b.push(map[string]any{"build": map[string]any{"autonomy": "ask"}})
	waitFor(t, "the build record to say ask", func() bool {
		blob, _ := os.ReadFile(filepath.Join(h.state(), "builds", "run-1.json"))
		return strings.Contains(string(blob), `"autonomy": "ask"`)
	})
	_ = s.Emit(ask("p4", "install"))
	waitFor(t, "the install asked", func() bool { return len(h.reports("ask")) == 2 })
	if n := len(s.Responses()); n != 3 {
		t.Errorf("responses = %d, want the install left to the builder", n)
	}
}

// A build switched to auto moves into the sandbox at the next turn boundary,
// and in it every ask but a push or an upload runs without the builder.
func TestAutonomyAutoMovesIntoTheSandbox(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the write sandbox is macOS's")
	}
	h := newHarness(t)
	b := h.buildElk(nil)
	b.autonomy = "ask"
	h.agent.Sandbox = true
	h.startLoop(runner.Options{})
	s0 := h.session(0)
	if s0.Spec().Sandbox {
		t.Fatal("a build on ask started in the sandbox")
	}
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.push(map[string]any{"build": map[string]any{"autonomy": "auto"}})
	waitFor(t, "a sandboxed session", func() bool { return len(h.agent.Sessions()) == 2 })
	s1 := h.session(1)
	if sp := s1.Spec(); !sp.Sandbox || sp.ResumeID == "" {
		t.Fatalf("the restart = sandbox %v resume %q, want a sandboxed resume", sp.Sandbox, sp.ResumeID)
	}
	ask := func(id, kind string) adapter.Event {
		return adapter.Event{Kind: adapter.EventPermissionRequest, Permission: &adapter.PermissionRequest{
			ID: id, Tool: "Bash", Kind: kind, Summary: kind + " " + id, Unattended: kind != "push", Sandboxed: true}}
	}
	_ = s1.Emit(ask("p1", "unknown"))
	waitFor(t, "the unknown call allowed", func() bool { return len(s1.Responses()) == 1 })
	_ = s1.Emit(ask("p2", "push"))
	waitFor(t, "the push asked", func() bool { return len(h.reports("ask")) == 1 })
	if r := s1.Responses(); len(r) != 1 || !r[0].Allow {
		t.Errorf("responses = %+v, want only the unknown call allowed", r)
	}
}

// Sessions that survive restarts and hibernate when idle (scout plan
// 2026-12-08-ao-borrow-list, Task B2).

// fastBuildTick shortens a build's tick and puts its clock under the test.
func fastBuildTick(t *testing.T) *sleepClock {
	t.Helper()
	clock := &sleepClock{wall: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC), awake: time.Hour}
	t.Cleanup(runner.SetBuildClock(clock))
	old := *runner.BuildTick
	*runner.BuildTick = 10 * time.Millisecond
	t.Cleanup(func() { *runner.BuildTick = old })
	return clock
}

func (c *sleepClock) pass(d time.Duration) {
	c.mu.Lock()
	c.awake += d
	c.mu.Unlock()
}

// A build with nothing happening for 30 minutes stops its session and keeps
// its record; the next message resumes the same session.
func TestBuildHibernatesAfterIdleAndResumesOnComment(t *testing.T) {
	clock := fastBuildTick(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	first := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })

	clock.pass(29 * time.Minute)
	time.Sleep(100 * time.Millisecond)
	if n := first.Interrupts(); n != 0 {
		t.Fatalf("the session stopped after 29 idle minutes (%d)", n)
	}
	clock.pass(2 * time.Minute)
	waitFor(t, "the session hibernated", func() bool { return first.Interrupts() == 1 })
	if _, err := os.Stat(filepath.Join(h.state(), "builds", "run-1.json")); err != nil {
		t.Fatalf("hibernating lost the record: %v", err)
	}

	b.push(comment("wake up and carry on"))
	second := h.session(1)
	if sp := second.Spec(); sp.ResumeID != first.ID() {
		t.Errorf("resume id = %q, want the same session %q", sp.ResumeID, first.ID())
	}
	waitFor(t, "the message in the resumed session", func() bool {
		sent := second.Sent()
		return len(sent) == 1 && strings.Contains(sent[0], "wake up and carry on")
	})
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	if got := h.reports("turn_end"); got[1] != "Done for now" {
		t.Errorf("turn ends = %q", got)
	}
	for _, c := range h.elk.CallsTo("update_build") {
		if c.Arg("trouble") != "" {
			t.Errorf("hibernating showed trouble %q", c.Arg("trouble"))
		}
	}
	if n := len(h.agent.Sessions()); n != 2 {
		t.Errorf("sessions = %d, want the first and one resume", n)
	}
}

// A turn a restart cut short is continued in the resumed session, not
// closed as Stopped. An open ask is still retracted.
func TestRestartMidTurnContinuesTurn(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	blob = []byte(strings.Replace(string(blob), `"queue"`, `"in_turn":true,"open_ask":true,"queue"`, 1))
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	h.startLoop(runner.Options{})
	s := h.session(0)
	if sp := s.Spec(); sp.ResumeID != "sess-1" {
		t.Fatalf("resume id = %q", sp.ResumeID)
	}
	waitFor(t, "the continue", func() bool { return len(s.Sent()) == 1 })
	if got := s.Sent()[0]; got != "The app restarted during your last turn. Continue where you left off." {
		t.Errorf("sent = %q", got)
	}
	waitFor(t, "the continued turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if got := h.reports("turn_end"); got[0] != "Done for now" {
		t.Errorf("turn ends = %q, want the continued turn's own end and no Stopped", got)
	}
	if n := len(h.reports("retract")); n != 1 {
		t.Errorf("retracts = %d, want the open ask retracted", n)
	}
}

// An upgrade lets a running turn finish before the restart.
func TestUpgradeWaitsForTurnEnd(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{{Kind: adapter.EventText, Text: "working"}} }
	r, stop := h.startRunner(runner.Options{})
	s := h.session(0)
	waitFor(t, "the turn under way", func() bool { return len(h.reports("say")) == 1 })
	r.DrainForTest("test: a newer Rein is installed")
	time.Sleep(200 * time.Millisecond)
	if s.StopTurns() != 0 || s.Interrupts() != 0 {
		t.Fatalf("the upgrade cut the turn short (stops %d, interrupts %d)", s.StopTurns(), s.Interrupts())
	}
	if err := s.Emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Text: "Done"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the build to let go", func() bool { return s.Interrupts() == 1 })
	if err := stop(); !errors.Is(err, runner.ErrRestartForUpgrade) {
		t.Fatalf("Run returned %v, want the restart", err)
	}
	if got := h.reports("turn_end"); len(got) != 1 || got[0] != "Done for now" {
		t.Errorf("turn ends = %q", got)
	}
	blob, err := os.ReadFile(filepath.Join(h.state(), "builds", "run-1.json"))
	if err != nil || strings.Contains(string(blob), `"in_turn": true`) {
		t.Errorf("record = %s (%v), want the finished turn closed", blob, err)
	}
}

// The wait is bounded: after 20 minutes the turn is stopped and left for
// the next start to continue.
func TestUpgradeStopsATurnAfterTwentyMinutes(t *testing.T) {
	clock := fastBuildTick(t)
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{{Kind: adapter.EventText, Text: "working"}} }
	r, stop := h.startRunner(runner.Options{})
	s := h.session(0)
	waitFor(t, "the turn under way", func() bool { return len(h.reports("say")) == 1 })
	r.DrainForTest("test: a newer Rein is installed")
	time.Sleep(100 * time.Millisecond)
	if s.StopTurns() != 0 {
		t.Fatal("the upgrade stopped the turn at once")
	}
	clock.pass(21 * time.Minute)
	waitFor(t, "the turn stopped", func() bool { return s.StopTurns() == 1 && s.Interrupts() == 1 })
	if err := stop(); !errors.Is(err, runner.ErrRestartForUpgrade) {
		t.Fatalf("Run returned %v, want the restart", err)
	}
	blob, err := os.ReadFile(filepath.Join(h.state(), "builds", "run-1.json"))
	if err != nil || !strings.Contains(string(blob), `"in_turn": true`) {
		t.Errorf("record = %s (%v), want the turn kept for the next start", blob, err)
	}
}

// A goal set on a hibernated build resumes the same session for it.
func TestGoalWakesAHibernatedBuild(t *testing.T) {
	clock := fastBuildTick(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	first := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	clock.pass(31 * time.Minute)
	waitFor(t, "the session hibernated", func() bool { return first.Interrupts() == 1 })

	b.setGoal(1, goalText)
	second := h.session(1)
	if sp := second.Spec(); sp.ResumeID != first.ID() {
		t.Errorf("resume id = %q, want the same session %q", sp.ResumeID, first.ID())
	}
	waitFor(t, "the goal set", func() bool { return len(second.Goals()) == 1 })
	for _, s := range h.reports("step") {
		if strings.Contains(s, "isn't running") {
			t.Errorf("step = %q", s)
		}
	}
}

// writeTurnRecord writes a build record with a turn the last start left
// open, plus extra fields.
func writeTurnRecord(t *testing.T, h *harness, extra string) string {
	t.Helper()
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	writeRecord(t, h, filepath.Join(t.TempDir(), "wt"))
	path := filepath.Join(h.state(), "builds", "run-1.json")
	blob, _ := os.ReadFile(path)
	blob = []byte(strings.Replace(string(blob), `"queue"`, `"in_turn":true,`+extra+`"queue"`, 1))
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func recordSays(t *testing.T, path, want string) bool {
	t.Helper()
	blob, _ := os.ReadFile(path)
	return strings.Contains(string(blob), want)
}

// The vendor reports a lost session only after the resume starts. A continue
// sent to it ends the turn as Stopped: no new session re-runs the work order.
func TestRestartContinueToALostSessionEndsTheTurn(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return nil } // the turn stays open
	path := writeTurnRecord(t, h, "")
	h.startLoop(runner.Options{})
	s := h.session(0)
	waitFor(t, "the continue", func() bool { return len(s.Sent()) == 1 })
	s.End(fmt.Errorf("%w: gone", adapter.ErrSessionNotFound))
	waitFor(t, "Stopped", func() bool { return slices.Contains(h.reports("turn_end"), "Stopped") })
	waitFor(t, "the turn closed in the record", func() bool { return !recordSays(t, path, `"in_turn": true`) })
	time.Sleep(100 * time.Millisecond)
	if n := len(h.agent.Sessions()); n != 1 {
		t.Errorf("sessions = %d, want the lost resume alone", n)
	}
}

// The same for a goal that woke a hibernated build: the goal stops with the
// turn.
func TestGoalWakeOfALostSessionStopsTheGoal(t *testing.T) {
	clock := fastBuildTick(t)
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = onGoal() // the goal's turn stays open
	h.startLoop(runner.Options{})
	first := h.session(0)
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	clock.pass(31 * time.Minute)
	waitFor(t, "the session hibernated", func() bool { return first.Interrupts() == 1 })
	b.setGoal(1, goalText)
	second := h.session(1)
	waitFor(t, "working", func() bool { return slices.Contains(h.goalStates(), "working") })
	second.End(fmt.Errorf("%w: gone", adapter.ErrSessionNotFound))
	waitFor(t, "Stopped", func() bool { return slices.Contains(h.reports("turn_end"), "Stopped") })
	waitFor(t, "the goal stopped", func() bool {
		states := h.goalStates()
		return states[len(states)-1] == "stopped"
	})
	if n := len(h.agent.Sessions()); n != 2 {
		t.Errorf("sessions = %d, want no new session", n)
	}
}

// A turn is continued across at most two restarts in a row; the third
// closes it.
func TestRestartContinuesAtMostTwice(t *testing.T) {
	t.Run("second", func(t *testing.T) {
		h := newHarness(t)
		h.buildElk(nil)
		h.agent.Turn = func(string) []adapter.Event { return nil }
		path := writeTurnRecord(t, h, `"continues":1,`)
		h.startLoop(runner.Options{})
		waitFor(t, "the continue", func() bool { return len(h.session(0).Sent()) == 1 })
		waitFor(t, "counted", func() bool { return recordSays(t, path, `"continues": 2`) })
	})
	t.Run("third", func(t *testing.T) {
		h := newHarness(t)
		h.buildElk(nil)
		path := writeTurnRecord(t, h, `"continues":2,`)
		h.startLoop(runner.Options{})
		waitFor(t, "Stopped", func() bool { return slices.Contains(h.reports("turn_end"), "Stopped") })
		waitFor(t, "the record cleared", func() bool {
			return !recordSays(t, path, `"in_turn"`) && !recordSays(t, path, `"continues"`)
		})
		if n := len(h.session(0).Sent()); n != 0 {
			t.Errorf("sent %d, want no third continue", n)
		}
	})
}

// An agent that refuses to start for a reason the person can act on (a
// repository's settings, an unchecked version) says so in its own plain
// words, not the generic line.
func TestABuildTheAgentRefusesToStartSaysWhy(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	line := "This repository's Gemini settings file sets tools.allowed."
	h.agent.StartErr = &adapter.Refusal{Line: line, Err: adapter.ErrNotSupported}
	h.startLoop(runner.Options{})
	waitFor(t, "the refusal", func() bool { return slices.Contains(h.reports("turn_end"), line) })
}

// A build whose agent is not signed in or has no key says so in the agent's
// words, as a one-turn run does, not the generic line.
func TestABuildWithNoKeySaysSo(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	line := "Set up Gemini CLI on this computer with your own key first."
	h.agent.StartErr = fmt.Errorf("%w: %s", adapter.ErrLoginRequired, line)
	h.startLoop(runner.Options{})
	waitFor(t, "the not-set-up line", func() bool {
		for _, b := range h.reports("turn_end") {
			if strings.Contains(b, line) {
				return true
			}
		}
		return false
	})
}

// A turn left open with no session to resume ends Stopped.
func TestRestartWithNoSessionStopsTheTurn(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	h.agent.StartErr = errors.New("claude is not installed")
	path := writeTurnRecord(t, h, "")
	h.startLoop(runner.Options{})
	waitFor(t, "Stopped", func() bool { return slices.Contains(h.reports("turn_end"), "Stopped") })
	waitFor(t, "the turn closed in the record", func() bool { return !recordSays(t, path, `"in_turn"`) })
}

// A build with a Preview up, or an open ask, does not hibernate.
func TestBuildDoesNotHibernateWithAPreviewOrAnAsk(t *testing.T) {
	t.Run("preview", func(t *testing.T) {
		clock := fastBuildTick(t)
		t.Cleanup(runner.SetPreviewScan(func(string) (int, string) { return 5173, "http://localhost:5173" }))
		h := newHarness(t)
		h.buildElk(nil)
		h.startLoop(runner.Options{})
		s := h.session(0)
		waitFor(t, "the Preview", func() bool {
			for _, c := range h.elk.CallsTo("update_build") {
				if c.Arg("preview_url") != "" {
					return true
				}
			}
			return false
		})
		clock.pass(31 * time.Minute)
		time.Sleep(150 * time.Millisecond)
		if n := s.Interrupts(); n != 0 {
			t.Errorf("a build with a Preview hibernated (%d)", n)
		}
	})
	t.Run("ask", func(t *testing.T) {
		clock := fastBuildTick(t)
		h := newHarness(t)
		h.buildElk(nil)
		h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{askTurn("p1")} }
		h.startLoop(runner.Options{})
		s := h.session(0)
		waitFor(t, "the ask", func() bool { return len(h.reports("ask")) == 1 })
		clock.pass(31 * time.Minute)
		time.Sleep(150 * time.Millisecond)
		if n := s.Interrupts(); n != 0 {
			t.Errorf("a build with an open ask hibernated (%d)", n)
		}
	})
}

// A goal set while an upgrade waits on the turn is not taken: Elk shows it
// stopped, and Keep going sets it again after the restart.
func TestGoalDuringUpgradeWaitIsStopped(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.agent.Turn = func(string) []adapter.Event { return []adapter.Event{{Kind: adapter.EventText, Text: "working"}} }
	r, stop := h.startRunner(runner.Options{})
	s := h.session(0)
	waitFor(t, "the turn under way", func() bool { return len(h.reports("say")) == 1 })
	r.DrainForTest("test: a newer Rein is installed")
	b.setGoal(1, goalText)
	waitFor(t, "the goal taken", func() bool {
		for _, c := range h.elk.CallsTo("run_inbox") {
			if v, _ := c.Args["goal_rev"].(float64); v == 1 {
				return true
			}
		}
		return false
	})
	if err := s.Emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Text: "Done"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the build to let go", func() bool { return s.Interrupts() == 1 })
	if err := stop(); !errors.Is(err, runner.ErrRestartForUpgrade) {
		t.Fatalf("Run returned %v", err)
	}
	if states := h.goalStates(); len(states) != 1 || states[0] != "stopped" {
		t.Errorf("goal states = %q, want the dropped goal stopped", states)
	}
	if n := len(s.Goals()); n != 0 {
		t.Errorf("goals set = %d", n)
	}
}

// Elk 0979: a build that moved to the builder's other agent on this Mac ends
// its old run cancelled with build.moved set; the folder stays for the next
// run, which works in it. A plain cancel (a drop) still removes it.
func TestAMovedBuildKeepsItsFolder(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	record := filepath.Join(h.state(), "builds", "run-1.json")
	b.push(map[string]any{"status": "cancelled", "build": map[string]any{"moved": true}})
	waitFor(t, "the record deleted", func() bool { _, err := os.Stat(record); return os.IsNotExist(err) })
	h.wts.mu.Lock()
	removed := len(h.wts.removed)
	h.wts.mu.Unlock()
	if removed != 0 {
		t.Error("a moved build's folder was removed")
	}
}

// Elk 0979: a Claude build takes the subscription model its builder picks
// mid-build at the next turn: the session resumes with the new --model, with
// no key and no plan model.
func TestClaudeBuildTakesANewSubscriptionModel(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.push(map[string]any{"build": map[string]any{"do_model": "sonnet"}})
	s := h.session(1)
	if sp := s.Spec(); sp.ResumeID == "" || sp.Model != "sonnet" || sp.PlanModel != "" || len(sp.ProviderKeys) != 0 {
		t.Errorf("resume %q model %q plan %q keys %v", sp.ResumeID, sp.Model, sp.PlanModel, sp.ProviderKeys)
	}
}

// A session whose context is nearly full writes a handoff, and the next
// message starts a new session seeded with it, once: the new session, still
// reading full, is not asked again.
func TestFullContextStartsAFreshSessionFromTheHandoff(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	h.agent.ContextUsed, h.agent.ContextWindow = 85, 100
	h.agent.Turn = func(in string) []adapter.Event {
		if strings.Contains(in, ".elk/handoff.md") {
			_ = os.MkdirAll(filepath.Join(wt, ".elk"), 0o700)
			_ = os.WriteFile(filepath.Join(wt, ".elk", "handoff.md"), []byte("Goal: dark mode. Next: the toggle."), 0o600)
		}
		return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Text: "Done"}}}
	}
	h.startLoop(runner.Options{})
	b.push(comment("Use the system setting"))
	waitFor(t, "the context line", func() bool {
		for _, body := range h.reports("turn_end") {
			if body == "Context was nearly full, so Elk started a fresh session from the handoff." {
				return true
			}
		}
		return false
	})
	if _, err := os.Stat(filepath.Join(wt, ".elk", "handoff.md")); !os.IsNotExist(err) {
		t.Fatal("the handoff file was left in the worktree")
	}
	b.push(comment("Now the icon"))
	fresh := h.session(1)
	if sp := fresh.Spec(); sp.ResumeID != "" || !strings.Contains(sp.Prompt, "Add a dark mode toggle") ||
		!strings.Contains(sp.Prompt, "Next: the toggle.") {
		t.Fatalf("fresh session = resume %q prompt %q", sp.ResumeID, sp.Prompt)
	}
	waitFor(t, "the message after the seed", func() bool { return len(fresh.Sent()) == 1 })
	time.Sleep(200 * time.Millisecond)
	for _, in := range fresh.Sent() {
		if strings.Contains(in, ".elk/handoff.md") {
			t.Fatal("the fresh session, still full, was asked for a handoff again")
		}
	}
	if n := len(h.agent.Sessions()); n != 2 {
		t.Errorf("sessions = %d, want the full one and one fresh", n)
	}
}

// What the builder sends while the handoff is being written is not lost
// with the old session: it is the new session's first message.
func TestMessageDuringHandoffReachesTheFreshSession(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
	wt := filepath.Join(t.TempDir(), "wt")
	writeRecord(t, h, wt)
	h.agent.ContextUsed, h.agent.ContextWindow = 85, 100
	h.agent.Turn = func(in string) []adapter.Event {
		if strings.Contains(in, ".elk/handoff.md") {
			return []adapter.Event{{Kind: adapter.EventText, Text: "writing it"}} // the turn stays open
		}
		return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Text: "Done"}}}
	}
	h.startLoop(runner.Options{})
	b.push(comment("Use the system setting"))
	old := h.session(0)
	waitFor(t, "the handoff ask", func() bool {
		for _, in := range old.Sent() {
			if strings.Contains(in, ".elk/handoff.md") {
				return true
			}
		}
		return false
	})
	b.push(comment("Also the icon"))
	time.Sleep(300 * time.Millisecond)
	_ = os.MkdirAll(filepath.Join(wt, ".elk"), 0o700)
	_ = os.WriteFile(filepath.Join(wt, ".elk", "handoff.md"), []byte("Next: the toggle."), 0o600)
	if err := old.Emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Text: "Done"}}); err != nil {
		t.Fatal(err)
	}
	fresh := h.session(1)
	waitFor(t, "the held message in the fresh session", func() bool {
		for _, in := range fresh.Sent() {
			if strings.Contains(in, "Also the icon") {
				return true
			}
		}
		return false
	})
	for _, in := range old.Sent() {
		if strings.Contains(in, "Also the icon") {
			t.Fatal("the message went to the session being replaced")
		}
	}
}
