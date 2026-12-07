package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/elk-work/rein/internal/adapter"
)

// Asks on a live session (D1: ASK-A). Claude Code, started with
// `--permission-prompt-tool stdio`, writes a `control_request` of subtype
// `can_use_tool` for every call and waits — 30 minutes and more, measured —
// for a `control_response` on stdin. The ask policy (askpolicy.go) answers
// what is free at once; the rest becomes an [adapter.EventPermissionRequest]
// and waits for [Session.Respond], with no deadline. The CLI asks parallel
// calls one at a time, so at most one is open. An interrupt while one is open
// makes the CLI send `control_cancel_request` for it, which Rein reports as
// withdrawn.

// controlLine is a control_request or control_cancel_request from the CLI.
type controlLine struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
	} `json:"request"`
}

// handleControl takes a control line off the stream, unredacted, so the
// call can be answered verbatim. It reports whether the line was one.
func (s *Session) handleControl(raw []byte) bool {
	if !bytes.Contains(raw, []byte(`"control_request"`)) && !bytes.Contains(raw, []byte(`"control_cancel_request"`)) {
		return false
	}
	var c controlLine
	if json.Unmarshal(raw, &c) != nil {
		return false
	}
	switch c.Type {
	case "control_request":
		if c.Request.Subtype != "can_use_tool" {
			s.writeControl(c.RequestID, nil, "Rein does not answer "+c.Request.Subtype)
			return true
		}
		s.askMu.Lock()
		if s.policy == nil {
			s.policy = newAskPolicy(s.spec.WorktreeDir, s.trackedAtBase())
		}
		unattended := s.policy.unattended(c.Request.ToolName, c.Request.Input)
		kind, ask, after := s.policy.classify(c.Request.ToolName, c.Request.Input)
		if s.sandboxed {
			// The sandbox holds every write to the build's folder: on auto,
			// only what sends work or data off this Mac reaches the person.
			// A shell command's push or upload is in sends.
			unattended = !s.policy.sends && (c.Request.ToolName == "Bash" || kind != askPush && kind != askUpload)
		}
		s.askMu.Unlock()
		if !ask {
			s.writeControl(c.RequestID, allowBody(c.Request.Input), "")
			return true
		}
		s.askMu.Lock()
		s.askID, s.askInput, s.askAfter = c.RequestID, c.Request.Input, after
		s.askMu.Unlock()
		s.askSince.Store(s.awakeNow())
		s.askOpen.Store(true)
		s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: askSummary(c.Request.ToolName, c.Request.Input),
			Permission: &adapter.PermissionRequest{ID: c.RequestID, Tool: c.Request.ToolName, Kind: kind,
				Summary: askSummary(c.Request.ToolName, c.Request.Input), Input: c.Request.Input,
				Unattended: unattended, Sandboxed: s.sandboxed, Plain: askPlain(c.Request.ToolName, c.Request.Input),
				Sends: sendsAs(s.policy.sends, c.Request.Input)}})
		return true
	case "control_cancel_request":
		s.askMu.Lock()
		open := c.RequestID != "" && c.RequestID == s.askID
		if open {
			s.askID, s.askInput = "", nil
		}
		s.askMu.Unlock()
		if open {
			s.resumeClocks()
			s.emit(adapter.Event{Kind: adapter.EventPermissionRequest, Text: "the agent withdrew its ask",
				Permission: &adapter.PermissionRequest{ID: c.RequestID, Withdrawn: true}})
		}
		return true
	}
	return false
}

// answerAsk is Respond on a live session: it answers the open ask only.
func (s *Session) answerAsk(resp adapter.PermissionResponse) error {
	select {
	case <-s.done:
		return adapter.ErrSessionClosed
	default:
	}
	s.askMu.Lock()
	if s.askID == "" || resp.ID != s.askID {
		s.askMu.Unlock()
		return fmt.Errorf("claude: no open ask %q to answer", resp.ID)
	}
	input := s.askInput
	s.askID, s.askInput = "", nil
	if resp.Allow && s.policy != nil {
		s.policy.allowed(s.askAfter)
	}
	s.askAfter = ""
	s.askMu.Unlock()
	s.resumeClocks()
	if resp.Allow {
		return s.writeControl(resp.ID, allowBody(input), "")
	}
	return s.writeControl(resp.ID, map[string]any{"behavior": "deny", "message": firstNonEmpty(resp.Reason, "Not now")}, "")
}

// resumeClocks closes the ask's pause: the turn's budget does not count the
// wait, and its idle clock starts over.
func (s *Session) resumeClocks() {
	if s.askOpen.Swap(false) {
		s.turnStarted.Add(s.awakeNow() - s.askSince.Load())
	}
	s.markActivity()
}

func allowBody(input json.RawMessage) map[string]any {
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	return map[string]any{"behavior": "allow", "updatedInput": input}
}

