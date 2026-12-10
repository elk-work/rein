package acp

// Session is one ACP agent process driven through Rein's adapter contract.
// An agent that speaks plain ACP (Gemini next, then the long tail) costs one
// [Profile]: how to start it, and a hook only where it departs from the
// protocol. Grok is a Profile; its x.ai extensions, plan-login check, turn
// totals and rate-limit report are its hooks. OpenCode is not: its turn is
// several prompts (a plan step, then the go-ahead, with
// session/set_config_option switching mode and model between them, and its
// own /goal commands), which is a turn driver of its own rather than a hook,
// so it keeps its session and shares the ask policy and [Conn].
//
// A session serves both of the run loop's shapes. Without RunSpec.Live it
// runs one turn on its prompt and ends with it, and Send is refused. With
// Live it holds the process across turns: a turn ends with a turn end, Send
// starts the next or queues behind the running one, and StopTurn cancels
// the turn and keeps the session.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/askpolicy"
)

// defaultStartup bounds the start, initialize and session/new or load; MCP
// servers connect during session/new.
const defaultStartup = 90 * time.Second

// continuePrompt is a one-turn session's prompt when it was given none: a
// resume that only carries on.
const continuePrompt = "Continue the work already in progress in this session."

// Session is one ACP agent process on a [Profile]: see the top of this file.
type Session struct {
	p       Profile
	spec    adapter.RunSpec
	proc    *Process
	conn    *Conn
	started time.Time

	events chan adapter.Event
	done   chan struct{}

	// emitMu serialises everything reaching the event channel: sequence
	// numbering, the pre-Start buffer, the close.
	emitMu       sync.Mutex
	seq          uint64
	buf          []adapter.Event
	opened       bool
	eventsClosed bool
	lastEmit     time.Time
	chunkTail    strings.Builder

	finishOnce sync.Once
	// turnMu is held by a live turn until its turn end is out, so the next
	// turn's events never come before it.
	turnMu sync.Mutex

	mu          sync.Mutex
	id          string
	model       string
	replaying   bool
	replayed    int
	preamble    string          // the system prompt, for a new session's first prompt
	message     strings.Builder // the agent's text since the last flush
	summary     string          // the turn's last words: its last text, or the agent's summary
	usage       adapter.Usage   // finished turns
	turn        adapter.Usage   // the running turn
	asks        map[string][]option
	withdrawn   []string // asks a stop cancelled, for the turn to report
	inTurn      bool
	stopping    bool
	queued      []string
	interrupted bool
	lastEvent   time.Time // the agent's last word, for the idle guard
	timedOut    string    // why the idle guard ended the session
	result      adapter.Result
	err         error
}

// NewSession starts the agent, opens an ACP session on it (session/new, or
// session/load of RunSpec.ResumeID with its replay suppressed) and returns
// once it is running. Cancelling ctx afterwards does not stop it.
func NewSession(ctx context.Context, p Profile, spec adapter.RunSpec) (*Session, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orDuration(spec.Timeouts.Startup, defaultStartup))
	defer cancel()
	proc, err := p.Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	s := &Session{p: p, spec: spec, proc: proc, conn: NewConn(proc.Stdout, proc.Stdin), started: time.Now(),
		events: make(chan adapter.Event), done: make(chan struct{}), asks: map[string][]option{}}
	if err := s.handshake(ctx); err != nil {
		s.abort()
		return nil, err
	}
	s.run()
	return s, nil
}

