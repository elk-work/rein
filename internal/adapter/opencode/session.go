package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
	"github.com/elk-work/rein/internal/adapter/claude"
	"github.com/elk-work/rein/internal/secretenv"
)

// The ACP subset OpenCode 2.4.5 speaks, read off the probe's recordings.
const (
	protocolVersion = 1

	methodInitialize = "initialize"
	methodNew        = "session/new"
	methodLoad       = "session/load"
	methodSetConfig  = "session/set_config_option"
	methodPrompt     = "session/prompt"
	methodCancel     = "session/cancel"
	notifyUpdate     = "session/update"
	reqPermission    = "session/request_permission"

	// buildMode is OpenCode's build agent, on Model; planMode its read-only
	// plan agent, on PlanModel. A build's first turn plans, then goes ahead
	// (Nathanael's ruling, 2026-12-06): one turn to the runner.
	buildMode = "build"
	planMode  = "plan"
	goAhead   = "Go ahead with that plan."

	// codeInvalidParams with "session not found" is session/load's answer
	// for a session OpenCode no longer has (testdata/lost-session.jsonl).
	codeInvalidParams = -32602
)

type initializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		LoadSession bool `json:"loadSession"`
	} `json:"agentCapabilities"`
	AgentInfo struct {
		Version string `json:"version"`
	} `json:"agentInfo"`
}

