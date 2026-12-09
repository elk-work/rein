package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
	"github.com/elk-work/rein/internal/adapter/askpolicy"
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
	// planNote rides the plan step's message. OpenCode's plan agent is told
	// to discuss the plan with the user and to ask them to switch agents
	// before building; in a build nobody switches anything, the go-ahead
	// comes at once (Nathanael, 2026-12-07).
	planNote = "This turn only plans: building starts automatically as soon as the plan ends. " +
		"Do not ask questions, and do not mention modes, agents or switching. Make small calls yourself " +
		"and state them in the plan. Only a decision the goal cannot answer goes to ask_person."

	// goalWork follows `/goal <objective>` (testdata/goal.jsonl). The command
	// answers at once and starts the goal's work in the background, where
	// nothing streams to the client and an ask can hang: this prompt is what
	// the work runs under, and it returns when the goal is met or the agent
	// stops.
	goalWork = "Work toward the goal."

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

	mu        sync.Mutex
	id        string
	preamble  string // the system prompt, for a new session's first turn
	planFirst bool   // the next turn is a new build's first: it plans first
	mode      string // the mode OpenCode was last set to
	// model is the model OpenCode has for the session, as session/new said
	// and the adapter last set it; "" after session/load, since a loaded
	// session keeps the model it last ran on, whatever the config's default
	// (model-switch.jsonl), and a build prompt always sets it there.
	model string
	// goal is the goal this session set, "" for none; clearGoal is a
	// ClearGoal that came mid-turn, for the turn's end.
	goal      string
	clearGoal bool
	// hadGoal: this process set a goal, which OpenCode may still hold, met.
	hadGoal bool
	// askedPerson: the step running now called ask_person, whose answer
	// comes as the builder's next message.
	askedPerson bool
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
		// s.model stays "": the first build prompt sets the do model.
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
		var res sessionResult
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
		s.model = res.option("model")
	}

	if s.spec.Effort != "" {
		if err := s.setConfig(ctx, "effort", s.spec.Effort); err != nil {
			return s.startupError("setting effort to "+s.spec.Effort, err)
		}
	}
	return nil
}

// sessionResult is session/new's or session/load's answer.
type sessionResult struct {
	SessionID     string `json:"sessionId"`
	ConfigOptions []struct {
		ID           string `json:"id"`
		CurrentValue string `json:"currentValue"`
	} `json:"configOptions"`
}

func (r sessionResult) option(id string) string {
	for _, o := range r.ConfigOptions {
		if o.ID == id {
			return o.CurrentValue
		}
	}
	return ""
}

// prepare sets OpenCode's mode, and for a build prompt the do model, where
// they are not what it has. Called only by the running turn.
func (s *session) prepare(mode string) error {
	if mode != s.mode {
		if err := s.setConfig(context.Background(), "mode", mode); err != nil {
			return err
		}
		s.mode = mode
	}
	if mode == buildMode && s.model != s.spec.Model {
		if err := s.setConfig(context.Background(), "model", s.spec.Model); err != nil {
			return err
		}
		s.model = s.spec.Model
	}
	return nil
}

func (s *session) setConfig(ctx context.Context, id, value string) error {
	return s.conn.Call(ctx, methodSetConfig, map[string]any{"sessionId": s.ID(), "configId": id, "value": value}, nil)
}

// modelFor is the model a mode runs on: OpenCode never says, so usage is
// put on the model of the mode the adapter set. A build-mode prompt runs on
// the do model because the adapter sets it first when OpenCode has another.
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
		mode, text = planMode, text+"\n\n"+planNote
	}
	s.preamble, s.planFirst = "", false
	s.lastEvent = time.Now()
	go s.turn(text, mode, "")
	return nil
}