func (s *Session) handshake(ctx context.Context) error {
	go func() { _ = s.conn.Serve(s) }()

	var raw json.RawMessage
	if err := s.conn.Call(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		// No client filesystem or terminal: an agent given them would have
		// Rein police its paths, where the agent's own tools run under the
		// adapter's sandbox.
		"clientCapabilities": map[string]any{
			"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
	}, &raw); err != nil {
		return s.startupError("initialize", err)
	}
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(raw, &init)
	if init.ProtocolVersion != ProtocolVersion {
		return fmt.Errorf("%s: the agent speaks ACP %d; this client speaks %d", s.p.Kind, init.ProtocolVersion, ProtocolVersion)
	}
	if s.p.OnInitialize != nil {
		if err := s.p.OnInitialize(raw); err != nil {
			return err
		}
	}

	servers := MCPServers(s.spec.MCPServers)
	if s.spec.ResumeID != "" {
		if !init.AgentCapabilities.LoadSession {
			return fmt.Errorf("%w: this %s does not advertise loadSession, so a resume cannot be honoured",
				adapter.ErrNotSupported, s.p.Kind)
		}
		return s.load(ctx, servers)
	}

	params := map[string]any{"cwd": s.spec.WorktreeDir, "mcpServers": servers}
	if s.p.SessionMeta != nil {
		params["_meta"] = s.p.SessionMeta(s.spec)
	} else if s.spec.SystemPrompt != "" {
		s.preamble = s.spec.SystemPrompt + "\n\n---\n\n"
	}
	var res struct {
		SessionID string `json:"sessionId"`
		Models    struct {
			CurrentModelID string `json:"currentModelId"`
		} `json:"models"`
	}
	if err := s.conn.Call(ctx, "session/new", params, &res); err != nil {
		return s.startupError("session/new", err)
	}
	if res.SessionID == "" {
		return fmt.Errorf("%s: session/new returned no session id", s.p.Kind)
	}
	s.mu.Lock()
	s.id, s.model = res.SessionID, res.Models.CurrentModelID
	s.mu.Unlock()
	return nil
}

// load resumes RunSpec.ResumeID. session/load replays the whole conversation
// as session/update before it answers: history, not news, so the session is
// muted for the call and says only how much it skipped.
func (s *Session) load(ctx context.Context, servers []any) error {
	s.mu.Lock()
	s.id, s.replaying = s.spec.ResumeID, true
	s.mu.Unlock()
	err := s.conn.Call(ctx, "session/load", map[string]any{
		"sessionId": s.spec.ResumeID, "cwd": s.spec.WorktreeDir, "mcpServers": servers}, nil)
	s.mu.Lock()
	s.replaying = false
	replayed := s.replayed
	s.message.Reset()
	s.mu.Unlock()
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && strings.Contains(strings.ToLower(rpcErr.Message), "session not found") {
		return fmt.Errorf("%w: %s has no session %s", adapter.ErrSessionNotFound, s.p.Kind, s.spec.ResumeID)
	}
	if err != nil {
		return s.startupError("session/load "+s.spec.ResumeID, err)
	}
	s.Emit(adapter.Event{Kind: adapter.EventProgress,
		Text: fmt.Sprintf("resumed session %s; skipped %d replayed history updates", s.spec.ResumeID, replayed)})
	return nil
}

func (s *Session) startupError(stage string, err error) error {
	if s.proc.Stderr != nil {
		if tail := s.proc.Stderr(); tail != "" {
			return fmt.Errorf("%s: %s failed: %w; agent stderr:\n%s", s.p.Kind, stage, err, tail)
		}
	}
	return fmt.Errorf("%s: %s failed: %w", s.p.Kind, stage, err)
}

func (s *Session) abort() {
	_ = s.conn.Close()
	s.proc.Kill()
	go func() {
		_ = s.proc.Wait()
		if s.proc.Cleanup != nil {
			s.proc.Cleanup()
		}
	}()
}

func (s *Session) run() {
	go s.openEvents()
	go func() { s.processExited(s.proc.Wait()) }()
	if total := s.spec.Timeouts.Total; total > 0 {
		go func() {
			t := time.NewTimer(total)
			defer t.Stop()
			select {
			case <-s.done:
			case <-t.C:
				s.mu.Lock()
				s.timedOut = fmt.Sprintf("session exceeded its total timeout of %s", total)
				s.mu.Unlock()
				_ = s.Interrupt(context.Background())
				s.endedByUs()
			}
		}()
	}
	if idle := s.spec.Timeouts.Idle; idle > 0 {
		go s.watch(idle)
	}
	if !s.spec.Live {
		go s.oneTurn()
		return
	}
	if s.spec.Prompt != "" {
		_ = s.Send(context.Background(), s.spec.Prompt)
	}
}

// ------------------------------------------------------------------ turns ---

