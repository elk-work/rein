package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// session is one `codex app-server` process on one thread.
//
// Without RunSpec.Live it runs one turn: Rein's unit of work is an Elk run,
// one packet in, one deliverable out, and the session ends when its turn
// does. A follow-up is a new session against the same thread. With Live (an
// Elk V2 build) the process and the thread stay open across turns: each
// turn ends with an EventTurnEnd, Send starts the next one, and StopTurn
// stops the running one without ending the session (live.go).
type session struct {
	connectorURL string
	a            *Adapter
	spec         adapter.RunSpec
	proc         *process
	conn         *conn
	sandbox      sandboxMode
	approval     askForApproval
	started      time.Time

	events chan adapter.Event
	done   chan struct{}

	// emitMu serialises everything that reaches the event channel: sequence
	// numbering, the pre-Start buffer, and the close. Exactly one goroutine
	// sends at a time and Seq is assigned in send order, so a consumer can
	// trust that a gap means a bug rather than a race.
	emitMu       sync.Mutex
	seq          uint64
	buf          []adapter.Event
	opened       bool
	eventsClosed bool
	lastEmit     time.Time
	deltaTail    strings.Builder

	finishOnce sync.Once

	mu             sync.Mutex
	threadID       string
	turnID         string
	model          string
	transcriptPath string
	// reportedTotal is each thread's running token total as last reported,
	// keyed by thread id. Codex reports a total per thread, and a subagent's
	// thread counts from zero, so one shared total turned every switch between
	// threads into a large negative increment (ark:rein#236).
	reportedTotal map[string]tokenUsageBreakdown
	usage         adapter.Usage
	// finalText and lastText are the session's own thread's words only: they
	// become the run's summary, and a subagent's report is not the run's.
	finalText   string
	lastText    string
	pending     map[string]pendingApproval
	questions   []*pendingQuestions
	interrupted bool
	// Live sessions only (live.go). inTurn is true from a turn/start until
	// its turn/completed; stopping marks a turn StopTurn interrupted.
	// work is the queue Send and StopTurn hand their calls to.
	inTurn   bool
	stopping bool
	work     chan func()
	workOnce sync.Once
	// changes are the file changes Codex announced, by item id, for the
	// approval that names only the item (live.go).
	changes map[string]json.RawMessage
	// answeredAt is when the person last answered an ask: the idle guard
	// counts from it too. Not lastEmit, whose lock a blocked emit holds.
	answeredAt time.Time
	// turnSeen: the read loop has seen this session's own turn/started for
	// the running turn. Set and read only there, so it orders against the
	// token readings (onUsage).
	turnSeen bool
	result   adapter.Result
	err      error

	// rateLimit is the subscription window as the last
	// `account/rateLimits/updated` described it, for [session.Telemetry].
	rateLimit *adapter.RateLimit
}

// pendingApproval is a server request waiting on [adapter.Session.Respond].
type pendingApproval struct {
	id     json.RawMessage
	method string
	// profile is the requested permission profile, echoed back verbatim as the
	// grant when the run loop allows it. Request and grant are the same shape
	// in the schema (`RequestPermissionProfile` and `GrantedPermissionProfile`
	// are both `{fileSystem?, network?}`), so echoing is exact rather than a
	// guess at what was asked for.
	profile json.RawMessage
}

func newSession(a *Adapter, spec adapter.RunSpec, proc *process, sb sandboxMode, ap askForApproval) *session {
	return &session{
		a:        a,
		spec:     spec,
		proc:     proc,
		conn:     newConn(proc.stdout, proc.stdin),
		sandbox:  sb,
		approval: ap,
		started:  time.Now(),
		events:   make(chan adapter.Event),
		done:     make(chan struct{}),
		pending:  map[string]pendingApproval{},

		reportedTotal: map[string]tokenUsageBreakdown{},
	}
}

