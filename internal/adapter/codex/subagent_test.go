package codex

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
)

// ark:rein#236: a Codex run ended when a reviewer subagent it started finished,
// not when the main agent did. The subagent runs on a thread of its own, and
// its turn/completed, idle status, messages and token totals arrive on the same
// connection as the main thread's. These frames are shaped like the ones in
// ~/.rein/log/runs/arun-51ca325e-….jsonl on the Mac that hit it (Codex with
// multi-agent on): the subagent's thread finishes first, while the main turn
// is still open.

const (
	subThread = "01a04fd9-0000-7000-8000-00000000c0de"
	subTurn   = "01a04fd9-0001-7000-8000-00000000c0de"
	subWords  = "No material findings in the current diff."
)

func notifyStep(t *testing.T, method string, params any) opStep {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return opStep{kind: opNotify, method: method, params: b}
}

// withSubagentFinishingFirst splices a subagent's whole life into the pong
// recording after the main agent has answered but before its own thread goes
// idle and its turn completes. It returns the main thread's recorded token
// total too, so the test can check the two are added rather than differenced.
func withSubagentFinishingFirst(t *testing.T, script []opStep) ([]opStep, tokenUsageBreakdown) {
	t.Helper()
	var mainThread, mainTurn string
	var mainTotal tokenUsageBreakdown
	at := -1
	for i, op := range script {
		if op.kind != opNotify {
			continue
		}
		switch op.method {
		case notifyTurnStarted:
			var n turnNotification
			_ = json.Unmarshal(op.params, &n)
			mainThread, mainTurn = n.ThreadID, n.Turn.ID
		case notifyThreadTokenUsage:
			var n threadTokenUsageNotification
			_ = json.Unmarshal(op.params, &n)
			mainTotal = n.TokenUsage.Total
		case notifyThreadStatus:
			var n threadStatusChangedNotification
			_ = json.Unmarshal(op.params, &n)
			if n.Status.Type == "idle" && at < 0 {
				at = i
			}
		}
	}
	if mainThread == "" || mainTurn == "" || at < 0 || mainTotal.InputTokens == 0 {
		t.Fatalf("pong.jsonl no longer has the frames this test splices around (thread %q turn %q idle at %d)",
			mainThread, mainTurn, at)
	}

	agentMsg := map[string]any{"type": "agentMessage", "id": "msg_subagent", "phase": "final_answer", "text": subWords}
	sub := []opStep{
		// The main thread records that it started the subagent.
		notifyStep(t, notifyItemStarted, map[string]any{
			"threadId": mainThread, "turnId": mainTurn,
			"item": map[string]any{"type": "subAgentActivity", "id": "call_review", "kind": "interacted",
				"agentThreadId": subThread, "agentPath": "/root/review"},
		}),
		notifyStep(t, notifyTurnStarted, map[string]any{
			"threadId": subThread,
			"turn":     map[string]any{"id": subTurn, "items": []any{}, "status": "inProgress"},
		}),
		notifyStep(t, notifyItemCompleted, map[string]any{
			"threadId": subThread, "turnId": subTurn, "item": agentMsg,
		}),
		// The subagent's thread counts its tokens from zero. Against the main
		// thread's total, which arrived just before, this was a large
		// negative increment.
		notifyStep(t, notifyThreadTokenUsage, map[string]any{
			"threadId": subThread, "turnId": subTurn,
			"tokenUsage": map[string]any{
				"total": map[string]any{"inputTokens": 3000, "cachedInputTokens": 1000, "outputTokens": 40, "totalTokens": 3040},
				"last":  map[string]any{"inputTokens": 3000, "cachedInputTokens": 1000, "outputTokens": 40, "totalTokens": 3040},
			},
		}),
		notifyStep(t, notifyThreadStatus, map[string]any{
			"threadId": subThread, "status": map[string]any{"type": "idle"},
		}),
		// The frame that ended the run before the fix.
		notifyStep(t, notifyTurnCompleted, map[string]any{
			"threadId": subThread,
			"turn":     map[string]any{"id": subTurn, "items": []any{agentMsg}, "status": "completed"},
		}),
	}
	out := append([]opStep{}, script[:at]...)
	out = append(out, sub...)
	out = append(out, script[at:]...)
	return out, mainTotal
}