func (s *Session) prompt(text string) (json.RawMessage, error) {
	s.mu.Lock()
	s.lastEvent = time.Now()
	s.mu.Unlock()
	var res json.RawMessage
	err := s.conn.Call(context.Background(), "session/prompt", map[string]any{
		"sessionId": s.ID(), "prompt": []map[string]string{{"type": "text", "text": text}}}, &res)
	return res, err
}

// endTurn reads a prompt result: the Profile's own reading, then the turn's
// usage joins the session's. It returns the stop reason.
func (s *Session) endTurn(res json.RawMessage) string {
	if s.p.OnPromptResult != nil {
		s.p.OnPromptResult(s, res)
	}
	var r struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(res, &r)
	s.mu.Lock()
	s.usage.Add(s.turn)
	s.turn = adapter.Usage{}
	s.mu.Unlock()
	return r.StopReason
}

// stopStatus is how a turn's stop reason ends a one-turn session.
func (s *Session) stopStatus(reason string) (adapter.ResultStatus, error) {
	switch reason {
	case "end_turn":
		return adapter.StatusSucceeded, nil
	case "cancelled":
		return adapter.StatusInterrupted, nil
	case "max_tokens":
		return adapter.StatusFailed, fmt.Errorf("%s: the turn stopped at the token limit", s.p.Kind)
	case "max_turn_requests":
		return adapter.StatusFailed, fmt.Errorf("%s: the turn stopped at the request limit", s.p.Kind)
	case "refusal":
		return adapter.StatusFailed, fmt.Errorf("%s: the agent refused the request", s.p.Kind)
	case "":
		return adapter.StatusFailed, fmt.Errorf("%s: the turn ended with no stop reason", s.p.Kind)
	}
	return adapter.StatusFailed, fmt.Errorf("%s: the turn ended with stop reason %q", s.p.Kind, reason)
}

// oneTurn is a session without RunSpec.Live: its prompt's answer ends it.
func (s *Session) oneTurn() {
	s.mu.Lock()
	text := s.preamble + orString(s.spec.Prompt, continuePrompt)
	s.preamble, s.inTurn, s.lastEvent = "", true, time.Now()
	s.mu.Unlock()
	res, err := s.prompt(text)
	if err != nil {
		status := adapter.StatusFailed
		if s.wasInterrupted() {
			status = adapter.StatusInterrupted
		}
		s.mu.Lock()
		if s.timedOut != "" {
			status = adapter.StatusTimedOut
		}
		s.mu.Unlock()
		s.finish(status, s.startupError("session/prompt", err))
		return
	}
	s.Flush(nil)
	status, ferr := s.stopStatus(s.endTurn(res))
	if s.wasInterrupted() && status == adapter.StatusSucceeded {
		status = adapter.StatusInterrupted
	}
	s.mu.Lock()
	timedOut := s.timedOut
	s.mu.Unlock()
	if timedOut != "" { // the idle guard's cancel, answered as cancelled
		status, ferr = adapter.StatusTimedOut, fmt.Errorf("%s: %s", s.p.Kind, timedOut)
	}
	s.finish(status, ferr)
}

