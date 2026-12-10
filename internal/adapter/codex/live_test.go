package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// Live sessions (an Elk V2 build) on the replay peer. The first turn and the
// handshake are the pong recording; later turns are frames shaped like its
// own (subagent_test.go does the same), because the recording has one turn.

const pongThread = "01a04fd8-a5d3-7121-b424-95d125bd49b1"

func replyStep(t *testing.T, method string, result any) opStep {
	t.Helper()
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return opStep{kind: opReply, method: method, result: b}
}

func turnObj(id, status string) map[string]any {
	return map[string]any{"id": id, "items": []any{}, "status": status}
}

// laterTurn is one more turn on the pong thread: turn/start's answer, then
// the turn saying words and ending with status. inputTotal is the thread's
// running input total once it has.
func laterTurn(t *testing.T, id, words, status string, inputTotal int) []opStep {
	t.Helper()
	steps := []opStep{
		replyStep(t, methodTurnStart, map[string]any{"turn": turnObj(id, "inProgress")}),
		notifyStep(t, notifyTurnStarted, map[string]any{"threadId": pongThread, "turn": turnObj(id, "inProgress")}),
	}
	if status == turnInterrupt {
		// Something to hand over while the stop is being asked for: the
		// read loop waits on the caller with it.
		steps = append(steps,
			notifyStep(t, notifyItemStarted, map[string]any{"threadId": pongThread, "turnId": id,
				"item": map[string]any{"type": "reasoning", "id": "rs_" + id}}),
			replyStep(t, methodTurnInterrupt, map[string]any{}))
	}
	steps = append(steps,
		notifyStep(t, notifyItemCompleted, map[string]any{"threadId": pongThread, "turnId": id,
			"item": map[string]any{"type": "agentMessage", "id": "msg_" + id, "phase": "final_answer", "text": words}}),
		notifyStep(t, notifyThreadTokenUsage, map[string]any{"threadId": pongThread, "turnId": id,
			"tokenUsage": map[string]any{"total": map[string]any{"inputTokens": inputTotal, "outputTokens": 1}}}),
		notifyStep(t, notifyTurnCompleted, map[string]any{"threadId": pongThread, "turn": turnObj(id, status)}),
	)
	return steps
}

// livePong is the pong recording as a build sees it: the thread took the
// approval policy a build asks for.
func livePong(t *testing.T) []opStep {
	t.Helper()
	script := loadScript(t, "testdata/pong.jsonl")
	for i, op := range script {
		if op.kind == opReply && op.method == methodThreadStart {
			var res map[string]any
			_ = json.Unmarshal(op.result, &res)
			res["approvalPolicy"] = string(approvalUntrusted)
			script[i].result, _ = json.Marshal(res)
		}
	}
	return script
}

// resumePrefix is the pong recording's handshake with its thread/start
// answered as a thread/resume on model.
func resumePrefix(t *testing.T, model string) []opStep {
	t.Helper()
	for i, op := range livePong(t) {
		if op.kind == opReply && op.method == methodThreadStart {
			var res map[string]any
			_ = json.Unmarshal(op.result, &res)
			res["model"], res["approvalPolicy"] = model, string(approvalUntrusted)
			out := append([]opStep{}, livePong(t)[:i]...)
			return append(out, replyStep(t, methodThreadResume, res))
		}
	}
	t.Fatal("pong.jsonl has no thread/start answer")
	return nil
}

func scriptedAdapter(t *testing.T, script []opStep) (*Adapter, *peerRef) {
	t.Helper()
	a := New()
	a.heartbeat = time.Hour
	ref := &peerRef{}
	a.spawn = func(ctx context.Context, spec adapter.RunSpec) (*process, error) {
		p, proc := newPeer(t, script)
		ref.set(p)
		return proc, nil
	}
	return a, ref
}

func liveSpec() adapter.RunSpec {
	spec := baseSpec(adapter.PermissionFull)
	spec.Live, spec.Model = true, "gpt-6.2-sol"
	return spec
}

