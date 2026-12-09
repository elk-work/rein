//go:build !windows

package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// A stand-in agent replaying a recording of OpenCode 2.4.5's ACP
// (../opencode/testdata, made by record.mjs): plain ACP is what a Profile
// session speaks, and OpenCode's recordings are the plainest on file. Each
// agent frame waits for the client frame recorded before it, matched in order
// by method. The probe's session/set_config_option calls, which a Profile
// session never makes, are dropped with their answers.

const setConfig = "session/set_config_option"

type op struct {
	await  string // a client method to wait for
	reply  string // or the id of an agent request to wait for the answer to
	recID  string // the recorded id of the awaited client request
	frame  map[string]json.RawMessage
	inResp string // for a frame answering a client request: its recorded id
	raw    string // or a line written as it is
}

// loadRecording splits a recording into one script per process.
func loadRecording(t *testing.T, name string) [][]op {
	t.Helper()
	f, err := os.Open("../opencode/testdata/" + name + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var procs [][]op
	var cur []op
	dropped := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var rec struct {
			Dir string                     `json:"dir"`
			Msg map[string]json.RawMessage `json:"msg"`
		}
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		var method string
		_ = json.Unmarshal(rec.Msg["method"], &method)
		id := string(rec.Msg["id"])
		switch rec.Dir {
		case "exit":
			procs, cur = append(procs, cur), nil
		case "client":
			switch {
			case method == setConfig:
				dropped[id] = true
			case method != "":
				cur = append(cur, op{await: method, recID: id})
			default:
				cur = append(cur, op{reply: id})
			}
		case "agent":
			if method == "" && dropped[id] {
				continue
			}
			o := op{frame: rec.Msg}
			if method == "" {
				o.inResp = id
			}
			cur = append(cur, o)
		}
	}
	if len(cur) > 0 {
		procs = append(procs, cur)
	}
	return procs
}

type peer struct {
	out    io.WriteCloser
	outMu  sync.Mutex
	msgs   chan Message
	exited chan struct{}

	mu   sync.Mutex
	got  []Message
	live map[string]json.RawMessage
}

// newPeer starts a stand-in process playing script.
func newPeer(t *testing.T, script []op) (*peer, *Process) {
	toPeerR, toPeerW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	p := &peer{out: toClientW, msgs: make(chan Message, 64), exited: make(chan struct{}),
		live: map[string]json.RawMessage{}}
	go func() {
		defer close(p.msgs)
		dec := json.NewDecoder(toPeerR)
		for {
			var m Message
			if dec.Decode(&m) != nil {
				return
			}
			p.mu.Lock()
			p.got = append(p.got, m)
			p.mu.Unlock()
			p.msgs <- m
		}
	}()
	go p.play(script)
	var once sync.Once
	proc := &Process{Stdin: toPeerW, Stdout: toClientR,
		Wait: func() error { <-p.exited; return nil },
		Kill: func() { once.Do(func() { _ = toPeerR.Close() }) }}
	t.Cleanup(proc.Kill)
	return p, proc
}

func (p *peer) play(script []op) {
	defer func() {
		for range p.msgs { // wait for the client to close stdin
		}
		_ = p.out.Close()
		close(p.exited)
	}()
	var stash []Message
	next := func(match func(Message) bool) bool {
		for i, m := range stash {
			if match(m) {
				stash = append(stash[:i], stash[i+1:]...)
				return true
			}
		}
		timeout := time.After(10 * time.Second)
		for {
			select {
			case m, ok := <-p.msgs:
				if !ok {
					return false
				}
				if match(m) {
					return true
				}
				stash = append(stash, m)
			case <-timeout:
				return false
			}
		}
	}
	for _, o := range script {
		switch {
		case o.await != "":
			var id json.RawMessage
			if !next(func(m Message) bool { id = m.ID; return m.Method == o.await }) {
				return
			}
			p.mu.Lock()
			p.live[o.recID] = id
			p.mu.Unlock()
		case o.reply != "":
			if !next(func(m Message) bool { return m.Method == "" && string(m.ID) == o.reply }) {
				return
			}
		case o.raw != "":
			p.outMu.Lock()
			_, _ = io.WriteString(p.out, o.raw)
			p.outMu.Unlock()
		default:
			frame := map[string]json.RawMessage{}
			for k, v := range o.frame {
				frame[k] = v
			}
			if o.inResp != "" {
				p.mu.Lock()
				frame["id"] = p.live[o.inResp]
				p.mu.Unlock()
			}
			b, _ := json.Marshal(frame)
			p.outMu.Lock()
			_, _ = p.out.Write(append(b, '\n'))
			p.outMu.Unlock()
		}
	}
}

