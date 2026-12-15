package runner

import "testing"

func TestFreshDueThresholdAndLoopGuard(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	armed := true
	steps := []struct {
		used, window *int64
		due          bool
	}{
		{n(50), n(100), false}, // under
		{nil, n(100), false},   // no reading
		{n(80), n(100), true},  // at 80%: ask once
		{n(95), n(100), false}, // still full: the guard holds
		{n(90), n(100), false}, // the new session, seeded big: still no loop
		{n(10), n(100), false}, // dropped under: re-armed
		{n(85), n(100), true},  // full again: asks again
		{n(85), n(0), false},   // a zero window is no reading
	}
	for i, s := range steps {
		var due bool
		due, armed = freshDue(s.used, s.window, armed)
		if due != s.due {
			t.Fatalf("step %d: due %t, want %t", i, due, s.due)
		}
	}
}
