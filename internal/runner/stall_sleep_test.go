package runner_test

import (
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/power"
	"github.com/elk-work/rein/internal/runner"
)

// The sleep clock advances only wall time. Real elapsed time represents the
// short awake intervals between maintenance wakes; no machine sleep is needed.
// In particular, waking and renewing the lease must not rearm the watchdog.
func TestStallAcrossFrequentSleeps(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "silent"
		if active {
			name = "agent_events"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.elk.Text("claim_run", order("run-1"))
			h.agent.Delay = 30 * time.Millisecond
			h.agent.Script = nil
			for i := 0; i < 30; i++ {
				ev := adapter.Event{Kind: adapter.EventIdle}
				if active {
					ev = adapter.Event{Kind: adapter.EventText, Text: "Working on the regression tests."}
				}
				h.agent.Script = append(h.agent.Script, ev)
			}
			clock := &sleepClock{wall: time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC), awake: time.Hour}
			watch := power.NewSleepWatch(clock)
			assertion, _, _ := countingAssertion()
			stop := h.startLoop(runner.Options{Once: true, StallAfter: 300 * time.Millisecond, SleepWatch: watch, Assertion: assertion})
			waitFor(t, "agent start", func() bool { return len(h.agent.Sessions()) > 0 })
			watch.Observe()
			deadline := time.Now().Add(5 * time.Second)
			wakes := 0
			for len(h.elk.CallsTo("submit_deliverable")) == 0 && time.Now().Before(deadline) {
				clock.sleep(20 * time.Minute)
				watch.Observe()
				wakes++
				time.Sleep(30 * time.Millisecond)
			}
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if wakes < 3 {
				t.Fatalf("only %d maintenance wakes exercised", wakes)
			}
			renewals := 0
			for _, c := range h.elk.CallsTo("report_progress") {
				if strings.HasPrefix(c.Arg("body"), "This machine slept for") {
					renewals++
				}
			}
			if renewals < 3 {
				t.Fatalf("only %d wake renewals exercised", renewals)
			}
			sub := h.submitted()
			if active {
				if sub.Arg("status") != "ready" || len(h.agent.Sessions()) != 1 {
					t.Fatalf("agent events did not prevent a stall: %s", sub.Arg("deliverable"))
				}
			} else if sub.Arg("status") != "stuck" || len(h.agent.Sessions()) != 2 || !strings.Contains(sub.Arg("deliverable"), "restarted once") {
				t.Fatalf("silence did not exhaust the bounded restart across wakes: %s", sub.Arg("deliverable"))
			}
		})
	}
}