func TestSubagentTurnCompletingFirstDoesNotEndTheRun(t *testing.T) {
	a, ref := replayAdapter(t, "pong.jsonl")
	script, mainTotal := withSubagentFinishingFirst(t, loadScript(t, "testdata/pong.jsonl"))
	a.spawn = func(ctx context.Context, spec adapter.RunSpec) (*process, error) {
		p, proc := newPeer(t, script)
		ref.set(p)
		return proc, nil
	}

	sess, err := a.Start(context.Background(), baseSpec(adapter.PermissionFull))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	events := drain(t, sess)
	res, err := sess.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}

	// The run ends on the main thread's turn, with the main agent's words.
	if res.Status != adapter.StatusSucceeded {
		t.Errorf("Status = %q, want succeeded", res.Status)
	}
	if res.Summary != "pong" {
		t.Errorf("Summary = %q, want the main agent's %q, not the subagent's", res.Summary, "pong")
	}
	if done := events[len(events)-1]; done.Kind != adapter.EventDone || done.Text != "pong" {
		t.Errorf("last event = %s %q, want done carrying the main agent's words", done.Kind, done.Text)
	}

	terminal := 0
	for i, ev := range events {
		if ev.Kind.Terminal() {
			terminal++
			if i != len(events)-1 {
				t.Errorf("terminal event %s at %d of %d", ev.Kind, i, len(events)-1)
			}
		}
	}
	if terminal != 1 {
		t.Errorf("got %d terminal events, want exactly 1 (kinds: %v)", terminal, kinds(events))
	}

	// What the subagent said and did is relayed as progress: never as the
	// agent's text, and its idle thread never as the agent idling.
	var relayed, idles int
	for _, ev := range events {
		onSub := strings.Contains(string(ev.Raw), subThread)
		switch {
		case ev.Kind == adapter.EventText && strings.Contains(ev.Text, subWords):
			t.Errorf("the subagent's message came through as the agent's text: %q", ev.Text)
		case ev.Kind == adapter.EventIdle && onSub:
			t.Errorf("the subagent's thread going idle came through as the agent idling: %q", ev.Text)
		case ev.Kind == adapter.EventIdle:
			idles++
		case ev.Kind == adapter.EventProgress && onSub:
			relayed++
		}
	}
	if idles != 1 {
		t.Errorf("got %d idle events, want the main thread's one", idles)
	}
	if relayed < 4 {
		t.Errorf("relayed %d subagent frames as progress, want its turn start, message, idle and turn end", relayed)
	}

	// Each thread's tokens are differenced against its own total and added.
	for _, ev := range events {
		if ev.Kind != adapter.EventUsage || ev.Usage == nil {
			continue
		}
		if u := ev.Usage; u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 || u.CacheWriteTokens < 0 {
			t.Errorf("negative usage increment %+v: a thread's total was differenced against another's", *u)
		}
	}
	if want := mainTotal.InputTokens + 3000; res.Usage.InputTokens != want {
		t.Errorf("Usage.InputTokens = %d, want %d (main thread %d + subagent 3000)",
			res.Usage.InputTokens, want, mainTotal.InputTokens)
	}
	if want := mainTotal.OutputTokens + 40; res.Usage.OutputTokens != want {
		t.Errorf("Usage.OutputTokens = %d, want %d", res.Usage.OutputTokens, want)
	}
}

// A turn/completed on the session's own thread for a turn that is not the one
// it started does not end it either. The turn id is only trusted once known.
func TestOwnTurnNeedsTheTurnItStarted(t *testing.T) {
	s := &session{threadID: "main", turnID: "t1"}
	cases := []struct {
		thread, turn string
		want         bool
	}{
		{"main", "t1", true},
		{"main", "", true},
		{"", "t1", true},
		{"main", "t2", false},
		{"sub", "t1", false},
		{"sub", "", false},
	}
	for _, c := range cases {
		if got := s.ownTurn(c.thread, c.turn); got != c.want {
			t.Errorf("ownTurn(%q, %q) = %v, want %v", c.thread, c.turn, got, c.want)
		}
	}
	early := &session{threadID: "main"}
	if !early.ownTurn("main", "t9") {
		t.Error("before turn/start's answer is recorded, the own thread's turn must still end the session")
	}
}