// handshake brings the app server up to a running turn: initialize, the
// `initialized` notification, a thread, and the turn carrying the packet.
//
// The read loop starts first, because every one of those is a request whose
// answer only arrives through it.
func (s *session) handshake(ctx context.Context) error {
	go func() { _ = s.conn.serve(s) }()

	var initRes initializeResponse
	if err := s.conn.call(ctx, methodInitialize, initializeParams{
		ClientInfo: clientInfo{Name: "rein", Version: "0", Title: "Rein runner"},
	}, &initRes); err != nil {
		return s.startupError("initialize", err)
	}
	if err := s.conn.notify(methodInitialized, struct{}{}); err != nil {
		return s.startupError("initialized", err)
	}

	// API-key login (hosted, or a local queue on the person's own key) is
	// scoped to this process's private home and its in-memory store. Never
	// consult or modify the developer's subscription credentials.
	if s.spec.APIKeyAuth() {
		key := s.spec.Env["OPENAI_API_KEY"]
		if key == "" && s.spec.Hosted {
			key = s.spec.Env["CODEX_API_KEY"]
		}
		var login struct {
			Type string `json:"type"`
		}
		if err := s.conn.call(ctx, "account/login/start", struct {
			Type   string `json:"type"`
			APIKey string `json:"apiKey"`
		}{Type: "apiKey", APIKey: key}, &login); err != nil {
			return &adapter.APIAuthError{Because: "Codex API-key login failed"}
		}
		if login.Type != "apiKey" {
			return &adapter.APIAuthError{Because: "Codex did not accept API-key login"}
		}
	}

	// The plan-login check, before any thread exists: a session on an API
	// key or a cloud provider never gets a turn (planauth.go).
	var acct accountReadResponse
	if err := s.conn.call(ctx, methodAccountRead, accountReadParams{}, &acct); err != nil {
		return s.startupError(methodAccountRead, err)
	}
	if err := checkPlanAccount(acct, s.spec.APIKeyAuth()); err != nil {
		return err
	}

	var thr threadResponse
	if s.spec.ResumeID != "" {
		err := s.conn.call(ctx, methodThreadResume, threadResumeParams{
			ThreadID:              s.spec.ResumeID,
			Cwd:                   s.spec.WorktreeDir,
			Sandbox:               s.sandbox,
			ApprovalPolicy:        s.approval,
			Model:                 s.spec.Model,
			DeveloperInstructions: s.spec.SystemPrompt,
			Config:                s.threadConfig(),
			ApprovalsReviewer:     s.reviewer(),
		}, &thr)
		if err != nil {
			var rpcErr *rpcError
			if errors.As(err, &rpcErr) && strings.Contains(rpcErr.Message, "no rollout found") {
				// codex-cli 0.175.0's words for a thread it no longer has.
				return fmt.Errorf("%w: codex has no thread %s", adapter.ErrSessionNotFound, s.spec.ResumeID)
			}
			return s.startupError("thread/resume "+s.spec.ResumeID, err)
		}
	} else {
		err := s.conn.call(ctx, methodThreadStart, threadStartParams{
			Cwd:                   s.spec.WorktreeDir,
			Sandbox:               s.sandbox,
			ApprovalPolicy:        s.approval,
			Model:                 s.spec.Model,
			DeveloperInstructions: s.spec.SystemPrompt,
			Config:                s.threadConfig(),
			ApprovalsReviewer:     s.reviewer(),
		}, &thr)
		if err != nil {
			return s.startupError("thread/start", err)
		}
	}

	if s.spec.Live && (thr.ApprovalPolicy != string(s.approval) || thr.ApprovalsReviewer != "user") {
		// A build that cannot ask the person must not run (live.go).
		return &adapter.Refusal{Err: adapter.ErrNotSupported,
			Line: "Codex would not ask you before what leaves the build's folder (approval policy " +
				orString(thr.ApprovalPolicy, "unknown") + ", reviewer " + orString(thr.ApprovalsReviewer, "unknown") +
				"), so the build did not start."}
	}
	s.mu.Lock()
	s.threadID = thr.Thread.ID
	s.model = thr.Model
	s.transcriptPath = thr.Thread.Path
	s.mu.Unlock()

	if s.spec.Live {
		// A live session with no prompt comes back idle: the next Send
		// starts its turn.
		if s.spec.Prompt == "" {
			return nil
		}
		if err := s.startTurn(ctx, s.spec.Prompt); err != nil {
			return s.startupError("turn/start", err)
		}
		return nil
	}

	prompt := s.spec.Prompt
	if prompt == "" {
		// A resume with no prompt is a legitimate "carry on"; Codex needs
		// *something* in the turn, so say what the run loop means.
		prompt = "Continue the work already in progress in this thread."
	}
	var turnRes turnStartResponse
	if err := s.conn.call(ctx, methodTurnStart, turnStartParams{
		ThreadID: thr.Thread.ID,
		Input:    textInput(prompt),
		Model:    s.spec.Model,
		Effort:   s.spec.Effort,
	}, &turnRes); err != nil {
		return s.startupError("turn/start", err)
	}
	s.mu.Lock()
	s.turnID = turnRes.Turn.ID
	s.mu.Unlock()
	return nil
}

// threadConfig turns [adapter.RunSpec.MCPServers] into the `config` overlay
// `thread/start` accepts — the same dotted overrides `codex -c` takes, as a
// nested object. Verified against the running binary: a server passed this way
// appears in `mcpServer/startupStatus/updated`.
//
// The developer's own `~/.codex/config.toml` servers do not load beside it:
// the session runs under a private CODEX_HOME with no config.toml (home.go,
// ark:rein#21). The built-in apps feature is disabled at process startup
// (ark:rein#22).
func (s *session) threadConfig() map[string]any {
	if len(s.spec.MCPServers) == 0 {
		return nil
	}
	servers := make(map[string]any, len(s.spec.MCPServers))
	for name, cfg := range s.spec.MCPServers {
		servers[name] = cfg
	}
	// Copy each affected table and its existing deny list: RunSpec may share
	// server values with other runs. Never modify the queue's configuration.
	for _, name := range s.spec.DeniedTools {
		server, tool, _ := splitMCPTool(name) // validated before spawning
		original := servers[server].(map[string]any)
		cfg := make(map[string]any, len(original)+1)
		for k, v := range original {
			cfg[k] = v
		}
		var disabled []any
		switch existing := original["disabled_tools"].(type) {
		case []string:
			for _, v := range existing {
				disabled = append(disabled, v)
			}
		case []any:
			disabled = append(disabled, existing...)
		}
		cfg["disabled_tools"] = append(disabled, tool)
		servers[server] = cfg
	}
	return map[string]any{"mcp_servers": servers}
}