// Send implements [adapter.Session]. A live session starts a turn, or, mid
// turn, queues the message as the next one: ACP has no steer. A one-turn
// session refuses it.
func (s *Session) Send(ctx context.Context, input string) error {
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	if !s.spec.Live {
		return fmt.Errorf("%w: ACP has no mid-turn steer; a follow-up is a new session against the same session id",
			adapter.ErrNotSupported)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inTurn {
		s.queued = append(s.queued, input)
		return nil
	}
	s.inTurn, s.lastEvent = true, time.Now()
	text := s.preamble + input
	s.preamble = ""
	go s.liveTurn(text)
	return nil
}

// liveTurn runs one turn, then each message queued during it, and ends with
// one turn end; or the session, when it was interrupted.
func (s *Session) liveTurn(text string) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	for {
		// A stop that landed between prompts has nothing to cancel.
		s.mu.Lock()
		skipped := s.stopping
		s.mu.Unlock()
		var res json.RawMessage
		var err error
		if !skipped {
			res, err = s.prompt(text)
		}
		s.Flush(nil)
		s.mu.Lock()
		withdrawn := s.withdrawn
		s.withdrawn = nil
		s.mu.Unlock()
		for _, id := range withdrawn {
			s.Emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: "the agent withdrew its ask",
				Permission: &adapter.PermissionRequest{ID: id, Withdrawn: true}})
		}
		if err != nil && s.conn.Closed() {
			// The connection is gone, even with the process alive (a line
			// that is not JSON ends the read loop): nothing more can arrive,
			// so the session ends here rather than waiting on an exit.
			s.mu.Lock()
			s.inTurn = false
			s.mu.Unlock()
			if !s.endedByUs() {
				s.finish(adapter.StatusFailed, s.startupError("session/prompt", err))
			}
			return
		}
		te := adapter.TurnEnd{}
		switch {
		case err != nil:
			// The agent refused the prompt; the session survives it, and the
			// person reads the agent's own words and what kind of refusal
			// it was.
			te.Text, te.Failed = err.Error(), true
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) {
				te.Text = plainMessage(rpcErr.Message)
				te.RateLimited, te.Refused = refusal(rpcErr)
				te.Failed = !te.RateLimited && !te.Refused
			}
		case !skipped:
			if _, ferr := s.stopStatus(s.endTurn(res)); ferr != nil && !s.isStopping() {
				// max_tokens, max_turn_requests, refusal, none or unknown.
				te.Text, te.Failed = ferr.Error(), true
			}
		}
		s.mu.Lock()
		if s.interrupted {
			s.mu.Unlock()
			s.finish(adapter.StatusInterrupted, nil)
			return
		}
		if len(s.queued) > 0 && !s.stopping {
			text, s.queued, s.summary = strings.Join(s.queued, "\n\n"), nil, ""
			s.mu.Unlock()
			continue
		}
		if te.Text == "" {
			te.Text = s.summary
		}
		te.Stopped = s.stopping
		// A message sent after a stop is dropped with the stopped turn.
		s.inTurn, s.stopping, s.queued, s.summary = false, false, nil, ""
		s.mu.Unlock()
		s.Emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: te.Text, TurnEnd: &te})
		return
	}
}

// StopTurn implements [adapter.TurnStopper]: session/cancel, which ends the
// turn as cancelled and leaves the session open. Open asks are answered
// cancelled first, as ACP requires; the turn reports them withdrawn.
func (s *Session) StopTurn(ctx context.Context) error {
	s.mu.Lock()
	if !s.inTurn {
		s.mu.Unlock()
		return nil
	}
	s.stopping, s.queued = true, nil
	s.mu.Unlock()
	s.cancelAsks()
	return s.cancel()
}