// sent is every frame the client sent with method.
func (p *peer) sent(method string) []Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Message
	for _, m := range p.got {
		if m.Method == method {
			out = append(out, m)
		}
	}
	return out
}

// answers is every answer the client gave an agent request.
func (p *peer) answers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, m := range p.got {
		if m.Method == "" {
			out = append(out, string(m.Result))
		}
	}
	return out
}

// start opens a Profile session on a stand-in playing script.
func start(t *testing.T, spec adapter.RunSpec, script []op) (*Session, *peer, error) {
	t.Helper()
	var p *peer
	prof := Profile{Kind: "plain", Start: func(context.Context, adapter.RunSpec) (*Process, error) {
		var proc *Process
		p, proc = newPeer(t, script)
		return proc, nil
	}}
	s, err := NewSession(t.Context(), prof, spec)
	return s, p, err
}

func liveSpec(t *testing.T) adapter.RunSpec {
	return adapter.RunSpec{RunID: "run-1", WorktreeDir: t.TempDir(), Live: true,
		PermissionMode: adapter.PermissionFull, Prompt: "Say hello.", SystemPrompt: "You are building."}
}

// until reads events up to and including the first of kind.
func until(t *testing.T, s *Session, kind adapter.EventKind) []adapter.Event {
	t.Helper()
	var evs []adapter.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatalf("events closed before %s; got %v", kind, evs)
			}
			evs = append(evs, ev)
			if ev.Kind == kind {
				return evs
			}
			if ev.Kind.Terminal() {
				t.Fatalf("terminal %s before %s: %v", ev.Kind, kind, ev.Err)
			}
		case <-timeout:
			t.Fatalf("no %s within 10s; got %v", kind, evs)
		}
	}
}

func count(evs []adapter.Event, kind adapter.EventKind) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// closeSession interrupts s and drains it to its end.
func closeSession(t *testing.T, s *Session) adapter.Result {
	t.Helper()
	if err := s.Interrupt(t.Context()); err != nil {
		t.Fatal(err)
	}
	go func() {
		for range s.Events() {
		}
	}()
	done := make(chan adapter.Result, 1)
	go func() {
		r, err := s.Wait()
		if err != nil {
			t.Errorf("Wait after Interrupt = %v, want a clean end", err)
		}
		done <- r
	}()
	select {
	case r := <-done:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the session did not end after Interrupt")
		return adapter.Result{}
	}
}