// startupError is what a run that never started reports, and it ends up in the
// `stuck` deliverable and the local log — so it has to answer "why" on its
// own. Before ark:rein#38 it said only "initialize: context deadline
// exceeded", which is how a start-up that had been re-indexing 64k rollouts
// for weeks looked exactly like a protocol break after a Codex upgrade.
//
// It says which step stalled and after how long, what the app server had said
// by then (those events are otherwise dropped with the session), the one
// start-up cost this package knows how to cause, and stderr — including when
// stderr is empty, because "Codex printed nothing" is itself a finding.
func (s *session) startupError(stage string, err error) error {
	timedOut := errors.Is(err, context.DeadlineExceeded)
	var head string
	if timedOut {
		head = fmt.Sprintf("codex: `%s app-server` did not answer %s within the %s startup timeout",
			s.a.binary, stage, orDefault(s.spec.Timeouts.Startup, defaultStartupTimeout))
	} else {
		head = fmt.Sprintf("codex: %s failed after %s", stage, time.Since(s.started).Round(100*time.Millisecond))
	}

	var detail strings.Builder
	detail.WriteString("\nwhat the app server said before that: " + s.handshakeTrail())
	if timedOut && stage == methodInitialize {
		if hint := s.proc.home.startupHint(); hint != "" {
			detail.WriteString("\n" + hint)
		}
	}
	if tail := s.proc.stderrTail.String(); tail != "" {
		detail.WriteString("\napp-server stderr:\n" + tail)
	} else {
		detail.WriteString("\napp-server stderr: (nothing)")
	}
	return fmt.Errorf("%s: %w%s", head, err, detail.String())
}

// handshakeTrail summarises the events buffered while Start was running: the
// notifications Codex sent before the step that failed. "nothing" is the
// useful answer when it is the answer — it means Codex was busy before it
// would talk at all.
func (s *session) handshakeTrail() string {
	const keep = 10
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if len(s.buf) == 0 {
		return "nothing"
	}
	var parts []string
	for _, ev := range s.buf {
		text := ev.Text
		if text == "mcpServer/startupStatus/updated" {
			var n struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			}
			if json.Unmarshal(ev.Raw, &n) == nil && n.Name != "" {
				text += " (" + n.Name + ": " + n.Status + ")"
			}
		}
		parts = append(parts, text)
	}
	if len(parts) > keep {
		parts = append([]string{fmt.Sprintf("…%d earlier", len(parts)-keep)}, parts[len(parts)-keep:]...)
	}
	return strings.Join(parts, "; ")
}

// abort tears down a session that never started.
func (s *session) abort() {
	_ = s.conn.close()
	s.proc.kill()
	go func() {
		_ = s.proc.wait()
		s.proc.home.remove()
	}()
}

// run opens the event channel and starts the two watchers a live session
// needs: the process, and the total-time bound.
func (s *session) run() {
	go s.openEvents()

	go func() {
		err := s.proc.wait()
		// A process that exits before turn/completed took the session with it.
		s.finishProcessExit(err)
	}()

	if idle := s.spec.Timeouts.Idle; idle > 0 && s.spec.Live {
		go s.watchIdle(idle)
	}

	if total := s.spec.Timeouts.Total; total > 0 {
		go func() {
			t := time.NewTimer(total)
			defer t.Stop()
			select {
			case <-s.done:
			case <-t.C:
				s.timeOut(total)
			}
		}()
	}
}

// ---------------------------------------------------------------- events ---

// emit is the only path onto the event channel. Sequence numbers are assigned
// here, in send order, from 1.
func (s *session) emit(ev adapter.Event) {
	ev = s.redactEvent(ev)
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
	s.deltaTail.Reset()
	if !s.opened {
		s.buf = append(s.buf, ev)
		return
	}
	s.events <- ev
}

// openEvents releases the events observed during the handshake and switches
// [session.emit] to sending directly. Everything the app server said while
// Start was still running is delivered, in order, before anything that
// happened after it.
func (s *session) openEvents() {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if s.eventsClosed {
		s.buf = nil
		return
	}
	for _, ev := range s.buf {
		s.events <- ev
	}
	s.buf = nil
	s.opened = true
}

// heartbeat coalesces the agent-message delta stream into at most one progress
// event per [Adapter.heartbeat]. One event per token would be useless; none at
// all would read to the watchdog as a stalled agent.
func (s *session) heartbeat(delta string) {
	s.emitMu.Lock()
	if s.eventsClosed {
		s.emitMu.Unlock()
		return
	}
	s.deltaTail.WriteString(delta)
	if s.a.heartbeat <= 0 || time.Since(s.lastEmit) < s.a.heartbeat {
		s.emitMu.Unlock()
		return
	}
	text := s.deltaTail.String()
	s.emitMu.Unlock()
	s.emit(adapter.Event{Kind: adapter.EventProgress, Text: text})
}

// ------------------------------------------------------- handler plumbing ---

