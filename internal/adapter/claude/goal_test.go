//go:build !windows

package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// Claude Code's own goal mode, `/goal`, in a live session. The stub replays
// the lines 2.1.336 wrote under a build's argv (docs/2026-12-04-goal-spike.md):
// every `/goal` command is a local command (an init line, one `<synthetic>`
// assistant line, and a `num_turns: 0` result, except when it starts a model
// turn), each check that is not met is a synthetic user line
// `Stop hook feedback:\n[<goal>]: <note>`, and the met goal is one result.

const testGoal = "the tests pass"

// line writes one stream line as the CLI does, with < and > as they are.
func line(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(b.String())
}

func synthetic(text string) string {
	return line(map[string]any{"type": "assistant", "message": map[string]any{
		"id": "syn", "model": "<synthetic>", "role": "assistant",
		"content": []map[string]any{{"type": "text", "text": text}}}})
}

func localResult(text string) string {
	b, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false,
		"num_turns": 0, "session_id": "live-1", "result": text,
		"usage": map[string]any{"input_tokens": 0, "output_tokens": 0}})
	return string(b)
}

func feedback(goal, note string) string {
	b, _ := json.Marshal(map[string]any{"type": "user", "isSynthetic": true, "message": map[string]any{
		"role": "user", "content": []map[string]any{{"type": "text", "text": "Stop hook feedback:\n[" + goal + "]: " + note}}}})
	return string(b)
}

func modelText(text string) string {
	b, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{
		"id": "m-" + text, "model": "claude-opus-5-5", "role": "assistant",
		"content": []map[string]any{{"type": "text", "text": text}}}})
	return string(b)
}

const (
	probeMet  = "No goal set. Usage: `/goal <condition>`"
	probeOpen = "Goal active: " + testGoal + " (3 turns)\nLast check: two tests still fail"
	abortLine = `{"type":"result","subtype":"error_during_execution","is_error":true,"stop_reason":"tool_use","terminal_reason":"aborted_tools","session_id":"live-1"}`
)

// goalStub writes a stub claude whose `/goal <x>` answers with set, then the
// lines in after; whose bare `/goal` answers probe; and whose `/goal clear`
// answers as 2.1.336 does. Every line Rein writes lands in the returned log.
func goalStub(t *testing.T, set string, after []string, probe string) (bin, stdinLog string) {
	t.Helper()
	dir := t.TempDir()
	file := func(name string, lines ...string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stdinLog = filepath.Join(dir, "stdin.jsonl")
	script := "#!/bin/sh\ncat '" + file("init", liveInit) + "'\n" +
		"while IFS= read -r line; do\n" +
		"  printf '%s\\n' \"$line\" >> '" + stdinLog + "'\n" +
		"  case \"$line\" in\n" +
		"    *'\"subtype\":\"interrupt\"'*) cat '" + file("interrupt", abortLine) + "' ;;\n" +
		"    *'\"text\":\"/goal clear\"'*) cat '" + file("clear", liveInit, synthetic("Goal cleared: "+testGoal),
		localResult("Goal cleared: "+testGoal)) + "' ;;\n" +
		"    *'\"text\":\"/goal\",'*) cat '" + file("probe", liveInit, synthetic(probe), localResult(probe)) + "' ;;\n" +
		"    *'\"text\":\"/goal '*) cat '" + file("set", append([]string{liveInit, synthetic(set)}, after...)...) + "' ;;\n" +
		"    *'\"type\":\"user\"'*) cat '" + file("turn", liveResult("turn")) + "' ;;\n" +
		"  esac\n" +
		"done\n"
	bin = filepath.Join(dir, "claude-goal")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, stdinLog
}

// startGoal starts a live session on the stub and waits out its first turn.
func startGoal(t *testing.T, bin string) *Session {
	t.Helper()
	s := startLive(t, bin, adapter.RunSpec{})
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	return s
}

// collect reads events until a turn end, and returns them all.
func collect(t *testing.T, s *Session) []adapter.Event {
	t.Helper()
	var evs []adapter.Event
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok || ev.Kind.Terminal() {
				t.Fatalf("the session ended after %v", evs)
			}
			evs = append(evs, ev)
			if ev.Kind == adapter.EventTurnEnd {
				return evs
			}
		case <-deadline:
			t.Fatalf("no turn end; events: %v", evs)
		}
	}
}