// One process across turns: each prompt is a turn that ends with a turn end,
// the session takes the next message by Send, and the ask policy answers the
// free shell commands itself.
func TestLiveMultiTurn(t *testing.T) {
	s, p, err := start(t, liveSpec(t), loadRecording(t, "plan-then-build")[0])
	if err != nil {
		t.Fatal(err)
	}
	if s.ID() != "ses_db13da4e7ffe3I2SU7qP1ODUBo" {
		t.Errorf("ID = %q, want the agent's own", s.ID())
	}
	first := until(t, s, adapter.EventTurnEnd)
	if count(first, adapter.EventText) == 0 || count(first, adapter.EventToolUse) == 0 {
		t.Errorf("first turn: %v, want text and a tool call", first)
	}
	if te := first[len(first)-1].TurnEnd; te == nil || te.Text == "" || te.Stopped {
		t.Errorf("first turn end = %+v, want the agent's closing words", te)
	}
	if err := s.Send(t.Context(), "Go ahead with that plan."); err != nil {
		t.Fatal(err)
	}
	second := until(t, s, adapter.EventTurnEnd)
	if n := count(second, adapter.EventPermissionRequest); n != 0 {
		t.Errorf("%d asks raised: the free shell commands should be answered by the policy", n)
	}
	if got := p.answers(); len(got) != 2 || !strings.Contains(got[0], `"optionId":"once"`) {
		t.Errorf("answers = %v, want both shell commands allowed once", got)
	}
	prompts := p.sent("session/prompt")
	if len(prompts) != 2 || !strings.Contains(string(prompts[0].Params), "You are building.") ||
		strings.Contains(string(prompts[1].Params), "You are building.") ||
		!strings.Contains(string(prompts[1].Params), "Go ahead with that plan.") {
		t.Errorf("prompts = %v, want the system prompt on the first only", prompts)
	}
	if r := closeSession(t, s); r.Status != adapter.StatusInterrupted || r.SessionID != s.ID() {
		t.Errorf("result = %+v", r)
	}
}

// Loading a session the agent no longer has is ErrSessionNotFound.
func TestLostSessionIsNotFound(t *testing.T) {
	var kept []op
	newID := ""
	for _, o := range loadRecording(t, "lost-session")[0] {
		switch {
		case o.await == "session/new":
			newID = o.recID // the probe opened a session first; a resume does not
		case newID != "" && o.inResp == newID:
		default:
			kept = append(kept, o)
		}
	}
	spec := liveSpec(t)
	spec.Prompt, spec.ResumeID = "", "ses_doesnotexist000000000000"
	if _, _, err := start(t, spec, kept); !errors.Is(err, adapter.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
}

// session/load replays the conversation before it answers: none of it is
// news, and the next turn's closing words are the new turn's alone.
func TestLoadSuppressesTheReplay(t *testing.T) {
	spec := liveSpec(t)
	spec.Prompt, spec.ResumeID = "", "ses_db13cee97ffedvLHz5slHQ94SE"
	s, p, err := start(t, spec, loadRecording(t, "restart-load")[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Send(t.Context(), "What word did I ask you to remember?"); err != nil {
		t.Fatal(err)
	}
	evs := until(t, s, adapter.EventTurnEnd)
	if evs[0].Kind != adapter.EventProgress || !strings.Contains(evs[0].Text, "skipped 3 replayed") {
		t.Errorf("first event = %+v, want the skipped replay counted", evs[0])
	}
	for _, ev := range evs {
		if strings.Contains(ev.Text, "OK") || strings.Contains(ev.Text, "Remember the word") {
			t.Errorf("replayed history reached the stream: %+v", ev)
		}
	}
	if te := evs[len(evs)-1].TurnEnd; te == nil || !strings.Contains(te.Text, "kestrel") {
		t.Errorf("turn end = %+v, want the new answer", te)
	}
	if strings.Contains(string(p.sent("session/prompt")[0].Params), "You are building.") {
		t.Error("a loaded session was given the system prompt again")
	}
	closeSession(t, s)
}

// StopTurn cancels the turn and keeps the session: the turn ends stopped and
// the next message runs as before.
func TestStopTurnKeepsTheSession(t *testing.T) {
	spec := liveSpec(t)
	spec.Prompt = "Write a 2000-word essay on the history of lighthouses into essay.md."
	s, _, err := start(t, spec, loadRecording(t, "stop-continue")[0])
	if err != nil {
		t.Fatal(err)
	}
	until(t, s, adapter.EventToolUse)
	if err := s.StopTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	evs := until(t, s, adapter.EventTurnEnd)
	if te := evs[len(evs)-1].TurnEnd; !te.Stopped {
		t.Errorf("turn end = %+v, want stopped", te)
	}
	if err := s.Send(t.Context(), "Stop that. Just reply with the word done."); err != nil {
		t.Fatal(err)
	}
	evs = until(t, s, adapter.EventTurnEnd)
	if te := evs[len(evs)-1].TurnEnd; te.Stopped || !strings.Contains(te.Text, "done") {
		t.Errorf("turn end = %+v, want the next turn's answer", te)
	}
	closeSession(t, s)
}

func TestPick(t *testing.T) {
	opts := []option{{OptionID: "r", Kind: "reject_once"}, {OptionID: "a", Kind: "allow_once"}}
	if got, ok := pick(opts, true, false); !ok || got != "a" {
		t.Errorf("pick allow = %q/%v", got, ok)
	}
	if got, ok := pick(opts, false, false); !ok || got != "r" {
		t.Errorf("pick reject = %q/%v", got, ok)
	}
	always := []option{{OptionID: "x", Kind: "allow_always"}}
	if got, ok := pick(always, true, true); !ok || got != "x" {
		t.Errorf("a permission mode falls back to always = %q/%v", got, ok)
	}
	if got, ok := pick(always, true, false); ok {
		t.Errorf("a once-only answer picked a standing grant %q", got)
	}
	if _, ok := pick(nil, true, true); ok {
		t.Error("an empty option list produced a choice")
	}
}

// untilPrompt is script up to and including the first prompt, then nothing.
func untilPrompt(script []op) []op {
	for i, o := range script {
		if o.await == "session/prompt" {
			return append([]op(nil), script[:i+1]...)
		}
	}
	return script
}

// drain reads s to its end and returns its last event.
func drain(t *testing.T, s *Session) adapter.Event {
	t.Helper()
	var last adapter.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return last
			}
			last = ev
		case <-timeout:
			t.Fatal("the session did not end")
		}
	}
}