// ownThread reports whether a notification naming threadID is about this
// session's own thread — the one thread/start or thread/resume gave it.
//
// Codex runs a subagent (a reviewer the agent starts, say) on a thread of its
// own, and that thread's notifications arrive on this same connection: its
// items, its idle status, its token totals, and its own turn/completed. Before
// ark:rein#236 every one of them was taken as the session's, so a reviewer
// finishing ended the run with the reviewer's words as its summary while the
// main agent was still waiting on it.
//
// An empty threadID is the session's own: every v2 notification names its
// thread, and one that does not cannot be told apart. So is any thread before
// the session has one — a subagent cannot start before the session's turn
// does.
func (s *session) ownThread(threadID string) bool {
	if threadID == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadID == "" || threadID == s.threadID
}

// ownTurn reports whether a turn/completed is the session's own turn: its own
// thread, and the turn turn/start returned. The turn id is checked only when
// both are known, because turn/start's answer and the turn's completion travel
// separately and a very short turn can complete before the answer is recorded.
func (s *session) ownTurn(threadID, turnID string) bool {
	if !s.ownThread(threadID) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return turnID == "" || s.turnID == "" || turnID == s.turnID
}

// onNotification implements [handler]. It runs on the read goroutine, so it
// blocks the stream while an event is being delivered — which is the
// back-pressure the contract asks for.
//
// Only the session's own thread and turn can end the session or supply its
// summary. Other threads — subagents — are relayed as progress (ownThread).
func (s *session) onNotification(method string, params json.RawMessage) {
	switch method {
	case notifyThreadStarted:
		var n threadStartedNotification
		if json.Unmarshal(params, &n) == nil && !s.ownThread(n.Thread.ID) {
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "codex subagent thread started", Raw: params})
			return
		}
		if n.Thread.Path != "" {
			s.mu.Lock()
			if s.transcriptPath == "" {
				s.transcriptPath = n.Thread.Path
			}
			s.mu.Unlock()
		}
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "codex thread started", Raw: params})

	case notifyTurnStarted:
		var n turnNotification
		if json.Unmarshal(params, &n) == nil && !s.ownThread(n.ThreadID) {
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "subagent turn started", Raw: params})
			return
		}
		s.mu.Lock()
		s.turnSeen = true
		s.mu.Unlock()
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "turn started", Raw: params})

	case notifyTurnCompleted:
		var n turnNotification
		if err := json.Unmarshal(params, &n); err != nil {
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "turn/completed (undecodable)", Raw: params})
			return
		}
		if !s.ownTurn(n.ThreadID, n.Turn.ID) {
			// A subagent's turn ending is news for the log, not the end of the
			// run: the main agent's turn is still open, usually waiting on it.
			who := "subagent"
			if s.ownThread(n.ThreadID) {
				who = "another"
			}
			s.emit(adapter.Event{Kind: adapter.EventProgress,
				Text: who + " turn " + orString(n.Turn.Status, "completed"), Raw: params})
			return
		}
		if s.spec.Live {
			s.endLiveTurn(n.Turn)
			return
		}
		s.finishTurn(n.Turn)

	case notifyItemStarted:
		var n itemNotification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		s.onItemStarted(n.Item, params)

	case notifyItemCompleted:
		var n itemNotification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		s.onItemCompleted(n.Item, s.ownThread(n.ThreadID), params)

	case notifyAgentMsgDelta:
		var n agentMessageDeltaNotification
		if json.Unmarshal(params, &n) == nil {
			s.heartbeat(n.Delta)
		}

	case notifyThreadTokenUsage:
		var n threadTokenUsageNotification
		if json.Unmarshal(params, &n) == nil {
			s.onUsage(n.ThreadID, n.TokenUsage, params)
		}

	case notifyThreadStatus:
		var n threadStatusChangedNotification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		if !s.ownThread(n.ThreadID) {
			// A subagent going idle says nothing about whether the agent this
			// session drives is waiting.
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "subagent thread " + n.Status.Type, Raw: params})
			return
		}
		switch n.Status.Type {
		case "idle":
			// A real signal, not a scraped spinner: this is what Rein means by
			// idle (docs/adapters.md).
			s.emit(adapter.Event{Kind: adapter.EventIdle, Text: "thread idle", Raw: params})
		case "active":
			if len(n.Status.ActiveFlags) > 0 {
				s.emit(adapter.Event{Kind: adapter.EventProgress,
					Text: "thread active: " + strings.Join(n.Status.ActiveFlags, ", "), Raw: params})
			}
		case "systemError":
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "thread reported a system error", Raw: params})
		}

	case notifyError:
		var n errorNotification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		text := n.Error.Message
		if n.Error.AdditionalDetails != "" {
			text += ": " + n.Error.AdditionalDetails
		}
		if n.WillRetry {
			// Codex reports a retriable failure and then retries it. Treating
			// one as terminal ends sessions that were about to succeed.
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "retrying after error: " + text, Raw: params})
			return
		}
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "error: " + text, Raw: params})

	case notifyRateLimits:
		// Structured for the fleet reading and the back-off, and still relayed
		// as progress — the run log is where a person reads it.
		var n rateLimitsUpdatedNotification
		if json.Unmarshal(params, &n) == nil {
			s.onRateLimits(n)
		}
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: method, Raw: params})

	default:
		// The vendor emits a great deal Rein has no kind for — MCP startup,
		// rate limits, hooks, realtime. Relay it rather than inventing a kind
		// (docs/adapters.md).
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: method, Raw: params})
	}
}