// turn runs one turn, then each message queued during it, and ends with one
// turn end. goal, when not "", is set first (SetGoal).
func (s *session) turn(text, mode, goal string) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if goal != "" {
		// The goal's work starts the moment it is set: on the build agent
		// and the do model, set first.
		said, err := "", s.prepare(buildMode)
		if err == nil {
			said, err = s.setGoal(goal)
		}
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code != acp.CodeRequestFailed {
			said, err = strings.TrimPrefix(rpcErr.Message, "Internal error: "), nil
		}
		if err != nil {
			s.mu.Lock()
			s.inTurn = false
			s.mu.Unlock()
			return // the connection is gone; the process's exit ends the session
		}
		if said != "" { // refused: its words end the turn, with no goal
			s.mu.Lock()
			s.inTurn, s.stopping, s.queued, s.clearGoal = false, false, nil, false
			s.mu.Unlock()
			te := adapter.TurnEnd{Text: said, Failed: true}
			s.emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: said, TurnEnd: &te})
			return
		}
	}
	for {
		var res promptResult
		var err error
		skipped := false
		err = s.prepare(mode)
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
			te.Failed = !te.Refused
		} else if !skipped {
			s.reportUsage(res, s.modelFor(mode))
			s.mu.Lock()
			te.Text = s.lastText
			s.mu.Unlock()
		}
		s.mu.Lock()
		asked := s.askedPerson
		s.askedPerson = false
		if mode == planMode && err == nil && res.StopReason == "end_turn" && !s.stopping && !asked {
			// The plan is made: the build agent carries it out, in the same
			// turn as far as the runner knows. A plan that asked the person
			// waits for the answer instead, which runs as a build turn.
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
		s.mu.Unlock()
		if err == nil && !skipped && !te.Stopped && res.StopReason != "end_turn" {
			// max_tokens, max_turn_requests, refusal, none or unknown: a
			// failure, never "Done for now" (as acp's stopStatus).
			te.Failed = true
			if te.Text == "" {
				te.Text = "The agent ended the turn with stop reason " + strconv.Quote(res.StopReason) + "."
			}
		}
		te.Goal = s.goalAtTurnEnd()
		s.mu.Lock()
		if len(s.queued) > 0 && !s.stopping { // sent while the goal was read
			text, mode = strings.Join(s.queued, "\n\n"), buildMode
			s.queued = nil
			s.mu.Unlock()
			continue
		}
		s.inTurn, s.stopping, s.queued, s.lastText = false, false, nil, ""
		s.mu.Unlock()
		s.emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: te.Text, TurnEnd: &te})
		return
	}
}

// ------------------------------------------------------------------ goals ---

// A live session's goal is OpenCode's own `/goal` (2.4.5, testdata/goal.jsonl
// and docs/adapter-opencode.md): `/goal <objective>` sets it and starts its
// work; after each stop a reviewer checks the conversation against it and,
// unless it is met, the agent carries on, all inside the running prompt; a
// cancel pauses it; bare `/goal` says where it stands, as an error. Its
// checks never reach the client, so a goal here raises no
// [adapter.EventGoalCheck]: the run loop's time cap and Stop bound it.

// SetGoal implements [adapter.GoalSetter]: the goal, in a turn of its own.
func (s *session) SetGoal(ctx context.Context, goal string) error {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return s.ClearGoal(ctx)
	}
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inTurn {
		return errors.New("opencode: a turn is running; set the goal when it ends")
	}
	s.inTurn, s.lastEvent = true, time.Now()
	text := s.preamble + goalWork
	s.preamble, s.planFirst = "", false
	go s.turn(text, buildMode, goal)
	return nil
}

// ClearGoal implements [adapter.GoalSetter]. Mid-turn it stops the turn,
// whose end clears the goal; otherwise it clears it now, even when no goal is
// known here: a loaded session may hold one its last process set.
func (s *session) ClearGoal(ctx context.Context) error {
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	if s.inTurn {
		s.clearGoal = true
		s.mu.Unlock()
		return s.StopTurn(ctx)
	}
	s.goal = ""
	s.mu.Unlock()
	// A goal a loaded session holds may be working in the background.
	_ = s.conn.Notify(methodCancel, map[string]any{"sessionId": s.ID()})
	_, err := s.command("/goal clear")
	return err
}

// setGoal sets goal, first clearing whatever goal the session may hold (one
// met earlier stays there as achieved; a loaded session's is unknown):
// OpenCode's refusal in its words, or "" when it took it.
func (s *session) setGoal(goal string) (refused string, err error) {
	if s.hadGoal || s.spec.ResumeID != "" {
		if _, err := s.command("/goal clear"); err != nil {
			return "", err
		}
	}
	said, err := s.command("/goal " + goal)
	if err == nil && said == "" {
		s.mu.Lock()
		s.goal, s.hadGoal = goal, true
		s.mu.Unlock()
	}
	return said, err
}