// An install raises an install ask; the person's answer, either way, is the
// once option, never a standing grant.
func TestInstallAsks(t *testing.T) {
	for _, allow := range []bool{true, false} {
		s, p, err := start(t, liveSpec(t), loadRecording(t, "install-asks")[0])
		if err != nil {
			t.Fatal(err)
		}
		evs := until(t, s, adapter.EventPermissionRequest)
		ask := evs[len(evs)-1].Permission
		if ask.Kind != "install" {
			t.Fatalf("ask = %+v, want an install ask", ask)
		}
		if err := s.Respond(t.Context(), adapter.PermissionResponse{ID: ask.ID, Allow: allow}); err != nil {
			t.Fatal(err)
		}
		until(t, s, adapter.EventTurnEnd)
		want := `"optionId":"reject"`
		if allow {
			want = `"optionId":"once"`
		}
		if got := p.answers(); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("allow=%v: answers = %v, want %s", allow, got, want)
		}
		closeSession(t, s)
	}
}

// A stop with an ask open answers it cancelled and reports it withdrawn.
func TestStopWithdrawsTheAsk(t *testing.T) {
	s, p, err := start(t, liveSpec(t), loadRecording(t, "install-asks")[0])
	if err != nil {
		t.Fatal(err)
	}
	evs := until(t, s, adapter.EventPermissionRequest)
	id := evs[len(evs)-1].Permission.ID
	if err := s.StopTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	evs = until(t, s, adapter.EventTurnEnd)
	withdrawn := false
	for _, ev := range evs {
		if ev.Permission != nil && ev.Permission.ID == id && ev.Permission.Withdrawn {
			withdrawn = true
		}
	}
	if !withdrawn || !evs[len(evs)-1].TurnEnd.Stopped {
		t.Errorf("events = %v, want the ask withdrawn and a stopped turn end", evs)
	}
	if got := p.answers(); len(got) != 1 || !strings.Contains(got[0], `"cancelled"`) {
		t.Errorf("answers = %v, want cancelled", got)
	}
	closeSession(t, s)
}