func (s *session) onItemStarted(item threadItem, raw json.RawMessage) {
	switch item.Type {
	case itemCommandExecution:
		s.emit(adapter.Event{Kind: adapter.EventToolUse, Text: item.Command, Raw: raw,
			Tool: &adapter.ToolUse{ID: item.ID, Name: "shell", Input: jsonObject("command", item.Command, "cwd", item.Cwd)}})
	case itemFileChange:
		s.mu.Lock()
		if s.changes == nil {
			s.changes = map[string]json.RawMessage{}
		}
		s.changes[item.ID] = item.Changes
		s.mu.Unlock()
		s.emit(adapter.Event{Kind: adapter.EventToolUse, Text: "applying a patch", Raw: raw,
			Tool: &adapter.ToolUse{ID: item.ID, Name: "apply_patch", Input: item.Changes}})
	case itemMCPToolCall:
		s.emit(adapter.Event{Kind: adapter.EventToolUse, Text: item.Server + "/" + item.Tool, Raw: raw,
			Tool: &adapter.ToolUse{ID: item.ID, Name: item.Server + "/" + item.Tool, Input: item.Arguments}})
	case itemDynamicToolCall:
		s.emit(adapter.Event{Kind: adapter.EventToolUse, Text: item.Tool, Raw: raw,
			Tool: &adapter.ToolUse{ID: item.ID, Name: item.Tool, Input: item.Arguments}})
	case itemWebSearch:
		s.emit(adapter.Event{Kind: adapter.EventToolUse, Text: item.Query, Raw: raw,
			Tool: &adapter.ToolUse{ID: item.ID, Name: "web_search", Input: jsonObject("query", item.Query)}})
	case itemReasoning:
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "reasoning", Raw: raw})
	case itemUserMessage, itemAgentMessage:
		// The text arrives on item/completed; announcing an empty one twice
		// would just be noise.
	default:
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "item started: " + item.Type, Raw: raw})
	}
}

// onItemCompleted maps one finished item. own is whether it is on the
// session's own thread: a subagent's message is relayed as progress, and never
// becomes the session's text or its summary.
func (s *session) onItemCompleted(item threadItem, own bool, raw json.RawMessage) {
	switch item.Type {
	case itemAgentMessage:
		if item.Text == "" {
			return
		}
		if !own {
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: "subagent: " + item.Text, Raw: raw})
			return
		}
		s.mu.Lock()
		s.lastText = item.Text
		if item.Phase == "final_answer" {
			s.finalText = item.Text
		}
		s.mu.Unlock()
		s.emit(adapter.Event{Kind: adapter.EventText, Text: item.Text, Raw: raw})
	case itemPlan:
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: item.Text, Raw: raw})
	case itemCommandExecution:
		text := "command finished"
		if item.ExitCode != nil {
			text = fmt.Sprintf("command exited %d", *item.ExitCode)
		}
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: text, Raw: raw})
	case itemFileChange, itemMCPToolCall, itemDynamicToolCall, itemWebSearch:
		s.emit(adapter.Event{Kind: adapter.EventProgress, Text: item.Type + " " + item.Status, Raw: raw})
	}
}

// onUsage differences Codex's running total against what has already been
// reported. Rein's usage events are increments (docs/adapters.md), Codex's
// notification is cumulative, and `last` is per model call rather than per
// notification — so neither field can be forwarded as-is.
//
// The total is per thread, so it is differenced per thread. A subagent's
// tokens are the run's spend too and are counted, against its own total.
func (s *session) onUsage(threadID string, u threadTokenUsage, raw json.RawMessage) {
	s.mu.Lock()
	prev, seen := s.reportedTotal[threadID]
	// A resumed thread's total carries its earlier turns, which earlier
	// sessions reported (codex-cli 0.175.0 sends it right after
	// thread/resume). Its first reading is the baseline: all of it between
	// turns, all but the last call's when a turn started first. The thread
	// id is checked loosely: this can arrive before the handshake has
	// recorded the resumed thread's.
	if !seen && s.spec.Live && s.spec.ResumeID != "" &&
		(threadID == "" || s.threadID == "" || threadID == s.threadID) {
		prev = u.Total
		if s.turnSeen {
			prev = tokenUsageBreakdown{
				InputTokens:           u.Total.InputTokens - u.Last.InputTokens,
				OutputTokens:          u.Total.OutputTokens - u.Last.OutputTokens,
				CachedInputTokens:     u.Total.CachedInputTokens - u.Last.CachedInputTokens,
				CacheWriteInputTokens: u.Total.CacheWriteInputTokens - u.Last.CacheWriteInputTokens,
			}
		}
	}
	s.reportedTotal[threadID] = u.Total
	inc := adapter.Usage{
		InputTokens:      u.Total.InputTokens - prev.InputTokens,
		OutputTokens:     u.Total.OutputTokens - prev.OutputTokens,
		CacheReadTokens:  u.Total.CachedInputTokens - prev.CachedInputTokens,
		CacheWriteTokens: u.Total.CacheWriteInputTokens - prev.CacheWriteInputTokens,
		Model:            s.model,
	}
	s.usage.Add(inc)
	s.mu.Unlock()
	if inc.InputTokens == 0 && inc.OutputTokens == 0 &&
		inc.CacheReadTokens == 0 && inc.CacheWriteTokens == 0 {
		return
	}
	s.emit(adapter.Event{Kind: adapter.EventUsage, Usage: &inc, Raw: raw})
}

