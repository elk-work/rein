package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/askpolicy"
)

// A live session (RunSpec.Live, an Elk V2 build) keeps `codex app-server`
// and its thread open across turns. Each turn is a turn/start on the same
// thread; its turn/completed is an EventTurnEnd, never the session's end.
// Send starts the next turn, or steers the running one. StopTurn is
// turn/interrupt, and the session waits for the next message. Interrupt
// ends the session.

// LiveSessions implements [adapter.LiveCapable].
//
// A live Codex build runs with danger-full-access and approvalPolicy
// `untrusted`: Codex raises every command and patch it does not trust as an
// approval, and liveAsk answers it through the live ask policy, as OpenCode's
// build does. On autonomy auto on a Mac it also runs inside Rein's write
// sandbox, and does not start when that fails (spawnProcess); a thread that
// would not take the approval policy does not start either (handshake).
func (a *Adapter) LiveSessions() bool { return true }

// startTurn starts a turn on the session's thread with the spec's model and
// effort, which is also how a build's model change reaches a resumed thread.
// The caller has marked the session in a turn (sendLive, handshake). A stop
// that landed before the turn had an id interrupts it as soon as it has one.
func (s *session) startTurn(ctx context.Context, text string) error {
	s.mu.Lock()
	threadID := s.threadID
	s.inTurn, s.turnID = true, ""
	s.mu.Unlock()
	s.emitMu.Lock()
	s.lastEmit = time.Now() // the idle guard measures the turn from here
	s.emitMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var res turnStartResponse
	err := s.conn.call(ctx, methodTurnStart, turnStartParams{
		ThreadID:          threadID,
		Input:             textInput(text),
		Model:             s.spec.Model,
		Effort:            s.spec.Effort,
		ApprovalsReviewer: s.reviewer(),
	}, &res)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.inTurn = false
		return err
	}
	if s.inTurn { // a very short turn can complete before its answer arrives
		s.turnID = res.Turn.ID
		if s.stopping {
			go s.interrupt(threadID, res.Turn.ID)
		}
	}
	return nil
}

// callTimeout bounds a call a live session makes on its worker: a turn/start
// or a steer the app server never answers must not hold the next message.
const callTimeout = 30 * time.Second

// reviewer is who Codex routes approvals to: the person, through Rein, in a
// live session. Codex 0.175.0 defaults eligible accounts to `auto_review`, a
// model of its own deciding them.
func (s *session) reviewer() string {
	if s.spec.Live {
		return "user"
	}
	return ""
}

// The build loop that calls Send and StopTurn is also the one reading the
// session's events, and the app server's answer to a call arrives on the
// read loop, which waits while it hands an event over. So a live session
// never makes those calls on the caller's goroutine. A message queues, in
// order, for one worker (work); a stop never queues behind one. A turn that
// cannot start ends at once as failed, in Codex's words.

// sendLive queues a message: the next turn, or a steer of the running one.
// With no turn running the session counts as in one from here, so a stop
// that comes before the worker starts the turn stops it.
func (s *session) sendLive(input string) error {
	s.mu.Lock()
	fresh := !s.inTurn
	if fresh {
		s.inTurn, s.turnID = true, ""
	}
	s.mu.Unlock()
	return s.enqueue(func() {
		s.mu.Lock()
		threadID, turnID, stopped := s.threadID, s.turnID, s.stopping
		s.mu.Unlock()
		if s.isInterrupted() {
			s.finish(adapter.StatusInterrupted, "", nil) // ended before its turn began
			return
		}
		if fresh && stopped {
			// Stopped before it began: a turn that never ran ends stopped,
			// and the message goes with it, as with any stopped turn.
			s.endUnstarted(adapter.TurnEnd{Stopped: true})
			return
		}
		if !fresh {
			ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
			err := s.conn.call(ctx, methodTurnSteer, turnSteerParams{
				ThreadID: threadID, ExpectedTurnID: turnID, Input: textInput(input),
			}, nil)
			cancel()
			if err == nil {
				return
			}
			// The steer lost a race with the turn's end, or landed on a
			// stopped turn: the message starts the next turn once that one
			// has ended. Never dropped; the idle guard bounds the wait.
			if !s.waitTurnEnd() {
				return // the session ended
			}
			s.mu.Lock()
			s.inTurn, s.turnID = true, ""
			s.mu.Unlock()
		}
		if err := s.startTurn(context.Background(), input); err != nil {
			s.endUnstarted(adapter.TurnEnd{Failed: true, Text: "Codex did not start the turn: " + err.Error()})
		}
	})
}

