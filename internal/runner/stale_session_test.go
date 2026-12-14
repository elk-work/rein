package runner_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/elk/elktest"
)

// A report through the Elk connector (2026-12-14): list_executors showed a
// Codex queue's session as `running` a run whose pull request had merged
// hours before, with one of the machine's two slots used, after three later
// runs on the same queue had started and finished.
//
// This pins what the beat says once a queue's runs are all over: the run that
// went to Elk's review and through a revision round, and the later runs that
// started on the same queue while it was there, leave no run on the session
// and no slot in use. Serial and parallel queues both, because the session
// half is read from different places for each (telemetry.go).
func TestAQueueWhoseRunsHaveAllEndedSaysIdleAndUsesNoSlot(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		t.Run(fmt.Sprintf("parallel=%d", parallel), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Queues[0].Parallel = parallel
			slow(h)
			b := newBook()
			b.add(queue, "run-a", "run-b", "run-c")
			// run-a is reviewed: the first poll asks for revisions, and the
			// review of the revised deliverable passes.
			b.review["run-a"] = true
			b.reviseWhen["run-a"] = func() bool { return true }
			b.verdicts["run-a"] = []string{askReviewPassed}
			b.install(h)

			done := -1 // the call index at which every run's worktree was gone
			beatsAfter := func(from int) []elktest.Call {
				var out []elktest.Call
				for _, c := range h.elk.Calls()[from:] {
					if c.Tool == "heartbeat_executor" {
						out = append(out, c)
					}
				}
				return out
			}
			ok, err := h.runLoopUntil(roomyOptions(2), 20*time.Second, func() bool {
				if done < 0 {
					if _, reaped := h.wts.counts(); reaped < 3 {
						return false
					}
					done = len(h.elk.Calls())
				}
				return len(beatsAfter(done)) >= 3
			})
			if err != nil || !ok {
				t.Fatalf("the runs did not all end, or no beats followed: %v\nlog:\n%s", err, h.log)
			}
			if got := submits(h); got != 4 {
				t.Fatalf("%d submits, want 4 (run-a twice, run-b, run-c)\nlog:\n%s", got, h.log)
			}
			if maxSlotsUsed(h) < 1 {
				t.Fatalf("no beat ever counted a slot in use, so the test proves nothing about it falling")
			}
			for i, c := range beatsAfter(done) {
				state, runID := beatSession(c)
				used, _ := slotsUsed(c)
				if state != "idle" || runID != "" || used != 0 {
					t.Errorf("beat %d after every run ended: session %q on %q with %d slot(s) used; want idle, "+
						"no run, none used\nlog:\n%s", i, state, runID, used, h.log)
				}
			}
		})
	}
}

// The gap the first triage named as a possible cause: Elk refuses a progress
// report because the run is no longer running for a reason other than a
// cancellation (here it is `done`), while the agent goes on producing output.
// If Rein only logged that refusal, the session would run on, holding its
// slot and the queue's `running` reading, until fifteen minutes of silence
// that a talkative agent never gives.
//
// Rein stops instead: every "Not recorded:" is an [elk.NotRunningError],
// which matches [elk.ErrCancelled] whatever status Elk names, and the watch
// stops the session on it. This test pins that.
func TestARunElkSaysIsDoneStopsItsSessionAndGivesBackItsSlot(t *testing.T) {
	h := newHarness(t)
	var (
		mu      sync.Mutex
		handed  bool
		refused = -1 // the call index of the refusal
	)
	h.elk.Handle("heartbeat_executor", func(map[string]any) elktest.Reply {
		mu.Lock()
		defer mu.Unlock()
		n := 1
		if handed {
			n = 0
		}
		return elktest.Reply{Text: beat(queue, n)}
	})
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		mu.Lock()
		defer mu.Unlock()
		if handed {
			return elktest.Reply{Text: cleared(queue)}
		}
		handed = true
		return elktest.Reply{Text: order("run-x")}
	})
	h.elk.Handle("report_progress", func(args map[string]any) elktest.Reply {
		kind, _ := args["kind"].(string)
		body, _ := args["body"].(string)
		started := len(h.agent.Sessions()) > 0
		if started && kind == "tool" && !strings.HasPrefix(body, "Claimed by Rein on queue") {
			// The agent's first tool report: by now Elk has the run as done.
			mu.Lock()
			if refused < 0 {
				refused = len(h.elk.Calls())
			}
			mu.Unlock()
			return elktest.Reply{Text: "Not recorded: This run is `done`, not running."}
		}
		return elktest.Reply{Text: "Progress recorded on `run-x`. Lease refreshed."}
	})
	// One tool call, then output for far longer than the test waits.
	script := []adapter.Event{{Kind: adapter.EventToolUse, Tool: &adapter.ToolUse{Name: "Read"}}}
	script = append(script, slowScript(3000)...)
	h.agent.Script = script
	h.agent.Delay = 5 * time.Millisecond

	beatsAfterRefusal := func() []elktest.Call {
		mu.Lock()
		from := refused
		mu.Unlock()
		if from < 0 {
			return nil
		}
		var out []elktest.Call
		for _, c := range h.elk.Calls()[from:] {
			if c.Tool == "heartbeat_executor" {
				out = append(out, c)
			}
		}
		return out
	}
	ok, err := h.runLoopUntil(roomyOptions(2), 10*time.Second, func() bool {
		beats := beatsAfterRefusal()
		if len(beats) < 3 {
			return false
		}
		state, _ := beatSession(beats[len(beats)-1])
		return state != "running"
	})
	if err != nil {
		t.Fatalf("%v\nlog:\n%s", err, h.log)
	}
	if !ok {
		t.Fatalf("after Elk said run-x is done, the queue still reported it running while the agent talked on\nlog:\n%s", h.log)
	}
	sessions := h.agent.Sessions()
	if len(sessions) != 1 || sessions[0].Interrupts() == 0 {
		t.Fatalf("the agent's session was not stopped when Elk said the run is done\nlog:\n%s", h.log)
	}
	if n := len(h.elk.CallsTo("submit_deliverable")); n != 0 {
		t.Errorf("%d submit(s) for a run Elk already has as done", n)
	}
	beats := beatsAfterRefusal()
	last := beats[len(beats)-1]
	state, runID := beatSession(last)
	used, _ := slotsUsed(last)
	if runID != "" || used != 0 {
		t.Errorf("last beat: session %q on %q with %d slot(s) used; want no run and none used\nlog:\n%s",
			state, runID, used, h.log)
	}
}