func texts(evs []adapter.Event) string {
	var b strings.Builder
	for _, ev := range evs {
		if ev.Kind == adapter.EventText {
			b.WriteString(ev.Text + "\n")
		}
	}
	return b.String()
}

func written(t *testing.T, log string) []string {
	t.Helper()
	blob, _ := os.ReadFile(log)
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(blob)), "\n") {
		var m struct {
			Message struct {
				Content []struct{ Text string } `json:"content"`
			} `json:"message"`
			Request struct{ Subtype string } `json:"request"`
		}
		_ = json.Unmarshal([]byte(line), &m)
		switch {
		case m.Request.Subtype != "":
			out = append(out, "<"+m.Request.Subtype+">")
		case len(m.Message.Content) > 0:
			out = append(out, m.Message.Content[0].Text)
		}
	}
	return out
}

var metGoal = []string{feedback(testGoal, "two tests still fail"), modelText("fixed them"), liveResult("all green")}

func TestSetGoalWritesSlashGoal(t *testing.T) {
	bin, log := goalStub(t, "Goal set: "+testGoal, metGoal, probeMet)
	s := startGoal(t, bin)
	if err := s.SetGoal(context.Background(), testGoal); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, s)
	if got := written(t, log); len(got) < 2 || got[1] != "/goal "+testGoal {
		t.Fatalf("written = %q", got)
	}
	if strings.Contains(texts(evs), "Goal set") {
		t.Errorf("the CLI's echo was relayed: %q", texts(evs))
	}
}

func TestStopHookFeedbackForThisGoalBecomesGoalCheck(t *testing.T) {
	bin, _ := goalStub(t, "Goal set: "+testGoal, metGoal, probeMet)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	var checks []string
	for _, ev := range collect(t, s) {
		if ev.Kind == adapter.EventGoalCheck {
			checks = append(checks, ev.GoalCheck.Note)
		}
	}
	if len(checks) != 1 || checks[0] != "two tests still fail" {
		t.Errorf("checks = %q", checks)
	}
}

// A repository's own Stop hook writes the same shape for its own text: not
// a check of this goal.
func TestFeedbackForAnotherTextIsNotAGoalCheck(t *testing.T) {
	bin, _ := goalStub(t, "Goal set: "+testGoal,
		[]string{feedback("lint is clean", "3 warnings"), liveResult("done")}, probeMet)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	for _, ev := range collect(t, s) {
		if ev.Kind == adapter.EventGoalCheck {
			t.Errorf("a repository hook's feedback became a goal check: %+v", ev.GoalCheck)
		}
	}
}

func TestTurnEndProbesGoalMet(t *testing.T) {
	bin, log := goalStub(t, "Goal set: "+testGoal, metGoal, probeMet)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	evs := collect(t, s)
	if te := evs[len(evs)-1].TurnEnd; te.Goal != "met" || te.Text != "all green" {
		t.Errorf("turn end = %+v, want met with the turn's own words", te)
	}
	if got := written(t, log); got[len(got)-1] != "/goal" {
		t.Errorf("no probe after the result: %q", got)
	}
}

func TestTurnEndProbesGoalOpen(t *testing.T) {
	bin, _ := goalStub(t, "Goal set: "+testGoal, metGoal, probeOpen)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	evs := collect(t, s)
	if te := evs[len(evs)-1].TurnEnd; te.Goal != "open" {
		t.Errorf("turn end = %+v, want open", te)
	}
}

// The probe is Rein's, not the agent's: its reply and its result are never
// relayed, and the goal's turn ends once.
func TestProbeReplyIsNeverRelayed(t *testing.T) {
	bin, _ := goalStub(t, "Goal set: "+testGoal, metGoal, probeOpen)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	evs := collect(t, s)
	if got := texts(evs); strings.Contains(got, "Goal active") || strings.Contains(got, "No goal set") {
		t.Errorf("the probe's reply was relayed: %q", got)
	}
	if !quietTurns(s, 300*time.Millisecond) {
		t.Error("the probe's result ended a second turn")
	}
}

