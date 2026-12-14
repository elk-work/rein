package runner_test

import (
	"fmt"
	"testing"
	"time"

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