// endUnstarted ends a turn that never got an id.
func (s *session) endUnstarted(te adapter.TurnEnd) {
	s.mu.Lock()
	s.inTurn, s.stopping, s.turnID = false, false, ""
	s.mu.Unlock()
	s.emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: te.Text, TurnEnd: &te})
}

// StopTurn implements [adapter.TurnStopper]: turn/interrupt, which ends the
// running turn as interrupted and leaves the thread and the process open.
// A turn not yet started is stopped when it would start (sendLive,
// startTurn).
func (s *session) StopTurn(ctx context.Context) error {
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inTurn {
		return nil
	}
	s.stopping = true
	if s.turnID != "" {
		go s.interrupt(s.threadID, s.turnID)
	}
	return nil
}

func (s *session) interrupt(threadID, turnID string) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_ = s.conn.call(ctx, methodTurnInterrupt, turnInterruptParams{ThreadID: threadID, TurnID: turnID}, nil)
}

// enqueue hands one call to the session's worker.
// ponytail: a 64-deep queue; Send blocks behind a full one, which a build
// loop sending one message at a time never fills.
func (s *session) enqueue(f func()) error {
	s.workOnce.Do(func() {
		s.work = make(chan func(), 64)
		go func() {
			for {
				select {
				case f := <-s.work:
					f()
				case <-s.done:
					return
				}
			}
		}()
	})
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	case s.work <- f:
		return nil
	}
}

// waitTurnEnd waits for the running turn to end; false when the session
// ended first.
// ponytail: polls every 50ms; a turn-end channel if this ever shows in a profile.
func (s *session) waitTurnEnd() bool {
	for {
		s.mu.Lock()
		inTurn := s.inTurn
		s.mu.Unlock()
		if !inTurn {
			return true
		}
		select {
		case <-s.done:
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// endLiveTurn is the session's own turn/completed in a live session: one
// EventTurnEnd, and the session waits for the next message. A session
// Interrupt was called on ends here instead.
func (s *session) endLiveTurn(t turn) {
	s.mu.Lock()
	te := adapter.TurnEnd{Stopped: s.stopping || t.Status == turnInterrupt}
	switch t.Status {
	case turnCompleted, turnInterrupt:
	case turnFailed:
		te.Failed, te.Text = true, "the turn failed"
		if t.Error != nil {
			te.Text = orString(t.Error.Message, te.Text)
			var info string
			_ = json.Unmarshal(t.Error.CodexErrorInfo, &info)
			switch info {
			case "usageLimitExceeded":
				if rl := s.rateLimit; rl != nil && rl.ResetsAt.After(time.Now()) {
					te.Failed, te.LimitUntil = false, rl.ResetsAt
				} else {
					te.Failed, te.RateLimited = false, true
				}
			case "rateLimitExceeded", "serverOverloaded":
				te.Failed, te.RateLimited = false, true
			}
		}
	default:
		te.Failed, te.Text = true, fmt.Sprintf("the turn ended in state %q", t.Status)
	}
	if te.Text == "" {
		te.Text = orString(s.finalText, orString(s.lastText, summaryFromTurn(t)))
	}
	// Nothing from this turn carries into the next: an unanswered question
	// would take the next message as its answer, and an open ask is
	// withdrawn, so the build closes it.
	var withdrawn []string
	for id := range s.pending {
		withdrawn = append(withdrawn, id)
	}
	s.inTurn, s.stopping, s.turnID, s.turnSeen = false, false, "", false
	s.finalText, s.lastText = "", ""
	s.questions, s.pending, s.changes = nil, map[string]pendingApproval{}, nil
	interrupted := s.interrupted
	s.mu.Unlock()
	for _, id := range withdrawn {
		s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: "the agent withdrew its ask",
			Permission: &adapter.PermissionRequest{ID: id, Withdrawn: true}})
	}

	if interrupted {
		s.finish(adapter.StatusInterrupted, te.Text, nil)
		return
	}
	s.emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: te.Text, TurnEnd: &te})
}