// quietTurns reports whether no turn end arrives for d.
func quietTurns(s *Session, d time.Duration) bool {
	deadline := time.After(d)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok || ev.Kind == adapter.EventTurnEnd || ev.Kind == adapter.EventText {
				return false
			}
		case <-deadline:
			return true
		}
	}
}

// An interrupt leaves a goal set (measured), so clearing one mid-turn is
// the interrupt, then, once that turn has ended, `/goal clear`.
func TestClearGoalStopsThenClears(t *testing.T) {
	bin, log := goalStub(t, "Goal set: "+testGoal, []string{modelText("working on it")}, probeOpen)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	nextEvent(t, s, 10*time.Second, adapter.EventText)
	if err := s.ClearGoal(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, s)
	if te := evs[len(evs)-1].TurnEnd; !te.Stopped || te.Goal != "" {
		t.Errorf("turn end = %+v, want stopped with no goal", te)
	}
	eventuallyTrue(t, func() bool {
		got := written(t, log)
		return len(got) == 4 && got[2] == "<interrupt>" && got[3] == "/goal clear"
	}, func() string { return strings.Join(written(t, log), " | ") })
	if !quietTurns(s, 300*time.Millisecond) {
		t.Error("`/goal clear` was relayed as a turn")
	}
}

func eventuallyTrue(t *testing.T, cond func() bool, show func() string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", show())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A workspace whose settings restrict hooks refuses `/goal`: the CLI's own
// sentence reaches the builder, and the turn ends with no goal.
func TestGoalRefusalRelaysTheCLISentence(t *testing.T) {
	refusal := "/goal can't run while hooks are restricted (disableAllHooks or allowManagedHooksOnly is set in settings or by policy)."
	bin, _ := goalStub(t, refusal, []string{localResult(refusal)}, probeMet)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	evs := collect(t, s)
	if !strings.Contains(texts(evs), refusal) {
		t.Errorf("the refusal was not relayed: %q", texts(evs))
	}
	if te := evs[len(evs)-1].TurnEnd; te.Goal != "" {
		t.Errorf("turn end = %+v, want no goal", te)
	}
}

// A goal that commits a step at a time runs with no builder: writing a file
// in the worktree by redirect and committing it never asks.
func TestGoalLoopCommitsWithoutAnAsk(t *testing.T) {
	bin, log := goalStub(t, "Goal set: "+testGoal, []string{
		canUse("r1", "echo 1 > count.txt && git commit -qam x"),
		feedback(testGoal, "count.txt is 1"),
		canUse("r2", "echo 2 > count.txt && git commit -qam x"),
		liveResult("count.txt is 2"),
	}, probeMet)
	s := startGoal(t, bin)
	_ = s.SetGoal(context.Background(), testGoal)
	for _, ev := range collect(t, s) {
		if ev.Kind == adapter.EventPermissionRequest {
			t.Errorf("a committing step asked: %+v", ev.Permission)
		}
	}
	blob, _ := os.ReadFile(log)
	if n := strings.Count(string(blob), `"behavior":"allow"`); n != 2 {
		t.Errorf("allowed %d steps, want 2:\n%s", n, blob)
	}
}

// A resumed session may hold a goal its last process set, unknown here:
// ClearGoal clears it anyway, and the reply is never relayed.
func TestClearGoalOnAResumedSessionClearsAnyway(t *testing.T) {
	bin, log := goalStub(t, "Goal set: "+testGoal, metGoal, probeMet)
	s := startGoal(t, bin)
	if err := s.ClearGoal(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventuallyTrue(t, func() bool {
		got := written(t, log)
		return len(got) == 2 && got[1] == "/goal clear"
	}, func() string { return strings.Join(written(t, log), " | ") })
	if !quietTurns(s, 300*time.Millisecond) {
		t.Error("the clear's reply was relayed")
	}
}