// cancelAsks answers every open ask cancelled. The writes happen outside the
// lock: an agent that has stopped reading must not hold the session.
func (s *Session) cancelAsks() {
	s.mu.Lock()
	var ids []string
	for id := range s.asks {
		ids = append(ids, id)
	}
	s.withdrawn = append(s.withdrawn, ids...)
	s.asks = map[string][]option{}
	s.lastEvent = time.Now() // the idle guard counts from the withdrawal
	s.mu.Unlock()
	for _, id := range ids {
		_ = s.writeBounded(func() error {
			return s.conn.Reply(json.RawMessage(id), map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		})
	}
}

// cancel sends session/cancel, best effort.
func (s *Session) cancel() error {
	id := s.ID()
	return s.writeBounded(func() error {
		return s.conn.Notify("session/cancel", map[string]any{"sessionId": id})
	})
}

// writeBounded runs a write to the agent for at most writeBound: an agent
// that has stopped reading its stdin blocks a write forever. A write still
// blocked is left to the close or kill that follows.
func (s *Session) writeBounded(write func() error) error {
	errc := make(chan error, 1)
	go func() { errc <- write() }()
	select {
	case err := <-errc:
		return err
	case <-time.After(writeBound):
		return fmt.Errorf("%s: the agent is not reading its input", s.p.Kind)
	}
}

const writeBound = 2 * time.Second

// endedByUs reports whether an interrupt or the idle guard ended the
// session, and if so finishes it as that: a failed prompt is then the end
// asked for, not a fault.
func (s *Session) endedByUs() bool {
	s.mu.Lock()
	interrupted, timedOut := s.interrupted, s.timedOut
	s.mu.Unlock()
	switch {
	case timedOut != "":
		s.finish(adapter.StatusTimedOut, fmt.Errorf("%s: %s", s.p.Kind, timedOut))
	case interrupted:
		s.finish(adapter.StatusInterrupted, nil)
	default:
		return false
	}
	return true
}

// watch is the idle guard, as opencode's: a turn with no word from the agent
// for idle, while no ask waits on a person, is cancelled and the session ends
// timed out. Between turns the person is thinking, not the agent gone silent.
func (s *Session) watch(idle time.Duration) {
	t := time.NewTicker(max(idle/10, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.mu.Lock()
		quiet := s.inTurn && len(s.asks) == 0 && time.Since(s.lastEvent) > idle
		if quiet {
			s.timedOut = fmt.Sprintf("no event from the agent for %s in a turn", idle)
		}
		s.mu.Unlock()
		if quiet {
			_ = s.cancel()
			_ = s.conn.Close()
			s.killLater(10 * time.Second)
			s.endedByUs()
			return
		}
	}
}

func (s *Session) killLater(after time.Duration) {
	go func() {
		select {
		case <-s.done:
		case <-time.After(after):
			s.proc.Kill()
		}
	}()
}

func (s *Session) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

func (s *Session) wasInterrupted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupted
}

// ----------------------------------------------------------------- events ---

// OnNotification implements [Handler].
func (s *Session) OnNotification(method string, params json.RawMessage) {
	s.mu.Lock()
	s.lastEvent = time.Now()
	if s.replaying {
		s.replayed++
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	kind := method
	if method == "session/update" {
		var n struct {
			Update update `json:"update"`
		}
		if json.Unmarshal(params, &n) != nil {
			return
		}
		if s.onUpdate(n.Update, params) {
			return
		}
		kind = n.Update.SessionUpdate
	}
	if s.p.OnExtension != nil && s.p.OnExtension(s, method, params) {
		return
	}
	s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: kind, Raw: params})
}

// onUpdate maps the session/update kinds ACP defines, and reports whether it
// knew u.
func (s *Session) onUpdate(u update, raw json.RawMessage) bool {
	switch u.SessionUpdate {
	case "agent_message_chunk":
		var c struct{ Text string }
		_ = json.Unmarshal(u.Content, &c)
		if s.OwnUpdate(raw) {
			s.mu.Lock()
			s.message.WriteString(c.Text)
			s.mu.Unlock()
		}
		s.heartbeat(c.Text)
	case "agent_thought_chunk":
		var c struct{ Text string }
		_ = json.Unmarshal(u.Content, &c)
		s.heartbeat(c.Text)
	case "user_message_chunk":
		// Rein's own prompt, echoed back.
	case "tool_call":
		s.Emit(adapter.Event{Kind: adapter.EventToolUse, Text: u.Title, Raw: raw,
			Tool: &adapter.ToolUse{ID: u.ToolCallID, Name: u.Title, Input: u.RawInput}})
	case "tool_call_update":
		if u.Status != "" { // one without is a refinement the start already said
			s.Emit(adapter.Event{Kind: adapter.EventProgress,
				Text: fmt.Sprintf("tool %s: %s", orString(u.Title, u.ToolCallID), u.Status), Raw: raw})
		}
	case "plan":
		s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: "plan updated", Raw: raw})
	default:
		return false
	}
	return true
}

// heartbeat coalesces a chunk stream into at most one progress event per
// Profile.Heartbeat.
func (s *Session) heartbeat(chunk string) {
	s.emitMu.Lock()
	if s.eventsClosed {
		s.emitMu.Unlock()
		return
	}
	s.chunkTail.WriteString(chunk)
	if s.p.Heartbeat <= 0 || time.Since(s.lastEmit) < s.p.Heartbeat {
		s.emitMu.Unlock()
		return
	}
	text := s.chunkTail.String()
	s.emitMu.Unlock()
	s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: text})
}

// Flush turns the text the agent streamed since the last flush into one text
// event, which becomes the turn's last words. A Profile calls it where its
// agent says a message is complete; a turn's end always does.
func (s *Session) Flush(raw json.RawMessage) {
	s.mu.Lock()
	text := s.message.String()
	s.message.Reset()
	if text != "" {
		s.summary = text
	}
	s.mu.Unlock()
	if strings.TrimSpace(text) != "" {
		s.Emit(adapter.Event{Kind: adapter.EventText, Text: text, Raw: raw})
	}
}