// pump reads a session's events into a buffer, so the read loop is never
// held up while a test calls into the session.
func pump(sess adapter.Session) <-chan adapter.Event {
	ch := make(chan adapter.Event, 1000)
	go func() {
		defer close(ch)
		for ev := range sess.Events() {
			ch <- ev
		}
	}()
	return ch
}

// until reads events up to the first of kind, failing on a terminal one
// unless that is what is wanted.
func until(t *testing.T, ch <-chan adapter.Event, kind adapter.EventKind) (adapter.Event, []adapter.Event) {
	t.Helper()
	var seen []adapter.Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("events closed before %s; saw %v", kind, kinds(seen))
			}
			seen = append(seen, ev)
			if ev.Kind == kind {
				return ev, seen
			}
			if ev.Kind.Terminal() {
				t.Fatalf("session ended (%s: %s) before %s", ev.Kind, ev.Text, kind)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s in 10s; saw %v", kind, kinds(seen))
		}
	}
}

func (p *peer) clientCalls(method string) []wireMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []wireMessage
	for _, m := range p.sent {
		if m.Method == method {
			out = append(out, m)
		}
	}
	return out
}

func TestLiveTwoTurnsOnOneThread(t *testing.T) {
	script := append(livePong(t), laterTurn(t, "turn-2", "second", turnCompleted, 30000)...)
	a, ref := scriptedAdapter(t, script)
	if !a.LiveSessions() {
		t.Fatal("codex does not serve live sessions")
	}
	sess, err := a.Start(context.Background(), liveSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ch := pump(sess)

	ev, _ := until(t, ch, adapter.EventTurnEnd)
	if ev.TurnEnd == nil || ev.TurnEnd.Stopped || ev.TurnEnd.Failed || ev.Text != "pong" {
		t.Fatalf("first turn end = %+v %q, want pong, not stopped", ev.TurnEnd, ev.Text)
	}
	if err := sess.Send(context.Background(), "again"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	ev, seen := until(t, ch, adapter.EventTurnEnd)
	if ev.Text != "second" {
		t.Errorf("second turn end text = %q, want second", ev.Text)
	}
	if u, ok := firstOfKind(seen, adapter.EventUsage); !ok || u.Usage.Model == "" {
		t.Errorf("the second turn reported no usage with a model: %+v", u.Usage)
	}

	starts := ref.get(t).clientCalls(methodTurnStart)
	if len(starts) != 2 {
		t.Fatalf("%d turn/start calls, want 2", len(starts))
	}
	for i, m := range starts {
		var p turnStartParams
		_ = json.Unmarshal(m.Params, &p)
		if p.ThreadID != pongThread || p.Model != "gpt-6.2-sol" {
			t.Errorf("turn/start %d = %+v, want thread %s on gpt-6.2-sol", i, p, pongThread)
		}
	}
	if _, ok := ref.clientCall(t, methodThreadResume); ok {
		t.Error("the second turn resumed the thread instead of starting a turn on it")
	}

	// Between turns, Interrupt ends the session at once.
	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	ev, _ = until(t, ch, adapter.EventDone)
	if ev.Result.Status != adapter.StatusInterrupted || ev.Result.SessionID != pongThread {
		t.Errorf("result = %+v, want interrupted on %s", ev.Result, pongThread)
	}
}

func TestLiveStopTurnKeepsTheSession(t *testing.T) {
	script := livePong(t)
	script = append(script, laterTurn(t, "turn-2", "partial", turnInterrupt, 30000)...)
	script = append(script, laterTurn(t, "turn-3", "third", turnCompleted, 40000)...)
	a, ref := scriptedAdapter(t, script)
	sess, err := a.Start(context.Background(), liveSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Like the build loop, this goroutine both reads the events and calls
	// Send and StopTurn: neither may wait on the read loop.
	direct := sess.Events()
	until(t, direct, adapter.EventTurnEnd)
	if err := sess.Send(context.Background(), "a long job"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	ev, _ := until(t, direct, adapter.EventProgress) // turn started
	if ev.Text != "turn started" {
		t.Fatalf("first event of the second turn = %q, want turn started", ev.Text)
	}
	done := make(chan error, 1)
	go func() { done <- sess.(adapter.TurnStopper).StopTurn(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StopTurn: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopTurn waited on the read loop, which waits on this goroutine to take an event")
	}
	ch := pump(sess)
	ev, _ = until(t, ch, adapter.EventTurnEnd)
	if !ev.TurnEnd.Stopped {
		t.Errorf("stopped turn end = %+v, want Stopped", ev.TurnEnd)
	}
	var stop turnInterruptParams
	m, _ := ref.clientCall(t, methodTurnInterrupt)
	_ = json.Unmarshal(m.Params, &stop)
	if stop.ThreadID != pongThread || stop.TurnID != "turn-2" {
		t.Errorf("turn/interrupt = %+v, want turn-2 on %s", stop, pongThread)
	}

	if err := sess.Send(context.Background(), "next"); err != nil {
		t.Fatalf("Send after a stop: %v", err)
	}
	ev, _ = until(t, ch, adapter.EventTurnEnd)
	if ev.TurnEnd.Stopped || ev.Text != "third" {
		t.Errorf("turn after the stop = %+v %q, want third, not stopped", ev.TurnEnd, ev.Text)
	}
	_ = sess.Interrupt(context.Background())
}

// A Rein restart, or a build switching models: thread/resume on the stored
// id with the new model, idle until the next message, whose turn carries the
// model too. The resumed thread's earlier spend is not counted again.
func TestLiveResumeComesBackIdleOnTheNewModel(t *testing.T) {
	script := resumePrefix(t, "gpt-6-luna")
	script = append(script, notifyStep(t, notifyThreadTokenUsage, map[string]any{"threadId": pongThread,
		"tokenUsage": map[string]any{"total": map[string]any{"inputTokens": 50000, "outputTokens": 10}}}))
	script = append(script, laterTurn(t, "turn-r", "resumed", turnCompleted, 50100)...)
	a, ref := scriptedAdapter(t, script)
	spec := liveSpec()
	spec.Prompt, spec.ResumeID, spec.Model = "", pongThread, "gpt-6-luna"
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ch := pump(sess)
	if _, ok := ref.clientCall(t, methodTurnStart); ok {
		t.Fatal("a resume with no prompt started a turn; it must come back idle")
	}
	var resume threadResumeParams
	m, _ := ref.clientCall(t, methodThreadResume)
	_ = json.Unmarshal(m.Params, &resume)
	if resume.ThreadID != pongThread || resume.Model != "gpt-6-luna" || resume.Sandbox != sandboxFullAccess || resume.ApprovalPolicy != approvalUntrusted {
		t.Errorf("thread/resume = %+v, want %s on gpt-6-luna, full access, untrusted", resume, pongThread)
	}

	if err := sess.Send(context.Background(), "go on"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	ev, seen := until(t, ch, adapter.EventTurnEnd)
	if ev.Text != "resumed" {
		t.Errorf("turn end = %q, want resumed", ev.Text)
	}
	var p turnStartParams
	m, _ = ref.clientCall(t, methodTurnStart)
	_ = json.Unmarshal(m.Params, &p)
	if p.Model != "gpt-6-luna" || p.ThreadID != pongThread {
		t.Errorf("turn/start = %+v, want gpt-6-luna on %s", p, pongThread)
	}
	var in int64
	for _, e := range seen {
		if e.Kind == adapter.EventUsage {
			in += e.Usage.InputTokens
			if e.Usage.Model != "gpt-6-luna" {
				t.Errorf("usage model = %q, want gpt-6-luna", e.Usage.Model)
			}
		}
	}
	if in != 100 {
		t.Errorf("input tokens reported after the resume = %d, want only the new turn's 100", in)
	}
	_ = sess.Interrupt(context.Background())
}

func TestLiveResumeOfALostThreadIsSessionNotFound(t *testing.T) {
	script := resumePrefix(t, "gpt-6.2-sol")
	last := &script[len(script)-1]
	last.result = nil
	last.rpcErr = json.RawMessage(`{"code":-32600,"message":"no rollout found for thread id ` + pongThread + `"}`)
	a, _ := scriptedAdapter(t, script)
	spec := liveSpec()
	spec.Prompt, spec.ResumeID = "", pongThread
	if _, err := a.Start(context.Background(), spec); !errors.Is(err, adapter.ErrSessionNotFound) {
		t.Fatalf("Start = %v, want ErrSessionNotFound", err)
	}
}

// The run loop interrupts a session and only then reads its last events
// (runner.interrupt), so Interrupt between turns must not wait to hand over
// the terminal event.
func TestLiveInterruptBetweenTurnsReturnsBeforeItsEventIsRead(t *testing.T) {
	a, _ := scriptedAdapter(t, livePong(t))
	sess, err := a.Start(context.Background(), liveSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	until(t, sess.Events(), adapter.EventTurnEnd)
	done := make(chan error, 1)
	go func() { done <- sess.Interrupt(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Interrupt: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Interrupt waited for its terminal event to be read")
	}
	ev, _ := until(t, sess.Events(), adapter.EventDone)
	if ev.Result.Status != adapter.StatusInterrupted {
		t.Errorf("status = %q, want interrupted", ev.Result.Status)
	}
}

// The build loop resumes and sends at once, so the restored total can arrive
// after the turn has started: only that reading's last call is new spend.
func TestLiveResumeBaselineWhenTheTurnStartsFirst(t *testing.T) {
	script := resumePrefix(t, "gpt-6-luna")
	script = append(script,
		replyStep(t, methodTurnStart, map[string]any{"turn": turnObj("turn-r", "inProgress")}),
		notifyStep(t, notifyTurnStarted, map[string]any{"threadId": pongThread, "turn": turnObj("turn-r", "inProgress")}),
		notifyStep(t, notifyThreadTokenUsage, map[string]any{"threadId": pongThread, "turnId": "turn-r",
			"tokenUsage": map[string]any{
				"total": map[string]any{"inputTokens": 50100, "outputTokens": 11},
				"last":  map[string]any{"inputTokens": 100, "outputTokens": 1}}}),
		notifyStep(t, notifyTurnCompleted, map[string]any{"threadId": pongThread, "turn": turnObj("turn-r", turnCompleted)}),
	)
	a, _ := scriptedAdapter(t, script)
	spec := liveSpec()
	spec.Prompt, spec.ResumeID = "go on", pongThread // the turn starts in the handshake, before any reading
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, seen := until(t, pump(sess), adapter.EventTurnEnd)
	var in, out int64
	for _, e := range seen {
		if e.Kind == adapter.EventUsage {
			in, out = in+e.Usage.InputTokens, out+e.Usage.OutputTokens
		}
	}
	if in != 100 || out != 1 {
		t.Errorf("reported %d in, %d out after the resume; want the last call's 100 and 1", in, out)
	}
	_ = sess.Interrupt(context.Background())
}

// A turn Codex ends on the plan's usage limit says when the window resets,
// from the last rate-limit reading; without one it ends rate limited. The
// session lives on.
func TestLiveUsageLimitTurnEnd(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	failed := func(id, info string) []opStep {
		return []opStep{
			replyStep(t, methodTurnStart, map[string]any{"turn": turnObj(id, "inProgress")}),
			notifyStep(t, notifyTurnCompleted, map[string]any{"threadId": pongThread, "turn": map[string]any{
				"id": id, "items": []any{}, "status": turnFailed,
				"error": map[string]any{"message": "You've hit your usage limit.", "codexErrorInfo": info}}}),
		}
	}
	script := livePong(t)
	script = append(script, failed("turn-2", "rateLimitExceeded")...)
	script = append(script, notifyStep(t, notifyRateLimits, map[string]any{"rateLimits": map[string]any{
		"primary": map[string]any{"usedPercent": 100, "resetsAt": reset.Unix(), "windowDurationMins": 300}}}))
	script = append(script, failed("turn-3", "usageLimitExceeded")...)
	a, _ := scriptedAdapter(t, script)
	sess, err := a.Start(context.Background(), liveSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ch := pump(sess)
	until(t, ch, adapter.EventTurnEnd)

	_ = sess.Send(context.Background(), "two")
	ev, _ := until(t, ch, adapter.EventTurnEnd)
	if !ev.TurnEnd.RateLimited || ev.TurnEnd.Failed {
		t.Errorf("rateLimitExceeded turn end = %+v, want rate limited", ev.TurnEnd)
	}
	_ = sess.Send(context.Background(), "three")
	ev, _ = until(t, ch, adapter.EventTurnEnd)
	if !ev.TurnEnd.LimitUntil.Equal(reset) || ev.TurnEnd.Failed || ev.TurnEnd.RateLimited {
		t.Errorf("usageLimitExceeded turn end = %+v, want the window's reset %s", ev.TurnEnd, reset)
	}
	_ = sess.Interrupt(context.Background())
}

// ------------------------------------------------------------------ asks ---

func requestStep(t *testing.T, id int, method string, params any) opStep {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return opStep{kind: opRequest, method: method, params: b, wireID: json.RawMessage(fmt.Sprint(id))}
}

// askTurn is a second turn whose requests Codex sends one at a time, each
// waiting for its answer, then the turn's end.
func askTurn(t *testing.T, requests ...opStep) []opStep {
	t.Helper()
	steps := []opStep{replyStep(t, methodTurnStart, map[string]any{"turn": turnObj("turn-a", "inProgress")})}
	steps = append(steps, requests...)
	return append(steps, notifyStep(t, notifyTurnCompleted, map[string]any{"threadId": pongThread, "turn": turnObj("turn-a", turnCompleted)}))
}

func command(t *testing.T, id int, wt, line string) opStep {
	return requestStep(t, id, reqCommandApproval, map[string]any{"threadId": pongThread, "turnId": "turn-a",
		"itemId": fmt.Sprint("call_", id), "startedAtMs": 0, "command": line, "cwd": wt})
}

func elicitation(t *testing.T, id int, server, tool string) opStep {
	return requestStep(t, id, reqMCPElicitation, map[string]any{"threadId": pongThread, "turnId": "turn-a",
		"serverName": server, "mode": "form", "message": "Allow the " + server + " MCP server to run tool \"" + tool + "\"?",
		"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		"_meta":           map[string]any{"codex_approval_kind": "mcp_tool_call", "tool_name": tool, "tool_params": map[string]any{}}})
}

// askSession runs the pong turn, then sends a message whose turn carries the
// given requests, answering each ask with answer; it returns the asks and
// the answers Codex got, in order.
func askSession(t *testing.T, wt string, tracked []string, answer func(adapter.PermissionRequest) bool, requests ...opStep) ([]adapter.PermissionRequest, []wireMessage) {
	t.Helper()
	a, ref := scriptedAdapter(t, append(livePong(t), askTurn(t, requests...)...))
	spec := liveSpec()
	spec.WorktreeDir, spec.BaseTracked = wt, tracked
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Interrupt(context.Background())
	// Read and answer on one goroutine, as the build loop does.
	events := sess.Events()
	until(t, events, adapter.EventTurnEnd)
	if err := sess.Send(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	var asks []adapter.PermissionRequest
	for {
		select {
		case ev, ok := <-events:
			if !ok || ev.Kind.Terminal() {
				t.Fatalf("the session ended: %s", ev.Text)
			}
			if ev.Kind == adapter.EventPermissionRequest && !ev.Permission.Withdrawn {
				asks = append(asks, *ev.Permission)
				if err := sess.Respond(context.Background(), adapter.PermissionResponse{ID: ev.Permission.ID, Allow: answer(*ev.Permission)}); err != nil {
					t.Fatalf("Respond: %v", err)
				}
			}
			if ev.Kind == adapter.EventTurnEnd {
				return asks, ref.approvalAnswers(t)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the turn hung")
		}
	}
}

func decisionOf(t *testing.T, m wireMessage) string {
	t.Helper()
	if m.Error != nil {
		return "error"
	}
	var r struct {
		Decision string `json:"decision"`
		Action   string `json:"action"`
	}
	_ = json.Unmarshal(m.Result, &r)
	return r.Decision + r.Action
}

func TestLiveFreeCommandIsApprovedWithoutAsking(t *testing.T) {
	wt := t.TempDir()
	asks, answers := askSession(t, wt, nil, func(adapter.PermissionRequest) bool { return false },
		command(t, 1, wt, "/bin/zsh -lc 'ls -la'"),
		command(t, 2, wt, `/bin/zsh -lc "printf '%s' hi > new.txt"`))
	if len(asks) != 0 {
		t.Errorf("a command the ask policy frees asked: %+v", asks)
	}
	if len(answers) != 2 || decisionOf(t, answers[0]) != "accept" || decisionOf(t, answers[1]) != "accept" {
		t.Errorf("answers = %v, want two accepts", answers)
	}
}

func TestLiveAskAnswersReachCodex(t *testing.T) {
	wt := t.TempDir()
	asks, answers := askSession(t, wt, []string{"keep.txt"},
		func(p adapter.PermissionRequest) bool { return p.Kind == "delete" },
		command(t, 1, wt, "/bin/zsh -lc 'rm keep.txt'"),
		command(t, 2, wt, "/bin/zsh -lc 'git push origin main'"))
	if len(asks) != 2 || asks[0].Kind != "delete" || asks[1].Kind != "push" {
		t.Fatalf("asks = %+v, want a delete then a push", asks)
	}
	if asks[0].Sandboxed || asks[0].Tool != "shell" || asks[0].Summary == "" {
		t.Errorf("ask = %+v", asks[0])
	}
	if len(answers) != 2 || decisionOf(t, answers[0]) != "accept" || decisionOf(t, answers[1]) != "decline" {
		t.Errorf("answers = %v, want accept then decline", answers)
	}
}

// Under approvalPolicy untrusted, codex-cli 0.175.0 asks to run an MCP tool
// with an elicitation. A build's own Elk tools run free; another tool asks;
// any other elicitation is declined. None is left unanswered.
func TestLiveMCPToolCallsAreAnswered(t *testing.T) {
	wt := t.TempDir()
	asks, answers := askSession(t, wt, nil, func(adapter.PermissionRequest) bool { return true },
		elicitation(t, 1, "elk", "finish_build_task"),
		elicitation(t, 2, "probe", "mark"),
		requestStep(t, 3, reqMCPElicitation, map[string]any{"threadId": pongThread, "serverName": "probe", "mode": "form",
			"message": "Your name?", "requestedSchema": map[string]any{"type": "object"}}))
	if len(asks) != 1 || asks[0].Tool != "mcp__probe__mark" || asks[0].Kind != "unknown" {
		t.Errorf("asks = %+v, want one for probe's mark", asks)
	}
	if len(answers) != 3 || decisionOf(t, answers[0]) != "accept" || decisionOf(t, answers[1]) != "accept" || decisionOf(t, answers[2]) != "error" {
		t.Errorf("answers = %v, want accept, accept, declined", answers)
	}
}

func TestShellScriptReadsCodexsWrappedCommand(t *testing.T) {
	for line, want := range map[string]string{
		"/bin/zsh -lc 'rm keep.txt'":              "rm keep.txt",
		`/bin/zsh -lc "printf '%s' hi > new.txt"`: "printf '%s' hi > new.txt",
		`/bin/bash -lc 'echo '\''x'\'''`:          "echo 'x'",
		"rm keep.txt":                             "rm keep.txt",
		"/bin/zsh -lc 'a' 'b'":                    "/bin/zsh -lc 'a' 'b'",
		`/bin/zsh -lc "echo $HOME"`:               `/bin/zsh -lc "echo $HOME"`,
		"/bin/zsh -lc $(curl x)":                  "/bin/zsh -lc $(curl x)",
	} {
		if got := shellScript(line); got != want {
			t.Errorf("shellScript(%q) = %q, want %q", line, got, want)
		}
	}
}

// Codex 0.175.0 routes approvals to its own reviewer model unless told the
// person decides: a build says so on the thread and every turn, and does not
// start on a thread whose reviewer is anyone else.
func TestLiveApprovalsGoToThePerson(t *testing.T) {
	a, ref := scriptedAdapter(t, append(livePong(t), laterTurn(t, "turn-2", "second", turnCompleted, 30000)...))
	sess, err := a.Start(context.Background(), liveSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ch := pump(sess)
	until(t, ch, adapter.EventTurnEnd)
	_ = sess.Send(context.Background(), "again")
	until(t, ch, adapter.EventTurnEnd)
	var start threadStartParams
	m, _ := ref.clientCall(t, methodThreadStart)
	_ = json.Unmarshal(m.Params, &start)
	if start.ApprovalsReviewer != "user" || start.ApprovalPolicy != approvalUntrusted {
		t.Errorf("thread/start = %+v, want reviewer user, policy untrusted", start)
	}
	for _, m := range ref.get(t).clientCalls(methodTurnStart) {
		var p turnStartParams
		_ = json.Unmarshal(m.Params, &p)
		if p.ApprovalsReviewer != "user" {
			t.Errorf("turn/start = %+v, want reviewer user", p)
		}
	}
	_ = sess.Interrupt(context.Background())

	script := livePong(t)
	for i, op := range script {
		if op.kind == opReply && op.method == methodThreadStart {
			var res map[string]any
			_ = json.Unmarshal(op.result, &res)
			res["approvalsReviewer"] = "auto_review"
			script[i].result, _ = json.Marshal(res)
		}
	}
	a, _ = scriptedAdapter(t, script)
	var refusal *adapter.Refusal
	if _, err := a.Start(context.Background(), liveSpec()); !errors.As(err, &refusal) {
		t.Fatalf("Start on an auto_review thread = %v, want a refusal", err)
	}
}

// A network approval, input to a running terminal and a checkpoint for a
// person ask whatever the command's text, which the policy would free.
func TestLiveApprovalsThatAreNotACommandAsk(t *testing.T) {
	wt := t.TempDir()
	req := func(id int, extra map[string]any) opStep {
		p := map[string]any{"threadId": pongThread, "turnId": "turn-a", "itemId": fmt.Sprint("call_", id),
			"startedAtMs": 0, "command": "/bin/zsh -lc 'ls'", "cwd": wt}
		for k, v := range extra {
			p[k] = v
		}
		return requestStep(t, id, reqCommandApproval, p)
	}
	asks, answers := askSession(t, wt, nil, func(adapter.PermissionRequest) bool { return false },
		req(1, map[string]any{"networkApprovalContext": map[string]any{"host": "example.com", "protocol": "https"}}),
		req(2, map[string]any{"kind": "writeStdin"}),
		req(3, map[string]any{"kind": "humanCommand"}))
	if len(asks) != 3 || asks[0].Kind != "network" || asks[1].Kind != "unknown" || asks[2].Kind != "unknown" {
		t.Fatalf("asks = %+v, want network, unknown, unknown", asks)
	}
	for _, a := range asks {
		if a.Unattended {
			t.Errorf("ask %+v is unattended", a)
		}
	}
	if len(answers) != 3 || decisionOf(t, answers[0]) != "decline" {
		t.Errorf("answers = %v", answers)
	}
}

// A stop that comes right after a message, before or after its turn has
// started, stops that turn.
func TestLiveStopRightAfterSend(t *testing.T) {
	script := append(livePong(t), laterTurn(t, "turn-2", "partial", turnInterrupt, 30000)...)
	a, _ := scriptedAdapter(t, script)
	sess, err := a.Start(context.Background(), liveSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ch := pump(sess)
	until(t, ch, adapter.EventTurnEnd)
	_ = sess.Send(context.Background(), "a long job")
	if err := sess.(adapter.TurnStopper).StopTurn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ev, _ := until(t, ch, adapter.EventTurnEnd); !ev.TurnEnd.Stopped {
		t.Errorf("turn end = %+v, want Stopped", ev.TurnEnd)
	}
}