type update struct {
	SessionUpdate string `json:"sessionUpdate"`
	// A chunk's {type, text}; a tool update's array of output blocks.
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"`
	Title      string          `json:"title"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	RawInput   json.RawMessage `json:"rawInput"`
	// usage_update: the session's cost so far, across restarts.
	Cost *struct {
		Amount float64 `json:"amount"`
	} `json:"cost"`
}

// promptResult ends a turn. usage is the turn's own; inputTokens excludes
// the cache, which totalTokens adds back (24642+175+291+20396 = 45504 in
// plan-then-build).
type promptResult struct {
	StopReason string `json:"stopReason"`
	Usage      *struct {
		InputTokens       int64 `json:"inputTokens"`
		OutputTokens      int64 `json:"outputTokens"`
		ThoughtTokens     int64 `json:"thoughtTokens"`
		CachedReadTokens  int64 `json:"cachedReadTokens"`
		CachedWriteTokens int64 `json:"cachedWriteTokens"`
	} `json:"usage"`
}

type permissionParams struct {
	ToolCall struct {
		Name     string          `json:"name"`
		Title    string          `json:"title"`
		Kind     string          `json:"kind"`
		RawInput json.RawMessage `json:"rawInput"`
	} `json:"toolCall"`
	Options []option `json:"options"`
}

type option struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

// session is one `opencode acp` holding one ACP session open across turns. A
// turn is one session/prompt call, which returns when the turn ends.
type session struct {
	spec    adapter.RunSpec
	proc    *process
	conn    *acp.Conn
	servers []any
	red     *secretenv.Redactor
	started time.Time

	events chan adapter.Event
	done   chan struct{}

	emitMu       sync.Mutex
	seq          uint64
	buf          []adapter.Event
	opened       bool
	eventsClosed bool
	finishOnce   sync.Once

	// turnMu is held by a turn until its turn end is out, so the next turn's
	// events never come before it.
	turnMu sync.Mutex

	mu          sync.Mutex
	id          string
	preamble    string // the system prompt, for a new session's first turn
	planFirst   bool   // the next turn is a new build's first: it plans first
	mode        string // the mode OpenCode was last set to
	lastEvent   time.Time
	askOpen     bool
	timedOut    string // why the watchdog ended the session
	replaying   bool
	inTurn      bool
	queued      []string
	stopping    bool
	interrupted bool
	message     strings.Builder
	lastText    string
	tools       map[string]string   // tool calls not yet reported: id → name
	asks        map[string][]option // open asks, by request id
	withdrawn   []string            // asks a stop cancelled, for the turn to report
	cost        float64             // the session's cost as OpenCode last said
	reported    float64             // the session's cost already reported
	usage       adapter.Usage
	result      adapter.Result
	err         error
}

func newSession(spec adapter.RunSpec, proc *process, servers []any, keys map[string]string) *session {
	s := &session{
		spec: spec, proc: proc, servers: servers, started: time.Now(),
		conn:   acp.NewConn(proc.stdout, proc.stdin),
		red:    secretenv.NewRedactor(keys),
		events: make(chan adapter.Event), done: make(chan struct{}),
		tools: map[string]string{}, asks: map[string][]option{},
	}
	if spec.ResumeID == "" {
		s.planFirst = spec.PlanModel != ""
		if spec.SystemPrompt != "" {
			s.preamble = spec.SystemPrompt + "\n\n---\n\n"
		}
	} else {
		s.reported = spec.CostBaseline
	}
	return s
}

// handshake gets to an open, idle session: initialize, then a new session or
// a loaded one, then the build agent.
func (s *session) handshake(ctx context.Context) error {
	go func() { _ = s.conn.Serve(s) }()

	var init initializeResult
	if err := s.conn.Call(ctx, methodInitialize, map[string]any{
		"protocolVersion": protocolVersion,
		// No client filesystem or terminal: OpenCode uses its own tools.
		"clientCapabilities": map[string]any{
			"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
	}, &init); err != nil {
		return s.startupError("initialize", err)
	}
	if init.ProtocolVersion != protocolVersion {
		return fmt.Errorf("opencode: the agent speaks ACP %d; this adapter speaks %d", init.ProtocolVersion, protocolVersion)
	}
	if !versionOK(init.AgentInfo.Version) {
		return fmt.Errorf("%w: OpenCode %s; builds need %d.%d.%d or later", adapter.ErrNotSupported,
			orString(init.AgentInfo.Version, "of an unknown version"), minVersion[0], minVersion[1], minVersion[2])
	}

	if s.spec.ResumeID != "" {
		if !init.AgentCapabilities.LoadSession {
			return fmt.Errorf("%w: this OpenCode cannot load a session", adapter.ErrNotSupported)
		}
		// session/load replays the whole conversation before it returns.
		// It is history, not news.
		s.mu.Lock()
		s.id, s.replaying = s.spec.ResumeID, true
		s.mu.Unlock()
		err := s.conn.Call(ctx, methodLoad, map[string]any{
			"sessionId": s.spec.ResumeID, "cwd": s.spec.WorktreeDir, "mcpServers": s.servers}, nil)
		s.mu.Lock()
		s.replaying = false
		s.message.Reset()
		s.mu.Unlock()
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == codeInvalidParams && strings.Contains(rpcErr.Message, "session not found") {
			return fmt.Errorf("%w: opencode has no session %s", adapter.ErrSessionNotFound, s.spec.ResumeID)
		}
		if err != nil {
			return s.startupError("session/load "+s.spec.ResumeID, err)
		}
	} else {
		var res struct {
			SessionID string `json:"sessionId"`
		}
		if err := s.conn.Call(ctx, methodNew, map[string]any{
			"cwd": s.spec.WorktreeDir, "mcpServers": s.servers}, &res); err != nil {
			return s.startupError("session/new", err)
		}
		if res.SessionID == "" {
			return errors.New("opencode: session/new returned no session id")
		}
		s.mu.Lock()
		s.id = res.SessionID
		s.mu.Unlock()
	}

	if s.spec.Effort != "" {
		if err := s.setConfig(ctx, "effort", s.spec.Effort); err != nil {
			return s.startupError("setting effort to "+s.spec.Effort, err)
		}
	}
	return nil
}

func (s *session) setConfig(ctx context.Context, id, value string) error {
	return s.conn.Call(ctx, methodSetConfig, map[string]any{"sessionId": s.ID(), "configId": id, "value": value}, nil)
}

// modelFor is the model a mode runs on: OpenCode never says, so usage is
// put on the model of the mode the adapter set.
func (s *session) modelFor(mode string) string {
	if mode == planMode && s.spec.PlanModel != "" {
		return s.spec.PlanModel
	}
	return s.spec.Model
}

func (s *session) startupError(stage string, err error) error {
	msg := fmt.Sprintf("opencode: %s failed: %v", stage, err)
	if tail := s.proc.stderr.String(); tail != "" {
		msg += "; agent stderr:\n" + tail
	}
	return errors.New(s.red.String(msg))
}

func (s *session) abort() {
	_ = s.conn.Close()
	s.proc.kill()
	s.proc.home.remove() // the session never started: nothing reads it
	go func() { _ = s.proc.wait() }()
}

func (s *session) run() {
	go s.openEvents()
	go func() { s.processExited(s.proc.wait()) }()
	if idle := s.spec.Timeouts.Idle; idle > 0 {
		go s.watch(idle)
	}
	if s.spec.Prompt != "" {
		_ = s.Send(context.Background(), s.spec.Prompt)
	}
}

// ------------------------------------------------------------------ turns ---

// Send implements [adapter.Session]: it starts a turn, or, mid-turn, queues
// the message as the next one (ACP has no steer this adapter uses yet).
func (s *session) Send(ctx context.Context, input string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inTurn {
		s.queued = append(s.queued, input)
		return nil
	}
	s.inTurn = true
	text := s.preamble + input
	mode := buildMode
	if s.planFirst {
		mode = planMode
	}
	s.preamble, s.planFirst = "", false
	s.lastEvent = time.Now()
	go s.turn(text, mode)
	return nil
}

// turn runs one turn, then each message queued during it, and ends with one
// turn end.
func (s *session) turn(text, mode string) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	for {
		var res promptResult
		var err error
		skipped := false
		if mode != s.mode {
			if err = s.setConfig(context.Background(), "mode", mode); err == nil {
				s.mode = mode
			}
		}
		// A Stop that landed while no prompt was running (between the plan
		// step and the go-ahead, or before a queued message) has nothing to
		// cancel: honour it here, before the next prompt starts work.
		s.mu.Lock()
		skipped = err == nil && s.stopping
		s.mu.Unlock()
		if err == nil && !skipped {
			err = s.conn.Call(context.Background(), methodPrompt, map[string]any{
				"sessionId": s.ID(), "prompt": []map[string]string{{"type": "text", "text": text}}}, &res)
		}
		s.flush()
		s.mu.Lock()
		withdrawn := s.withdrawn
		s.withdrawn = nil
		s.mu.Unlock()
		for _, id := range withdrawn {
			s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: "the agent withdrew its ask",
				Permission: &adapter.PermissionRequest{ID: id, Withdrawn: true}})
		}
		var rpcErr *acp.RPCError
		if err != nil && (!errors.As(err, &rpcErr) || rpcErr.Code == acp.CodeRequestFailed) {
			// The connection is gone; the process's exit ends the session.
			s.mu.Lock()
			s.inTurn = false
			s.mu.Unlock()
			return
		}
		te := adapter.TurnEnd{}
		if err != nil {
			// A provider's refusal (out of credit, a revoked key) is a
			// JSON-RPC error on the prompt, and the session survives it. The
			// person reads the provider's own words, on the turn's end.
			// Only an error OpenCode marks as the provider's is a refusal;
			// anything else ends the turn with its words.
			te.Text, te.Refused = strings.TrimPrefix(rpcErr.Message, "Internal error: "), providerRefusal(rpcErr)
		} else if !skipped {
			s.reportUsage(res, s.modelFor(mode))
			s.mu.Lock()
			te.Text = s.lastText
			s.mu.Unlock()
		}
		s.mu.Lock()
		if mode == planMode && err == nil && res.StopReason == "end_turn" && !s.stopping {
			// The plan is made: the build agent carries it out, in the same
			// turn as far as the runner knows.
			text, mode = goAhead, buildMode
			s.mu.Unlock()
			continue
		}
		if len(s.queued) > 0 && !s.stopping {
			text, mode = strings.Join(s.queued, "\n\n"), buildMode
			s.queued = nil
			s.mu.Unlock()
			continue
		}
		te.Stopped = s.stopping
		s.inTurn, s.stopping, s.queued, s.lastText = false, false, nil, ""
		s.mu.Unlock()
		s.emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: te.Text, TurnEnd: &te})
		return
	}
}

// reportUsage reports a step's tokens, and the cost OpenCode added since
// the last report, on model: the model of the mode the step ran in.
func (s *session) reportUsage(res promptResult, model string) {
	s.mu.Lock()
	u := adapter.Usage{Model: model}
	if s.cost > s.reported {
		u.CostUSD, s.reported = s.cost-s.reported, s.cost
	}
	if r := res.Usage; r != nil {
		u.InputTokens = r.InputTokens + r.CachedReadTokens + r.CachedWriteTokens
		u.OutputTokens, u.ReasoningTokens = r.OutputTokens, r.ThoughtTokens
		u.CacheReadTokens, u.CacheWriteTokens = r.CachedReadTokens, r.CachedWriteTokens
	}
	s.usage.Add(u)
	s.mu.Unlock()
	if u != (adapter.Usage{Model: u.Model}) {
		s.emit(adapter.Event{Kind: adapter.EventUsage, Usage: &u})
	}
}

// flush says the text the agent wrote since the last flush, whole.
func (s *session) flush() {
	s.mu.Lock()
	text := s.message.String()
	s.message.Reset()
	if strings.TrimSpace(text) != "" {
		s.lastText = text
	}
	s.mu.Unlock()
	if strings.TrimSpace(text) != "" {
		s.emit(adapter.Event{Kind: adapter.EventText, Text: text})
	}
}

// StopTurn implements [adapter.TurnStopper]: session/cancel, which ends the
// turn as cancelled and leaves the session open. An open ask is answered
// cancelled first, as ACP requires, and the turn reports it withdrawn: the
// caller may be the one reading events, so nothing is emitted here.
func (s *session) StopTurn(ctx context.Context) error {
	s.mu.Lock()
	if !s.inTurn {
		s.mu.Unlock()
		return nil
	}
	s.stopping, s.queued = true, nil
	for id := range s.asks {
		_ = s.conn.Reply(json.RawMessage(id), map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		s.withdrawn = append(s.withdrawn, id)
	}
	s.asks, s.askOpen = map[string][]option{}, false
	s.mu.Unlock()
	return s.conn.Notify(methodCancel, map[string]any{"sessionId": s.ID()})
}

// ----------------------------------------------------------------- events ---

// OnNotification implements [acp.Handler].
func (s *session) OnNotification(method string, params json.RawMessage) {
	s.mu.Lock()
	replaying := s.replaying
	s.lastEvent = time.Now()
	s.mu.Unlock()
	if replaying {
		return
	}
	if method != notifyUpdate {
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: method, Raw: params})
		return
	}
	var n struct {
		Update update `json:"update"`
	}
	if json.Unmarshal(params, &n) != nil {
		return
	}
	u := n.Update
	switch u.SessionUpdate {
	case "agent_message_chunk":
		var c struct{ Text string }
		_ = json.Unmarshal(u.Content, &c)
		s.mu.Lock()
		s.message.WriteString(c.Text)
		s.mu.Unlock()
	case "tool_call":
		// Its input arrives on the first update; the call is reported then.
		s.flush()
		s.mu.Lock()
		s.tools[u.ToolCallID] = orString(u.Name, u.Title)
		s.mu.Unlock()
	case "tool_call_update":
		s.mu.Lock()
		name, open := s.tools[u.ToolCallID]
		if open && u.Status != "pending" {
			delete(s.tools, u.ToolCallID)
		}
		s.mu.Unlock()
		switch {
		case open && u.Status != "pending":
			s.emit(adapter.Event{Kind: adapter.EventToolUse, Text: orString(u.Title, name), Raw: params,
				Tool: &adapter.ToolUse{ID: u.ToolCallID, Name: name, Input: u.RawInput}})
		case u.Status == "completed" || u.Status == "failed":
			// The call's output, for the transcript.
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "tool " + u.Status, Raw: params})
		}
	case "usage_update":
		if u.Cost != nil {
			s.mu.Lock()
			s.cost = u.Cost.Amount
			s.mu.Unlock()
		}
	case "agent_thought_chunk", "user_message_chunk", "available_commands_update",
		"config_option_update", "session_info_update":
		// Reasoning, echoes and session bookkeeping: nothing to relay.
	default:
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: u.SessionUpdate, Raw: params})
	}
}

// OnRequest implements [acp.Handler]. Every request is answered: an
// unanswered one holds the turn forever.
func (s *session) OnRequest(id json.RawMessage, method string, params json.RawMessage) {
	if method != reqPermission {
		_ = s.conn.ReplyError(id, acp.CodeMethodNotFound, "rein: "+method+" is not implemented by this client")
		return
	}
	var p permissionParams
	_ = json.Unmarshal(params, &p)
	tc := p.ToolCall
	// The live ask policy (claude.ShellAsk) for a shell command; a fetch is
	// network; an edit asks only when OpenCode thinks it leaves the folder.
	kind := "network"
	switch tc.Kind {
	case "execute":
		var in struct{ Command, Workdir, Cwd string }
		_ = json.Unmarshal(tc.RawInput, &in)
		if in.Command != "" { // unreadable: it stays "network" and asks
			kind = claude.ShellAsk(s.spec.WorktreeDir, s.spec.BaseSHA, orString(in.Workdir, in.Cwd), in.Command)
		}
	case "edit":
		kind = "outside"
	}
	if kind == "" {
		s.answer(id, p.Options, true)
		return
	}
	s.mu.Lock()
	s.asks[string(id)] = p.Options
	s.askOpen = true
	s.mu.Unlock()
	summary := orString(tc.Title, tc.Name)
	s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: summary, Raw: params,
		Permission: &adapter.PermissionRequest{ID: string(id), Tool: orString(tc.Name, tc.Kind), Kind: kind,
			Summary: summary, Input: tc.RawInput}})
}

// answer picks the once option of the kind wanted; with none, cancelled,
// which never grants anything by accident. A rejection ends the turn.
func (s *session) answer(id json.RawMessage, options []option, allow bool) {
	want := "reject_once"
	if allow {
		want = "allow_once"
	}
	outcome := map[string]any{"outcome": "cancelled"}
	for _, o := range options {
		if o.Kind == want {
			outcome = map[string]any{"outcome": "selected", "optionId": o.OptionID}
			break
		}
	}
	_ = s.conn.Reply(id, map[string]any{"outcome": outcome})
}

// Respond implements [adapter.Session]: it answers an open ask.
func (s *session) Respond(ctx context.Context, resp adapter.PermissionResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	options, ok := s.asks[resp.ID]
	delete(s.asks, resp.ID)
	s.askOpen = len(s.asks) > 0
	s.lastEvent = time.Now() // the idle clock starts over after the wait
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("opencode: no open ask %q to answer", resp.ID)
	}
	s.answer(json.RawMessage(resp.ID), options, resp.Allow)
	return nil
}

// emit sends one event, every key the build runs on redacted from it first:
// OpenCode's shell inherits them, so `env` prints them into a tool update.
func (s *session) emit(ev adapter.Event) {
	ev.Text = s.red.String(ev.Text)
	ev.Raw = s.red.Bytes(ev.Raw)
	if t := ev.Tool; t != nil {
		c := *t
		c.Input = s.red.Bytes(c.Input)
		ev.Tool = &c
	}
	if p := ev.Permission; p != nil {
		c := *p
		c.Summary, c.Input = s.red.String(c.Summary), s.red.Bytes(c.Input)
		ev.Permission = &c
	}
	if te := ev.TurnEnd; te != nil {
		c := *te
		c.Text = s.red.String(c.Text)
		ev.TurnEnd = &c
	}
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if s.eventsClosed {
		return
	}
	s.seq++
	ev.Seq, ev.At = s.seq, time.Now()
	if !s.opened {
		s.buf = append(s.buf, ev)
		return
	}
	s.events <- ev
}

func (s *session) openEvents() {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	for _, ev := range s.buf {
		if s.eventsClosed {
			break
		}
		s.events <- ev
	}
	s.buf, s.opened = nil, true
}

// -------------------------------------------------------------- interface ---

// ID implements [adapter.Session]: OpenCode's own session id. OpenCode names
// its sessions itself, so RunSpec.SessionID is not used.
func (s *session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// Events implements [adapter.Session].
func (s *session) Events() <-chan adapter.Event { return s.events }

// Interrupt implements [adapter.Session]: the turn is cancelled and the
// session ends, OpenCode exiting when its stdin closes; killed if it has not
// within the grace.
func (s *session) Interrupt(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	default:
	}
	s.mu.Lock()
	s.interrupted = true
	s.mu.Unlock()
	_ = s.StopTurn(ctx)
	_ = s.conn.Close()
	go func() {
		select {
		case <-s.done:
		case <-time.After(10 * time.Second):
			s.proc.kill()
		}
	}()
	return nil
}

// Wait implements [adapter.Session].
func (s *session) Wait() (adapter.Result, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result, s.err
}

// watch is the idle guard, as a Claude build has: a turn with no event from
// OpenCode for idle, while no ask waits on the builder, is cancelled and the
// session ends timed out. Between turns the builder is thinking, not the
// agent gone silent. time.Since is monotonic, which stops while a Mac sleeps.
func (s *session) watch(idle time.Duration) {
	t := time.NewTicker(max(idle/10, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.mu.Lock()
		quiet := s.inTurn && !s.askOpen && time.Since(s.lastEvent) > idle
		if quiet {
			s.timedOut = fmt.Sprintf("no event for %s in a turn", idle)
		}
		s.mu.Unlock()
		if quiet {
			_ = s.conn.Notify(methodCancel, map[string]any{"sessionId": s.ID()})
			_ = s.conn.Close()
			go func() {
				select {
				case <-s.done:
				case <-time.After(10 * time.Second):
					s.proc.kill()
				}
			}()
			return
		}
	}
}

func (s *session) processExited(waitErr error) {
	msg := "opencode: `opencode acp` exited"
	if waitErr != nil {
		msg += ": " + waitErr.Error()
	}
	if tail := s.proc.stderr.String(); tail != "" {
		msg += "\nagent stderr:\n" + tail
	}
	s.mu.Lock()
	interrupted, timedOut := s.interrupted, s.timedOut
	s.mu.Unlock()
	switch {
	case timedOut != "":
		s.finish(adapter.StatusTimedOut, errors.New("opencode: session timed out: "+timedOut))
		return
	case interrupted:
		s.finish(adapter.StatusInterrupted, nil)
		return
	}
	s.finish(adapter.StatusFailed, errors.New(s.red.String(msg)))
}

// finish emits the one terminal event, closes the channel and unblocks Wait.
func (s *session) finish(status adapter.ResultStatus, ferr error) {
	s.finishOnce.Do(func() {
		s.mu.Lock()
		res := adapter.Result{Status: status, Summary: s.red.String(s.lastText), SessionID: s.id,
			Usage: s.usage, Duration: time.Since(s.started), ExitCode: -1}
		s.result, s.err = res, ferr
		s.mu.Unlock()
		ev := adapter.Event{Kind: adapter.EventDone, Result: &res, Text: res.Summary}
		if ferr != nil {
			ev = adapter.Event{Kind: adapter.EventError, Err: ferr, Text: ferr.Error(), Result: &res}
		}
		s.emitMu.Lock()
		for _, b := range s.buf {
			s.events <- b
		}
		s.buf, s.opened = nil, true
		s.seq++
		ev.Seq, ev.At = s.seq, time.Now()
		s.events <- ev
		s.eventsClosed = true
		close(s.events)
		s.emitMu.Unlock()
		close(s.done)

		_ = s.conn.Close() // OpenCode exits when its stdin closes
		go func() {
			select {
			case <-time.After(10 * time.Second):
				s.proc.kill()
			case <-s.exited():
			}
		}()
		go func() {
			_ = s.proc.wait()
			s.proc.home.remove()
		}()
	})
}

// exited is closed when the process has exited.
func (s *session) exited() <-chan struct{} {
	c := make(chan struct{})
	go func() { _ = s.proc.wait(); close(c) }()
	return c
}

// providerRefusal: OpenCode marks a model provider's own refusal (out of
// credit, a revoked or missing key) with errorName "provider.*" or the
// provider's HTTP status (provider-refusal.jsonl: provider.quota, 402).
func providerRefusal(e *acp.RPCError) bool {
	var d struct {
		ErrorName string `json:"errorName"`
		Status    int    `json:"status"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return strings.HasPrefix(d.ErrorName, "provider.") || d.Status == 401 || d.Status == 402 || d.Status == 403
}
