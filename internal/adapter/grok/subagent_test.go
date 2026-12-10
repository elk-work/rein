package grok

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
)

// ark:rein#236, the Grok half. Grok's spawn_subagent runs a subagent on a
// session of its own, and that session's updates arrive on the same
// connection: its message chunks, its response_completed, its turn summary.
// The run cannot end on them (it ends on the reply to its own session/prompt),
// but before the fix the subagent's words joined the main agent's message and
// became the run's summary. Seen in ~/.rein/log/runs/arun-315913bc-….jsonl,
// whose second session id sent text, usage and a turn_completed.

const (
	grokSubSession = "01a04ff4-ffff-7000-8000-00000000c0de"
	grokSubWords   = "Review notes: nothing to change."
)

func grokNotify(t *testing.T, after, method string, params any) opStep {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return opStep{kind: opNotify, method: method, after: after, params: b}
}

func TestSubagentWordsAreNotTheSessionSummary(t *testing.T) {
	script := loadScript(t, "testdata/pong.jsonl")
	// Splice the subagent in right after the main agent's "pong" chunk and
	// before the main response_completed that flushes it.
	at, after := -1, ""
	for i, op := range script {
		if op.kind == opNotify && strings.Contains(string(op.params), `"agent_message_chunk"`) {
			at, after = i+1, op.after
		}
	}
	if at < 0 {
		t.Fatal("pong.jsonl no longer has the agent_message_chunk this test splices after")
	}
	update := func(u map[string]any) map[string]any {
		return map[string]any{"sessionId": grokSubSession, "update": u}
	}
	sub := []opStep{
		grokNotify(t, after, notifySessionUpdate, update(map[string]any{
			"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": grokSubWords}})),
		grokNotify(t, after, notifyXSessionNotification, update(map[string]any{
			"sessionUpdate": updResponseCompleted,
			"usage":         map[string]any{"input_tokens": 300, "output_tokens": 20, "cache_read_input_tokens": 0}})),
		grokNotify(t, after, notifyXSessionNotification, update(map[string]any{
			"sessionUpdate": updLastTurnSummary, "summary": grokSubWords})),
		grokNotify(t, after, notifyXSessionNotification, update(map[string]any{
			"sessionUpdate": updTurnCompleted, "stop_reason": "end_turn"})),
	}
	spliced := append([]opStep{}, script[:at]...)
	spliced = append(spliced, sub...)
	spliced = append(spliced, script[at:]...)

	a, ref := replayAdapter(t, "pong.jsonl")
	a.spawn = func(ctx context.Context, spec adapter.RunSpec) (*process, error) {
		p, proc := newPeer(t, spliced)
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

	if res.Status != adapter.StatusSucceeded {
		t.Errorf("Status = %q, want succeeded", res.Status)
	}
	if strings.Contains(res.Summary, grokSubWords) || !strings.Contains(strings.ToLower(res.Summary), "pong") {
		t.Errorf("Summary = %q, want the main agent's pong and none of the subagent's words", res.Summary)
	}
	sawPong := false
	for _, ev := range events {
		if ev.Kind == adapter.EventText {
			if strings.Contains(ev.Text, grokSubWords) {
				t.Errorf("the subagent's words came through as the agent's text: %q", ev.Text)
			}
			if strings.Contains(strings.ToLower(ev.Text), "pong") {
				sawPong = true
			}
		}
	}
	if !sawPong {
		t.Errorf("no text event carrying the main agent's pong; kinds: %v", kinds(events))
	}
	// The subagent's tokens are still the run's spend.
	var subUsage bool
	for _, ev := range events {
		if ev.Kind == adapter.EventUsage && ev.Usage != nil && ev.Usage.OutputTokens == 20 &&
			strings.Contains(string(ev.Raw), grokSubSession) {
			subUsage = true
		}
	}
	if !subUsage {
		t.Error("the subagent's response usage was dropped; it is the run's spend")
	}
}