// AddUsage reports one model call's usage as an increment of the running
// turn's, on the session's model when u names none.
func (s *Session) AddUsage(u adapter.Usage, raw json.RawMessage) {
	s.mu.Lock()
	if u.Model == "" {
		u.Model = s.model
	}
	s.turn.Add(u)
	s.mu.Unlock()
	if u != (adapter.Usage{Model: u.Model}) {
		s.Emit(adapter.Event{Kind: adapter.EventUsage, Usage: &u, Raw: raw})
	}
}

// SetTurnUsage replaces the running turn's usage with the agent's own total
// for it, which is authoritative where the increments are reconstructed.
func (s *Session) SetTurnUsage(u adapter.Usage) {
	s.mu.Lock()
	s.turn = u
	s.mu.Unlock()
}

// Model is the model the agent last said it runs on.
func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// SetModel records the model the agent says it now runs on.
func (s *Session) SetModel(id string) {
	s.mu.Lock()
	s.model = id
	s.mu.Unlock()
}

// OwnUpdate reports whether a session/update (its params, as received) is
// about this session. An agent that runs subagents — Grok does — sends their
// updates on the same connection under their own session ids, and their words
// are not this session's: a subagent's message must not join the one this
// session is writing, or become its summary (ark:rein#236). An update with no
// session id, or one that arrives before this session has an id, is its own.
func (s *Session) OwnUpdate(params json.RawMessage) bool {
	var n struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &n) != nil || n.SessionID == "" {
		return true
	}
	id := s.ID()
	return id == "" || n.SessionID == id
}

// SetSummary records the agent's own account of the turn, the turn's last
// words until it writes more text.
func (s *Session) SetSummary(text string) {
	s.mu.Lock()
	s.summary = text
	s.mu.Unlock()
}

// Emit sends one event. Events before the session is running are held, and
// none goes out after its terminal event.
func (s *Session) Emit(ev adapter.Event) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if s.eventsClosed {
		return
	}
	s.seq++
	ev.Seq = s.seq
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	s.lastEmit = time.Now()
	s.chunkTail.Reset()
	if !s.opened {
		s.buf = append(s.buf, ev)
		return
	}
	s.events <- ev
}

func (s *Session) openEvents() {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if s.eventsClosed {
		s.buf = nil
		return
	}
	for _, ev := range s.buf {
		s.events <- ev
	}
	s.buf, s.opened = nil, true
}

// ------------------------------------------------------------------- asks ---

// OnRequest implements [Handler]. Every request is answered: an unanswered
// one holds the turn forever.
func (s *Session) OnRequest(id json.RawMessage, method string, params json.RawMessage) {
	if method != "session/request_permission" {
		s.Emit(adapter.Event{Kind: adapter.EventProgress,
			Text: "declined an unsupported agent request: " + method, Raw: params})
		_ = s.conn.ReplyError(id, CodeMethodNotFound, "rein: "+method+" is not implemented by this client")
		return
	}
	s.mu.Lock()
	s.lastEvent = time.Now()
	s.mu.Unlock()
	var p permissionParams
	_ = json.Unmarshal(params, &p)
	tc := p.ToolCall
	title := orString(tc.Title, "a tool call")
	if !s.spec.Live && !s.spec.PermissionMode.NeedsApprovals() {
		// Nobody answers asks on a one-turn run: the mode does. read_only
		// allows too, because its sandbox has already refused the writes and
		// a denial would only make the agent retry; unless the Profile has
		// no sandbox behind it.
		allow := s.spec.PermissionMode == adapter.PermissionFull ||
			s.spec.PermissionMode == adapter.PermissionReadOnly && !s.p.DenyReadOnlyAsks
		s.answer(id, p.Options, allow, true)
		verb := "denied"
		if allow {
			verb = "auto-approved"
		}
		s.Emit(adapter.Event{Kind: adapter.EventProgress,
			Text: fmt.Sprintf("%s %s (permission mode %s)", verb, title, s.spec.PermissionMode), Raw: params})
		return
	}
	kind, unattended, sends := s.classify(tc.Kind, tc.RawInput)
	if kind == "" {
		s.answer(id, p.Options, true, false)
		return
	}
	s.mu.Lock()
	s.asks[string(id)] = p.Options
	s.mu.Unlock()
	s.Emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: title, Raw: params,
		Permission: &adapter.PermissionRequest{ID: string(id), Tool: orString(tc.Title, "unknown"), Kind: kind,
			Summary: title, Input: tc.RawInput, Unattended: unattended, Sends: sends}})
}