// watchIdle ends a live session whose turn has said nothing for idle, unless
// it is waiting on an answer from the person.
func (s *session) watchIdle(idle time.Duration) {
	t := time.NewTicker(max(idle/10, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.mu.Lock()
		busy := s.inTurn && len(s.pending) == 0 && len(s.questions) == 0
		answered := time.Since(s.answeredAt) > idle
		s.mu.Unlock()
		s.emitMu.Lock()
		quiet := time.Since(s.lastEmit) > idle && answered
		s.emitMu.Unlock()
		if busy && quiet {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.Interrupt(ctx)
			cancel()
			s.finish(adapter.StatusTimedOut, "", fmt.Errorf("codex: no event from the agent for %s in a turn", idle))
			return
		}
	}
}

// liveAsk answers one approval in a live session through the live ask policy
// (internal/adapter/askpolicy), as OpenCode's build does: what the policy
// frees is approved at once, and everything else is an ask the build loop
// shows and answers through Respond.
func (s *session) liveAsk(id json.RawMessage, method string, params json.RawMessage) {
	wt, tracked := s.spec.WorktreeDir, s.spec.BaseTracked
	var kind, sends, tool, summary string
	var unattended, leaves bool
	var profile json.RawMessage
	input := params
	switch method {
	case reqCommandApproval:
		var p commandApprovalParams
		_ = json.Unmarshal(params, &p)
		tool, summary, input = "shell", p.Command, jsonObject("command", p.Command, "cwd", p.Cwd)
		kind, leaves = askpolicy.Unknown, true // a command Codex does not show might do anything
		network := len(p.NetworkApprovalContext) > 0 && string(p.NetworkApprovalContext) != "null"
		switch {
		case network:
			// Network access for a command: never judged by its text.
			kind = askpolicy.Network
			summary = approvalSummary("reach the network for "+orString(p.Command, "a command"), p.Reason)
		case p.Kind != "" && p.Kind != "command":
			// Input to a running terminal, or a checkpoint Codex wants a
			// person for: the command's text says nothing about it.
			summary = approvalSummary(p.Kind+": "+p.Command, p.Reason)
		case p.Command != "":
			cmd := shellScript(p.Command)
			kind = askpolicy.ShellAsk(wt, tracked, p.Cwd, cmd)
			unattended = askpolicy.ShellUnattended(wt, p.Cwd, cmd)
			leaves = askpolicy.ShellLeaves(wt, p.Cwd, cmd)
			sends = askpolicy.SendsAs(leaves, cmd)
		}
	case reqMCPElicitation:
		// Only an MCP tool call's approval reaches here (liveElicitation):
		// a build's own Elk tools run free, any other tool asks.
		var p mcpApproval
		_ = json.Unmarshal(params, &p)
		tool = "mcp__" + p.ServerName + "__" + p.Meta.ToolName
		summary, input, leaves = orString(p.Message, "run "+tool), p.Meta.ToolParams, true
		if _, ask, _ := askpolicy.New(wt, nil).Classify(tool, input); ask {
			kind = askpolicy.Unknown
		}
	case reqFileChangeApproval:
		var p fileChangeApprovalParams
		_ = json.Unmarshal(params, &p)
		tool = "apply_patch"
		kind, summary = s.changeAsk(p)
	default: // item/permissions/requestApproval: a wider sandbox
		var p permissionsApprovalParams
		_ = json.Unmarshal(params, &p)
		tool, kind, profile = "permissions", askpolicy.Outside, p.Permissions
		summary = approvalSummary("widen what Codex may do", p.Reason)
	}
	if kind == "" {
		s.answerApproval(id, method, profile, true)
		return
	}
	if s.proc.sandboxed {
		// The sandbox holds every write to the build's folder: on auto,
		// only what sends work or data off this Mac reaches the person.
		unattended = !leaves && (method == reqCommandApproval || kind != askpolicy.Push && kind != askpolicy.Upload)
	}
	req := adapter.PermissionRequest{ID: string(id), Tool: tool, Kind: kind, Summary: summary, Input: input,
		Unattended: unattended, Sandboxed: s.proc.sandboxed, Sends: sends}
	s.mu.Lock()
	s.pending[req.ID] = pendingApproval{id: id, method: method, profile: profile}
	s.mu.Unlock()
	s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: summary, Permission: &req, Raw: params})
}

// mcpApproval is an `mcpServer/elicitation/request` Codex sends to approve
// an MCP tool call, as codex-cli 0.175.0 sends it under approvalPolicy
// untrusted: `_meta.codex_approval_kind` is "mcp_tool_call".
type mcpApproval struct {
	ServerName string `json:"serverName"`
	Message    string `json:"message"`
	Meta       struct {
		Kind       string          `json:"codex_approval_kind"`
		ToolName   string          `json:"tool_name"`
		ToolParams json.RawMessage `json:"tool_params"`
	} `json:"_meta"`
}