// onRequest implements [handler]. Every server request gets an answer, even
// the ones this adapter refuses: an unanswered request wedges the turn.
func (s *session) onRequest(id json.RawMessage, method string, params json.RawMessage) {
	select {
	case <-s.done:
		// Nobody is left to answer: nothing is approved after the end.
		s.declineRequest(id, method, codeRequestFailed, "rein: the session has ended")
		return
	default:
	}
	if s.spec.Live && (method == reqCommandApproval || method == reqFileChangeApproval || method == reqPermissionsApproval ||
		method == reqMCPElicitation && liveElicitation(params)) {
		s.liveAsk(id, method, params)
		return
	}
	switch method {
	case reqCommandApproval:
		var p commandApprovalParams
		_ = json.Unmarshal(params, &p)
		s.approvalRequested(id, method, nil, adapter.PermissionRequest{
			Tool:    "shell",
			Summary: approvalSummary(p.Command, p.Reason),
			Input:   params,
		})

	case reqFileChangeApproval:
		var p fileChangeApprovalParams
		_ = json.Unmarshal(params, &p)
		s.approvalRequested(id, method, nil, adapter.PermissionRequest{
			Tool:    "apply_patch",
			Summary: approvalSummary("write files under "+orString(p.GrantRoot, s.spec.WorktreeDir), p.Reason),
			Input:   params,
		})

	case reqPermissionsApproval:
		var p permissionsApprovalParams
		_ = json.Unmarshal(params, &p)
		s.approvalRequested(id, method, p.Permissions, adapter.PermissionRequest{
			Tool:    "permissions",
			Summary: approvalSummary("widen the sandbox", p.Reason),
			Input:   params,
		})

	case reqExecCommandApproval, reqApplyPatchApproval:
		// The v1 spellings. They take a different decision vocabulary
		// (`approved` / `{denied: …}`), and this adapter has never seen the
		// running binary send one — 0.150.1 uses the v2 methods above. Decline
		// rather than answer in a shape that has not been verified.
		s.declineRequest(id, method, codeMethodNotFound,
			"rein: this adapter answers the v2 approval methods; see docs/adapter-codex.md")

	case reqToolUserInput:
		s.questionsRequested(id, params)

	case reqMCPElicitation:
		// MCP can require structured form fields, which Send's string cannot represent.
		s.emit(adapter.Event{Kind: adapter.EventProgress,
			Text: "codex asked for interactive input; rein declined it (" + method + ")", Raw: params})
		s.declineRequest(id, method, codeRequestFailed,
			"rein: this session has no interactive user; answer nothing and continue or stop")

	case reqAuthTokensRefresh:
		// Never. Rein shells out to the vendor binary on the developer's own
		// login and does not read, mint, refresh or replay a credential
		// (docs/adapters.md, elk docs/rein.md §3).
		s.declineRequest(id, method, codeRequestFailed,
			"rein: never handles vendor credentials; refresh the Codex login with `codex login`")

	default:
		s.emit(adapter.Event{Kind: adapter.EventProgress,
			Text: "declined an unsupported server request: " + method, Raw: params})
		s.declineRequest(id, method, codeMethodNotFound, "rein: "+method+" is not implemented by this client")
	}
}

// approvalRequested routes one approval. In a mode that promised approvals it
// becomes an [adapter.EventPermissionRequest] the run loop must answer; in a
// mode that did not, it is answered here from the mode itself — because a
// request nobody promised to answer is a hang, and a hang is worse than either
// decision.
//
// In practice the second branch is unreachable: `read_only` and `full` both
// start the thread with approvalPolicy `never`, under which Codex raises no
// approvals at all. It exists so that a Codex release which starts raising
// them anyway cannot wedge a run.
func (s *session) approvalRequested(id json.RawMessage, method string, profile json.RawMessage, req adapter.PermissionRequest) {
	req.ID = string(id)

	if !s.spec.PermissionMode.NeedsApprovals() {
		allow := s.spec.PermissionMode == adapter.PermissionFull
		s.answerApproval(id, method, profile, allow)
		verb := "denied"
		if allow {
			verb = "auto-approved"
		}
		s.emit(adapter.Event{Kind: adapter.EventProgress,
			Text: fmt.Sprintf("%s %s (permission mode %s)", verb, req.Summary, s.spec.PermissionMode)})
		return
	}

	s.mu.Lock()
	s.pending[req.ID] = pendingApproval{id: id, method: method, profile: profile}
	s.mu.Unlock()
	s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: req.Summary,
		Permission: &req, Raw: req.Input})
}

// answerApproval writes the vendor-shaped answer for one approval method.
func (s *session) answerApproval(id json.RawMessage, method string, profile json.RawMessage, allow bool) {
	switch method {
	case reqMCPElicitation: // an MCP tool call's approval (live.go)
		if allow {
			_ = s.conn.reply(id, map[string]any{"action": "accept", "content": map[string]any{}})
			return
		}
		_ = s.conn.reply(id, map[string]any{"action": "decline"})
	case reqPermissionsApproval:
		// The response grants a profile; there is no "decline" in the shape.
		// Allowing echoes the requested profile back — request and grant are
		// the same schema — and denying grants nothing, which is what "you may
		// do nothing extra" means here.
		if allow && len(profile) > 0 {
			_ = s.conn.reply(id, map[string]json.RawMessage{"permissions": profile})
			return
		}
		_ = s.conn.reply(id, permissionsApprovalResponse{Permissions: map[string]any{}})
	default:
		d := decisionDecline
		if allow {
			d = decisionAccept
		}
		_ = s.conn.reply(id, decisionResponse{Decision: d})
	}
}