// classify is the live ask policy for an ACP tool call, by its kind: a shell
// command through askpolicy, a fetch as network; anything else asks as
// unknown, as does a command the agent does not show.
// ponytail: edits, deletes and moves ask as unknown; read their locations
// through askpolicy when an agent asks for them.
func (s *Session) classify(kind string, input json.RawMessage) (ask string, unattended bool, sends string) {
	var in struct{ Command, Cwd, Workdir, URL string }
	_ = json.Unmarshal(input, &in)
	switch {
	case kind == "execute" && in.Command != "":
		dir := orString(in.Cwd, in.Workdir)
		leaves := askpolicy.ShellLeaves(s.spec.WorktreeDir, dir, in.Command)
		return askpolicy.ShellAsk(s.spec.WorktreeDir, s.spec.BaseTracked, dir, in.Command),
			askpolicy.ShellUnattended(s.spec.WorktreeDir, dir, in.Command), askpolicy.SendsAs(leaves, in.Command)
	case kind == "fetch":
		return askpolicy.Network, askpolicy.PlainURL(in.URL), ""
	}
	return askpolicy.Unknown, false, ""
}

// pick is the option to answer with: the once kind wanted, else, with
// standing, the always one. Only a permission mode answers standing: a
// person's or the policy's answer is for this call alone.
func pick(options []option, allow, standing bool) (string, bool) {
	want := []string{"reject_once", "reject_always"}
	if allow {
		want = []string{"allow_once", "allow_always"}
	}
	if !standing {
		want = want[:1]
	}
	for _, k := range want {
		for _, o := range options {
			if o.Kind == k {
				return o.OptionID, true
			}
		}
	}
	return "", false
}

// answer replies to an ask. With no option of the kind wanted it answers
// cancelled, which never grants anything by accident.
func (s *Session) answer(id json.RawMessage, options []option, allow, standing bool) {
	outcome := map[string]any{"outcome": "cancelled"}
	if opt, ok := pick(options, allow, standing); ok {
		outcome = map[string]any{"outcome": "selected", "optionId": opt}
	}
	_ = s.conn.Reply(id, map[string]any{"outcome": outcome})
}

// Respond implements [adapter.Session]: it answers an open ask.
func (s *Session) Respond(ctx context.Context, resp adapter.PermissionResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	if resp.ID == "" {
		return fmt.Errorf("%s: PermissionResponse has no ID", s.p.Kind)
	}
	s.mu.Lock()
	options, ok := s.asks[resp.ID]
	delete(s.asks, resp.ID)
	s.lastEvent = time.Now() // the idle guard counts from the answer
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s: no permission request %q is waiting", s.p.Kind, resp.ID)
	}
	s.answer(json.RawMessage(resp.ID), options, resp.Allow, false)
	return nil
}

// -------------------------------------------------------------- interface ---

// ID implements [adapter.Session]: the agent's own session id.
func (s *Session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// Events implements [adapter.Session].
func (s *Session) Events() <-chan adapter.Event { return s.events }

// Interrupt implements [adapter.Session]. It sends session/cancel, ACP's own
// interrupt, best effort and bounded; a one-turn session's answer is the
// prompt returning cancelled. A live session then closes the agent's stdin,
// which ends an ACP agent, turn and all. Killing the process is the backstop
// for both.
func (s *Session) Interrupt(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	default:
	}
	s.mu.Lock()
	s.interrupted = true
	s.mu.Unlock()
	s.cancelAsks()
	err := s.cancel()
	if s.spec.Live {
		_ = s.conn.Close()
		err = nil
	}
	s.killLater(15 * time.Second)
	return err
}