// The policy answers a free command for this call only: offered nothing but
// allow_always, it answers cancelled rather than grant a standing permission.
func TestPolicyNeverGrantsAStandingPermission(t *testing.T) {
	script := loadRecording(t, "install-asks")[0]
	for i, o := range script {
		var method string
		_ = json.Unmarshal(o.frame["method"], &method)
		if method == "session/request_permission" {
			frame := map[string]json.RawMessage{}
			for k, v := range o.frame {
				frame[k] = v
			}
			frame["params"] = json.RawMessage(`{"sessionId":"s","toolCall":{"toolCallId":"t","title":"ls",` +
				`"kind":"execute","rawInput":{"command":"ls"}},"options":[{"optionId":"always","kind":"allow_always"}]}`)
			script[i].frame = frame
		}
	}
	s, p, err := start(t, liveSpec(t), script)
	if err != nil {
		t.Fatal(err)
	}
	until(t, s, adapter.EventTurnEnd)
	if got := p.answers(); len(got) != 1 || !strings.Contains(got[0], `"cancelled"`) {
		t.Errorf("answers = %v, want cancelled", got)
	}
	closeSession(t, s)
}

// A provider's refusal ends the turn in the provider's words; the session
// takes the next message.
func TestProviderRefusalEndsTheTurn(t *testing.T) {
	s, _, err := start(t, liveSpec(t), loadRecording(t, "provider-refusal")[0])
	if err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 2; turn++ {
		if turn == 1 {
			if err := s.Send(t.Context(), "again"); err != nil {
				t.Fatalf("the session did not survive the refusal: %v", err)
			}
		}
		evs := until(t, s, adapter.EventTurnEnd)
		if te := evs[len(evs)-1].TurnEnd; !strings.Contains(te.Text, "This request requires more credits") {
			t.Errorf("turn end = %+v, want the provider's words", te)
		}
	}
	closeSession(t, s)
}

// A prompt answered with -32000, the code the connection also uses for its
// own end, is still the agent refusing: the turn ends, the session lives.
func TestRequestFailedCodeEndsOnlyTheTurn(t *testing.T) {
	script := loadRecording(t, "provider-refusal")[0]
	for i, o := range script {
		if e, ok := o.frame["error"]; ok {
			frame := map[string]json.RawMessage{}
			for k, v := range o.frame {
				frame[k] = v
			}
			frame["error"] = json.RawMessage(strings.Replace(string(e), "-32603", "-32000", 1))
			script[i].frame = frame
		}
	}
	s, _, err := start(t, liveSpec(t), script)
	if err != nil {
		t.Fatal(err)
	}
	evs := until(t, s, adapter.EventTurnEnd)
	if te := evs[len(evs)-1].TurnEnd; !strings.Contains(te.Text, "This request requires more credits") {
		t.Errorf("turn end = %+v, want the agent's message", te)
	}
	if err := s.Send(t.Context(), "again"); err != nil {
		t.Fatalf("the session did not survive: %v", err)
	}
	closeSession(t, s)
}

// A turn that stops for anything but end_turn or cancelled (here the token
// limit) is Failed: the run loop must not report it as "Done for now".
func TestBadStopReasonTurnEndIsFailed(t *testing.T) {
	script := loadRecording(t, "plan-then-build")[0]
	for i, o := range script {
		if r, ok := o.frame["result"]; ok && strings.Contains(string(r), `"stopReason":"end_turn"`) {
			frame := map[string]json.RawMessage{}
			for k, v := range o.frame {
				frame[k] = v
			}
			frame["result"] = json.RawMessage(strings.Replace(string(r), `"end_turn"`, `"max_tokens"`, 1))
			script[i].frame = frame
			break
		}
	}
	s, _, err := start(t, liveSpec(t), script)
	if err != nil {
		t.Fatal(err)
	}
	evs := until(t, s, adapter.EventTurnEnd)
	if te := evs[len(evs)-1].TurnEnd; !te.Failed || !strings.Contains(te.Text, "token limit") {
		t.Errorf("turn end = %+v, want Failed at the token limit", te)
	}
	closeSession(t, s)
}

// A line that is not JSON ends the read loop while the process lives: the
// session ends failed rather than wait on a turn that can never end.
func TestGarbageOnStdoutEndsTheSession(t *testing.T) {
	script := append(untilPrompt(loadRecording(t, "install-asks")[0]), op{raw: "not json\n"})
	s, _, err := start(t, liveSpec(t), script)
	if err != nil {
		t.Fatal(err)
	}
	last := drain(t, s)
	r, werr := s.Wait()
	if last.Kind != adapter.EventError || r.Status != adapter.StatusFailed || werr == nil {
		t.Errorf("end = %v / %s / %v, want failed", last.Kind, r.Status, werr)
	}
}