func (s *session) declineRequest(id json.RawMessage, method string, code int, msg string) {
	_ = s.conn.replyError(id, code, msg)
}

// ------------------------------------------------------------- interface ---

// ID implements [adapter.Session]. It is the Codex thread id, available from
// the moment Start returns — which is what `rein attach` and a later
// [adapter.RunSpec.ResumeID] need.
func (s *session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.redact(s.threadID)
}

// Events implements [adapter.Session].
func (s *session) Events() <-chan adapter.Event { return s.events }

// Send implements [adapter.Session]. It answers pending questions in order.
// Otherwise mid-turn text is a steer, which is
// Codex's own word for it: the running turn takes the input into account
// rather than a second turn being queued behind it.
func (s *session) Send(ctx context.Context, input string) (retErr error) {
	defer func() { retErr = s.redactError(retErr) }()
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if len(s.questions) > 0 {
		defer s.mu.Unlock()
		p := s.questions[0]
		p.answers[p.questions[p.next].ID] = userInputAnswer{Answers: []string{input}}
		if p.next+1 == len(p.questions) {
			if err := s.conn.reply(p.id, struct {
				Answers map[string]userInputAnswer `json:"answers"`
			}{p.answers}); err != nil {
				return err
			}
			s.questions = s.questions[1:]
		} else {
			p.next++
		}
		return nil
	}
	threadID, turnID := s.threadID, s.turnID
	s.mu.Unlock()
	if s.spec.Live {
		return s.sendLive(input)
	}
	if turnID == "" {
		return fmt.Errorf("codex: no turn is running")
	}
	return s.conn.call(ctx, methodTurnSteer, turnSteerParams{
		ThreadID: threadID, ExpectedTurnID: turnID, Input: textInput(input),
	}, nil)
}

// Respond implements [adapter.Session].
func (s *session) Respond(ctx context.Context, resp adapter.PermissionResponse) (retErr error) {
	defer func() { retErr = s.redactError(retErr) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	if resp.ID == "" {
		return fmt.Errorf("codex: PermissionResponse has no ID")
	}
	s.mu.Lock()
	p, ok := s.pending[resp.ID]
	delete(s.pending, resp.ID)
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("codex: no permission request %q is waiting", resp.ID)
	}
	s.answerApproval(p.id, p.method, p.profile, resp.Allow)
	s.mu.Lock()
	s.answeredAt = time.Now() // the idle guard starts over after the wait
	s.mu.Unlock()
	if !resp.Allow && resp.Reason != "" {
		// The decision shapes carry no reason field, so the only way the agent
		// learns why is to be told. An agent that does not know why retries the
		// same thing (docs/adapters.md).
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = s.Send(ctx, "The previous request was denied. Reason: "+resp.Reason)
		}()
	}
	return nil
}

// Interrupt implements [adapter.Session]. It asks Codex to stop the turn — its
// own interrupt — and only escalates to killing the process if the app server
// does not report the turn ending.
func (s *session) Interrupt(ctx context.Context) (retErr error) {
	defer func() { retErr = s.redactError(retErr) }()
	select {
	case <-s.done:
		return nil
	default:
	}
	s.mu.Lock()
	s.interrupted = true
	threadID, turnID := s.threadID, s.turnID
	idle := s.spec.Live && !s.inTurn
	s.mu.Unlock()
	if idle {
		// A live session between turns has no turn to end: nothing would
		// ever arrive to finish it. Not on the caller's goroutine, which
		// reads the events only once this returns (runner.interrupt).
		go s.finish(adapter.StatusInterrupted, "", nil)
		return nil
	}

	var err error
	if turnID != "" && s.spec.Live {
		// Not on the caller's goroutine, which may be the one the read loop
		// is waiting on to take an event (live.go).
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = s.conn.call(ctx, methodTurnInterrupt, turnInterruptParams{ThreadID: threadID, TurnID: turnID}, nil)
		}()
	} else if turnID != "" {
		err = s.conn.call(ctx, methodTurnInterrupt, turnInterruptParams{
			ThreadID: threadID, TurnID: turnID,
		}, nil)
	}

	go func() {
		select {
		case <-s.done:
		case <-time.After(15 * time.Second):
			s.proc.kill()
		}
	}()
	return err
}

// Wait implements [adapter.Session]. Idempotent.
func (s *session) Wait() (adapter.Result, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result, s.err
}

// -------------------------------------------------------------- finishing ---