// Wait implements [adapter.Session]. Idempotent.
func (s *Session) Wait() (adapter.Result, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result, s.err
}

func (s *Session) processExited(waitErr error) {
	select {
	case <-s.done:
		return
	default:
	}
	msg := s.p.Kind + ": the agent exited before the turn completed"
	if s.spec.Live {
		msg = s.p.Kind + ": the agent exited"
	}
	if waitErr != nil {
		msg = fmt.Sprintf("%s: the agent exited: %v", s.p.Kind, waitErr)
	}
	if s.proc.Stderr != nil {
		if tail := s.proc.Stderr(); tail != "" {
			msg += "\nagent stderr:\n" + tail
		}
	}
	s.mu.Lock()
	timedOut := s.timedOut
	s.mu.Unlock()
	status := adapter.StatusFailed
	switch {
	case timedOut != "":
		s.finish(adapter.StatusTimedOut, fmt.Errorf("%s: %s", s.p.Kind, timedOut))
		return
	case s.wasInterrupted():
		if s.spec.Live { // Interrupt closed its stdin: the end it asked for
			s.finish(adapter.StatusInterrupted, nil)
			return
		}
		status = adapter.StatusInterrupted
	}
	s.finish(status, errors.New(msg))
}

// finish emits the one terminal event, closes the channel and unblocks Wait,
// once, whichever path reaches it first; then the process is let go.
func (s *Session) finish(status adapter.ResultStatus, ferr error) {
	s.finishOnce.Do(func() {
		if s.p.OnFinish != nil {
			s.p.OnFinish(s, ferr)
		}
		s.mu.Lock()
		usage := s.usage
		usage.Add(s.turn)
		summary := strings.TrimSpace(s.message.String())
		if summary == "" {
			summary = s.summary
		}
		res := adapter.Result{Status: status, Summary: summary, SessionID: s.id, Usage: usage,
			Duration: time.Since(s.started), ExitCode: -1}
		s.result, s.err = res, ferr
		s.mu.Unlock()

		ev := adapter.Event{Kind: adapter.EventDone, Result: &res, Text: res.Summary}
		if ferr != nil {
			ev = adapter.Event{Kind: adapter.EventError, Err: ferr, Text: ferr.Error(), Result: &res}
		}
		s.emitMu.Lock()
		if !s.eventsClosed {
			if !s.opened {
				for _, b := range s.buf {
					s.events <- b
				}
				s.buf, s.opened = nil, true
			}
			s.seq++
			ev.Seq, ev.At = s.seq, time.Now()
			s.events <- ev
			s.eventsClosed = true
			close(s.events)
		}
		s.emitMu.Unlock()
		close(s.done)

		_ = s.conn.Close() // an ACP agent exits when its stdin closes
		exited := make(chan struct{})
		go func() {
			_ = s.proc.Wait()
			close(exited)
			if s.proc.ExitCode != nil {
				s.mu.Lock()
				s.result.ExitCode = s.proc.ExitCode()
				s.mu.Unlock()
			}
			// Only once the process is gone: it writes its session state
			// right up to exit, and session/load needs that.
			if s.proc.Cleanup != nil {
				s.proc.Cleanup()
			}
		}()
		go func() {
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				s.proc.Kill()
			}
		}()
	})
}

// refusal reads a prompt's error: a rate or quota limit (429, or words that
// say so), or the provider refusing the key or the account (401, 402, 403,
// or words naming the key). Neither is any other failure.
func refusal(e *RPCError) (limited, refused bool) {
	msg := strings.ToLower(e.Message)
	switch {
	case e.Code == 429 || strings.Contains(msg, "rate limit") || strings.Contains(msg, "quota") ||
		strings.Contains(msg, "resource_exhausted"):
		return true, false
	case e.Code == 401 || e.Code == 402 || e.Code == 403 || strings.Contains(msg, "api key"):
		return false, true
	}
	return false, false
}

// plainMessage is an RPC error's words: some agents (Gemini CLI 0.73.0) put
// the provider's whole JSON error body in the message, and the person reads
// its own message instead.
func plainMessage(msg string) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(msg), &body) == nil && body.Error.Message != "" {
		return body.Error.Message
	}
	return msg
}

func orString(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func orDuration(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}