// A turn with no word from the agent for Timeouts.Idle ends the session
// timed out.
func TestIdleTurnTimesOut(t *testing.T) {
	spec := liveSpec(t)
	spec.Timeouts.Idle = 300 * time.Millisecond
	s, p, err := start(t, spec, untilPrompt(loadRecording(t, "install-asks")[0]))
	if err != nil {
		t.Fatal(err)
	}
	last := drain(t, s)
	r, werr := s.Wait()
	if last.Kind != adapter.EventError || r.Status != adapter.StatusTimedOut || werr == nil ||
		!strings.Contains(werr.Error(), "no event from the agent for 300ms") {
		t.Errorf("end = %v / %s / %v, want timed out", last.Kind, r.Status, werr)
	}
	if len(p.sent("session/cancel")) != 1 {
		t.Error("the idle guard sent no session/cancel")
	}
}

// An ask open longer than Idle is the person thinking: answering it does not
// end the session, and the guard counts from the answer.
func TestIdleWaitsOutAnOpenAsk(t *testing.T) {
	spec := liveSpec(t)
	spec.Timeouts.Idle = 200 * time.Millisecond
	s, _, err := start(t, spec, loadRecording(t, "install-asks")[0])
	if err != nil {
		t.Fatal(err)
	}
	evs := until(t, s, adapter.EventPermissionRequest)
	time.Sleep(600 * time.Millisecond)
	if err := s.Respond(t.Context(), adapter.PermissionResponse{ID: evs[len(evs)-1].Permission.ID}); err != nil {
		t.Fatalf("the session ended while the ask was open: %v", err)
	}
	until(t, s, adapter.EventTurnEnd)
	closeSession(t, s)
}

// A one-turn run gone quiet ends timed out, even when the agent answers the
// guard's cancel as an ordinary cancelled turn.
func TestOneTurnIdleTimesOut(t *testing.T) {
	script := untilPrompt(loadRecording(t, "install-asks")[0])
	promptID := script[len(script)-1].recID
	script = append(script, op{await: "session/cancel"},
		op{frame: map[string]json.RawMessage{"jsonrpc": json.RawMessage(`"2.0"`),
			"result": json.RawMessage(`{"stopReason":"cancelled"}`)}, inResp: promptID})
	spec := liveSpec(t)
	spec.Live = false
	spec.Timeouts.Idle = 300 * time.Millisecond
	s, _, err := start(t, spec, script)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	r, werr := s.Wait()
	if r.Status != adapter.StatusTimedOut || werr == nil || !strings.Contains(werr.Error(), "no event from the agent") {
		t.Errorf("end = %s / %v, want timed out", r.Status, werr)
	}
}

// A stop that withdraws a long-open ask restarts the idle clock: the guard
// counts from the withdrawal, not from the agent's last word before the ask,
// so it never ends the session in the moment before the agent answers the
// cancel.
func TestWithdrawingAnAskRestartsTheIdleClock(t *testing.T) {
	spec := liveSpec(t)
	spec.Timeouts.Idle = time.Hour // the guard never fires; the clock is read directly
	s, _, err := start(t, spec, loadRecording(t, "install-asks")[0])
	if err != nil {
		t.Fatal(err)
	}
	until(t, s, adapter.EventPermissionRequest)
	time.Sleep(300 * time.Millisecond)
	s.cancelAsks()
	s.mu.Lock()
	quiet := time.Since(s.lastEvent)
	s.mu.Unlock()
	if quiet > 100*time.Millisecond {
		t.Errorf("the idle clock reads %s quiet right after the ask was withdrawn", quiet)
	}
	if err := s.StopTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	until(t, s, adapter.EventTurnEnd)
	closeSession(t, s)
}