// finishTurn ends the session on `turn/completed`, the normal exit.
func (s *session) finishTurn(t turn) {
	s.mu.Lock()
	status := adapter.StatusSucceeded
	var err error
	switch t.Status {
	case turnCompleted:
	case turnInterrupt:
		status = adapter.StatusInterrupted
	case turnFailed:
		status = adapter.StatusFailed
		msg := "codex: the turn failed"
		if t.Error != nil && t.Error.Message != "" {
			msg = "codex: " + t.Error.Message
		}
		err = fmt.Errorf("%s", msg)
	default:
		status = adapter.StatusFailed
		err = fmt.Errorf("codex: turn ended in state %q", t.Status)
	}
	if s.interrupted && status == adapter.StatusSucceeded {
		status = adapter.StatusInterrupted
	}
	summary := s.finalText
	if summary == "" {
		summary = s.lastText
	}
	if summary == "" {
		summary = summaryFromTurn(t)
	}
	s.mu.Unlock()

	s.finish(status, summary, err)
}

// finishProcessExit ends a session whose app server died before its turn did.
func (s *session) finishProcessExit(waitErr error) {
	select {
	case <-s.done:
		return
	default:
	}
	msg := "codex: `codex app-server` exited before the turn completed"
	if waitErr != nil {
		msg = fmt.Sprintf("codex: `codex app-server` exited: %v", waitErr)
	}
	if tail := s.proc.stderrTail.String(); tail != "" {
		msg += "\napp-server stderr:\n" + tail
	}
	s.mu.Lock()
	interrupted := s.interrupted
	s.mu.Unlock()
	status := adapter.StatusFailed
	if interrupted {
		status = adapter.StatusInterrupted
	}
	s.finish(status, "", fmt.Errorf("%s", msg))
}

func (s *session) timeOut(total time.Duration) {
	select {
	case <-s.done:
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = s.Interrupt(ctx)
	cancel()
	s.finish(adapter.StatusTimedOut, "",
		fmt.Errorf("codex: session exceeded its total timeout of %s", total))
}

// finish emits exactly one terminal event, closes the channel, and unblocks
// Wait — once, whichever of the three paths above gets here first.
func (s *session) finish(status adapter.ResultStatus, summary string, ferr error) {
	s.finishOnce.Do(func() {
		summary = s.redact(summary)
		ferr = s.redactError(ferr)

		s.mu.Lock()
		res := adapter.Result{
			Status:    status,
			Summary:   summary,
			SessionID: s.redact(s.threadID),
			Usage:     s.usage,
			Duration:  time.Since(s.started),
			// Codex names the rollout file relative to its own CODEX_HOME,
			// which for a Rein session is the private one about to be removed.
			// The file itself lives under the real home through the `sessions`
			// symlink, so the path only needs putting back.
			TranscriptPath: s.redact(s.proc.home.transcriptPath(s.transcriptPath)),
			ExitCode:       -1,
		}
		s.result = res
		s.err = ferr
		s.mu.Unlock()

		ev := adapter.Event{Kind: adapter.EventDone, Result: &res, Text: res.Summary}
		if ferr != nil {
			ev = adapter.Event{Kind: adapter.EventError, Err: ferr, Text: ferr.Error(), Result: &res}
		}

		// A rotated login has to be said out loud before the channel closes:
		// the private home will be left on disk holding a newer credential
		// than the real one, and nobody would think to look for it.
		if warning := s.proc.home.rotatedLogin(); warning != "" {
			s.emit(adapter.Event{Kind: adapter.EventProgress, Text: warning})
		}

		s.emitMu.Lock()
		if !s.eventsClosed {
			if !s.opened {
				for _, buffered := range s.buf {
					s.events <- buffered
				}
				s.buf = nil
				s.opened = true
			}
			s.seq++
			ev.Seq = s.seq
			ev.At = time.Now()
			s.events <- ev
			s.eventsClosed = true
			close(s.events)
		}
		s.emitMu.Unlock()

		close(s.done)

		// Stopping stdin is how the app server is told the client is done; the
		// kill is the backstop for one that does not take the hint.
		_ = s.conn.close()
		go func() {
			select {
			case <-time.After(10 * time.Second):
				s.proc.kill()
			}
		}()

		// The exit code is only knowable after the process has gone, and Wait
		// has already been unblocked, so record it for a later Wait rather
		// than holding the first one up for a process that may linger.
		go func() {
			_ = s.proc.wait()
			s.mu.Lock()
			s.result.ExitCode = s.proc.exitCode()
			s.mu.Unlock()
			// Only once the process is gone: it writes its rollout and its
			// history right up to exit.
			s.proc.home.remove()
		}()
	})
}

// summaryFromTurn falls back to the last agent message carried on the
// completed turn, for a session whose item notifications were missed.
func summaryFromTurn(t turn) string {
	for i := len(t.Items) - 1; i >= 0; i-- {
		if t.Items[i].Type == itemAgentMessage && t.Items[i].Text != "" {
			return t.Items[i].Text
		}
	}
	return ""
}

func approvalSummary(what, reason string) string {
	switch {
	case what != "" && reason != "":
		return what + " — " + reason
	case what != "":
		return what
	case reason != "":
		return reason
	}
	return "an approval was requested"
}

func orString(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// jsonObject builds a small JSON object from alternating key/value strings. It
// exists so a ToolUse.Input is always valid JSON even when the vendor gave the
// adapter loose fields rather than an argument blob.
func jsonObject(kv ...string) json.RawMessage {
	m := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			m[kv[i]] = kv[i+1]
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}