// writeControl answers a control request: body on success, or an error.
func (s *Session) writeControl(id string, body map[string]any, errText string) error {
	resp := map[string]any{"subtype": "success", "request_id": id, "response": body}
	if errText != "" {
		resp = map[string]any{"subtype": "error", "request_id": id, "error": errText}
	}
	blob, err := json.Marshal(map[string]any{"type": "control_response", "response": resp})
	if err != nil {
		return errors.New("claude: encoding a control response")
	}
	return s.writeLine(blob)
}

// trackedAtBase is the ask policy's view of the build's base commit, read
// once per session (trackedAt).
func (s *Session) trackedAtBase() func(string) bool {
	if s.atBase == nil {
		s.atBase = trackedAt(s.spec.WorktreeDir, s.spec.BaseSHA)
	}
	return s.atBase
}

// trackedAt reports every file tracked at base, and every directory one lies
// under. With no base, or one git cannot read, everything counts as existing,
// so every delete asks.
func trackedAt(worktree, base string) func(string) bool {
	all := func(string) bool { return true }
	if base == "" {
		return all
	}
	out, err := exec.Command("git", "-C", worktree, "ls-tree", "-r", "-z", "--name-only", base).Output()
	if err != nil {
		return all
	}
	// Folded on macOS, whose file names ignore case (foldCase).
	set := map[string]bool{}
	for _, p := range strings.Split(foldCase(string(out)), "\x00") {
		for p != "" && !set[p] {
			set[p] = true
			i := strings.LastIndexByte(p, '/')
			if i < 0 {
				break
			}
			p = p[:i]
		}
	}
	return func(p string) bool { return set[foldCase(p)] }
}

// ShellAsk is a live build's ask policy for one shell command, for another
// runtime whose shell tool runs a command line in a directory (opencode): the
// ask kind (install, network, push, delete, outside), or "" when it runs free.
// dir is the command's working directory, relative to the worktree or
// absolute; empty is the worktree.
//
// A directory outside the worktree is an outside ask, whatever the command.
func ShellAsk(worktree, baseSHA, dir, command string) string {
	p := newAskPolicy(worktree, trackedAt(worktree, baseSHA))
	cwd, in := p.cwdInside(dir)
	if !in {
		return askOutside
	}
	p.cwd = cwd
	kind, _ := p.command(command)
	return kind
}

// ShellUnattended reports whether a shell command ShellAsk asks about may be
// answered without the person on autonomy auto: the strict allowlist
// (unattended.go), never the ask kind alone.
func ShellUnattended(worktree, dir, command string) bool {
	p := newAskPolicy(worktree, func(string) bool { return true })
	cwd, in := p.cwdInside(dir)
	return in && p.unattendedCommand(cwd, command)
}

// ShellLeaves reports whether a shell command may send work or data off this
// Mac: a push or an upload in any part of it, or a word that reads as one
// in a line the policy cannot read (mayLeave); a fetch that sends only to
// this Mac does not count. A sandboxed build on auto asks the person only
// for these.
func ShellLeaves(worktree, dir, command string) bool {
	p := newAskPolicy(worktree, func(string) bool { return true })
	p.cwd, _ = p.cwdInside(dir)
	kind, _ := p.command(command)
	return p.sends || mayLeave(command, kind != askUnknown)
}

// SendsAs is what a command that sends does, for its card: "push" when it
// pushes, else "upload"; "" when sends is false.
func SendsAs(sends bool, command string) string {
	if !sends {
		return ""
	}
	words := shellWords(proseless(command)) // a label only: a message saying push is not one
	for i, w := range words {
		if w == "push" && (i == 0 || words[i-1] != "stash") {
			return "push"
		}
	}
	return "upload"
}

func sendsAs(sends bool, input json.RawMessage) string {
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(input, &in)
	return SendsAs(sends, in.Command)
}

// askPlain is the agent's own sentence for the call, when it wrote one: the
// Bash tool's description. The runner checks it is plain before using it.
func askPlain(tool string, input json.RawMessage) string {
	var in struct {
		Description string `json:"description"`
	}
	if tool == "Bash" {
		_ = json.Unmarshal(input, &in)
	}
	return in.Description
}

// askSummary is the one line a person reads on the ask.
func askSummary(tool string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	str := func(k string) string { v, _ := in[k].(string); return truncate(firstLine(v), 200) }
	switch {
	case tool == "Bash":
		return str("command")
	case fileTools[tool] != "":
		return tool + " " + str(fileTools[tool])
	case tool == "WebFetch":
		return "Fetch " + str("url")
	case tool == "WebSearch":
		return "Search the web for " + str("query")
	case strings.HasPrefix(tool, "mcp__"):
		parts := strings.SplitN(strings.TrimPrefix(tool, "mcp__"), "__", 2)
		if len(parts) == 2 {
			return "Use " + parts[1] + " from " + parts[0]
		}
	}
	return tool
}