// liveElicitation reports whether an elicitation is an MCP tool call's
// approval, which a live session answers as an ask. Any other is declined.
func liveElicitation(params json.RawMessage) bool {
	var p mcpApproval
	return json.Unmarshal(params, &p) == nil && p.Meta.Kind == "mcp_tool_call" && p.Meta.ToolName != ""
}

// wrappedShell is the line codex-cli 0.175.0 shows for every command: the
// user's shell running one script, `/bin/zsh -lc '<script>'`.
var wrappedShell = regexp.MustCompile(`^(?:/bin/|/usr/bin/)?(?:zsh|bash|sh) -l?c (.+)$`)

// shellScript is the script inside a wrapped command, so the ask policy reads
// what runs rather than a nested shell, which it always asks about. A line
// that is not one quoted script is given back as it is, and asks.
func shellScript(cmd string) string {
	m := wrappedShell.FindStringSubmatch(cmd)
	if m == nil {
		return cmd
	}
	if s, ok := oneWord(m[1]); ok {
		return s
	}
	return cmd
}

// oneWord unquotes w when it is exactly one shell word with no expansion.
func oneWord(w string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(w); {
		switch c := w[i]; c {
		case '\'':
			j := strings.IndexByte(w[i+1:], '\'')
			if j < 0 {
				return "", false
			}
			b.WriteString(w[i+1 : i+1+j])
			i += j + 2
		case '"':
			for i++; ; i++ {
				if i >= len(w) {
					return "", false
				}
				if w[i] == '"' {
					i++
					break
				}
				if w[i] == '\\' && i+1 < len(w) && strings.IndexByte("$`\"\\\n", w[i+1]) >= 0 {
					i++
				} else if w[i] == '$' || w[i] == '`' {
					return "", false
				}
				b.WriteByte(w[i])
			}
		case '\\':
			if i+1 >= len(w) {
				return "", false
			}
			b.WriteByte(w[i+1])
			i += 2
		default:
			if strings.IndexByte(" \t\n;&|<>()$`*?[~#", c) >= 0 {
				return "", false
			}
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), b.Len() > 0
}

// changeAsk is the ask policy for a patch, read off the changes its
// item/started announced: a write outside the worktree (or into its .git)
// is outside, removing or moving a file tracked at the base commit is a
// delete, and a patch whose changes were not seen is unknown.
func (s *session) changeAsk(p fileChangeApprovalParams) (kind, summary string) {
	if p.GrantRoot != "" {
		return askpolicy.Outside, approvalSummary("write files under "+p.GrantRoot, p.Reason)
	}
	s.mu.Lock()
	raw := s.changes[p.ItemID]
	s.mu.Unlock()
	var changes []struct {
		Path string `json:"path"`
		Kind struct {
			Type     string `json:"type"`
			MovePath string `json:"move_path"`
		} `json:"kind"`
	}
	if json.Unmarshal(raw, &changes) != nil || len(changes) == 0 {
		return askpolicy.Unknown, approvalSummary("change files", p.Reason)
	}
	pol := askpolicy.New(s.spec.WorktreeDir, askpolicy.TrackedAt(s.spec.BaseTracked))
	atBase := askpolicy.TrackedAt(s.spec.BaseTracked)
	var paths []string
	for _, c := range changes {
		paths = append(paths, c.Path)
		for _, f := range []string{c.Path, c.Kind.MovePath} {
			if f == "" {
				continue
			}
			in, _ := json.Marshal(map[string]string{"file_path": f})
			if k, ask, _ := pol.Classify("Write", in); ask {
				kind = k
			}
		}
		gone := c.Kind.Type == "delete" || c.Kind.Type == "update" && c.Kind.MovePath != ""
		if rel, ok := s.relPath(c.Path); gone && kind == "" && (!ok || atBase(rel)) {
			kind = askpolicy.Delete
		}
	}
	return kind, "change " + strings.Join(paths, ", ")
}

// relPath is f relative to the worktree, slash-separated, through symlinks.
func (s *session) relPath(f string) (string, bool) {
	wt := s.spec.WorktreeDir
	if !filepath.IsAbs(f) {
		f = filepath.Join(wt, f)
	}
	for _, root := range []string{wt, evalOr(wt)} {
		for _, p := range []string{f, filepath.Join(evalOr(filepath.Dir(f)), filepath.Base(f))} {
			if rel, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel), true
			}
		}
	}
	return "", false
}

func evalOr(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func (s *session) isInterrupted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupted
}