// goalAtTurnEnd is the goal as the turn ends, for [adapter.TurnEnd.Goal]:
// "met", "open" (still set, or paused by a stop), or "" for none. A
// ClearGoal that came mid-turn clears it here.
func (s *session) goalAtTurnEnd() string {
	s.mu.Lock()
	goal, clear := s.goal, s.clearGoal
	s.clearGoal = false
	if clear {
		s.goal = ""
	}
	s.mu.Unlock()
	if clear {
		// Cancel again first: a stop that came while the goal was being set
		// cancelled nothing, and its work may have started.
		_ = s.conn.Notify(methodCancel, map[string]any{"sessionId": s.ID()})
		_, _ = s.command("/goal clear")
		return ""
	}
	if goal == "" {
		return ""
	}
	said, err := s.command("/goal")
	verdict := goalVerdict(said)
	if err != nil {
		verdict = "open"
	}
	if verdict != "open" {
		s.mu.Lock()
		s.goal = ""
		s.mu.Unlock()
	}
	return verdict
}

// goalVerdict reads bare `/goal`'s answer: "Goal achieved: …" is met,
// "Goal active: …" or "Goal paused: …" is open, and the usage line alone is
// no goal.
func goalVerdict(said string) string {
	switch {
	case strings.HasPrefix(said, "Goal achieved"):
		return "met"
	case strings.HasPrefix(said, "Goal active"), strings.HasPrefix(said, "Goal paused"):
		return "open"
	}
	return ""
}

// commandWait bounds one of OpenCode's own commands, which answer at once.
var commandWait = 30 * time.Second

// command runs one of OpenCode's own slash commands, which start no model
// call: their words when OpenCode answers with an error, as it does with
// every status. err is only a connection gone or a command that never
// answered.
func (s *session) command(text string) (said string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandWait)
	defer cancel()
	err = s.conn.Call(ctx, methodPrompt, map[string]any{
		"sessionId": s.ID(), "prompt": []map[string]string{{"type": "text", "text": text}}}, nil)
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code != acp.CodeRequestFailed {
		return strings.TrimPrefix(rpcErr.Message, "Internal error: "), nil
	}
	return "", err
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
		if strings.HasSuffix(orString(u.Name, u.Title), "ask_person") {
			s.askedPerson = true
		}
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
	// The live ask policy (askpolicy.ShellAsk) for a shell command; a fetch is
	// network; an edit asks only when OpenCode thinks it leaves the folder;
	// anything else, or a command it does not show (a goal's first step's
	// asks come with no input), asks as unknown.
	kind, unattended := "unknown", false
	// leaves: the call may send work or data off this Mac, which a
	// sandboxed build on auto still asks about. A command it does not show
	// might.
	leaves := tc.Kind == "execute"
	sends := "" // what a readable command that leaves does, for its card
	switch tc.Kind {
	case "execute":
		var in struct{ Command, Workdir, Cwd string }
		_ = json.Unmarshal(tc.RawInput, &in)
		if in.Command != "" {
			dir := orString(in.Workdir, in.Cwd)
			kind = askpolicy.ShellAsk(s.spec.WorktreeDir, s.spec.BaseTracked, dir, in.Command)
			unattended = askpolicy.ShellUnattended(s.spec.WorktreeDir, dir, in.Command)
			leaves = askpolicy.ShellLeaves(s.spec.WorktreeDir, dir, in.Command)
			sends = askpolicy.SendsAs(leaves, in.Command)
		}
	case "fetch":
		kind = "network"
	case "edit":
		kind = "outside"
	}
	if tc.Kind != "execute" && tc.Kind != "edit" && (tc.Name == "websearch" || tc.Name == "webfetch") {
		// OpenCode's web tools, by their own name (never a title the agent
		// can write): a search is read-only; a fetch runs unasked only with
		// a plain http(s) URL.
		var in struct{ URL string }
		_ = json.Unmarshal(tc.RawInput, &in)
		kind, unattended = "network", tc.Name == "websearch" || askpolicy.PlainURL(in.URL)
	}
	if kind == "" {
		s.answer(id, p.Options, true)
		return
	}
	if s.proc.sandboxed {
		// The sandbox holds every write to the build's folder: on auto,
		// only what sends work or data off this Mac reaches the person.
		unattended = !leaves && (tc.Kind == "execute" || kind != "push" && kind != "upload")
	}
	s.mu.Lock()
	s.asks[string(id)] = p.Options
	s.askOpen = true
	s.mu.Unlock()
	summary := orString(tc.Title, tc.Name)
	s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: summary, Raw: params,
		Permission: &adapter.PermissionRequest{ID: string(id), Tool: orString(tc.Name, tc.Kind), Kind: kind,
			Summary: summary, Input: tc.RawInput, Unattended: unattended, Sandboxed: s.proc.sandboxed, Sends: sends}})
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
