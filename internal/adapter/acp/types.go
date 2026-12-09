package acp

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// Profile is one agent's ACP: how to start it, and the few places it departs
// from plain ACP. Only Kind and Start are required; every hook left nil means
// the agent speaks plain ACP there.
//
// What a plain Profile gets: asks on a live build go through askpolicy (a
// shell command and a fetch are read; any other tool asks as unknown). On a
// one-turn run nobody answers asks, so the permission mode does, and
// read_only allows them: safe only where Start runs the agent in a sandbox
// that refuses writes, as Grok's does (DenyReadOnlyAsks where none does). The session enforces Timeouts.Idle
// itself. Not yet in the session: usage from the prompt result, redaction of
// provider keys.
type Profile struct {
	// Kind is the agent kind, the prefix of every error the session makes.
	Kind string

	// Start launches the agent with its stdio for the session's use. It is
	// the adapter's own: its binary, its environment, its sandbox, and in a
	// test, a stand-in.
	Start func(ctx context.Context, spec adapter.RunSpec) (*Process, error)

	// OnInitialize reads the initialize result once the protocol version is
	// agreed, and refuses an agent it cannot use, before any session exists.
	OnInitialize func(result json.RawMessage) error

	// SessionMeta is session/new's `_meta`. A Profile that sets it carries
	// RunSpec.SystemPrompt there itself; without it the system prompt leads
	// the session's first prompt, which is plain ACP's only channel for it.
	SessionMeta func(spec adapter.RunSpec) any

	// OnExtension takes a notification plain ACP does not define: another
	// method, or a session/update kind the session does not know. It reports
	// whether it handled it; one it did not becomes a progress event.
	OnExtension func(s *Session, method string, params json.RawMessage) bool

	// OnPromptResult reads a turn's session/prompt result before the turn
	// ends, for what an agent says there beyond the stop reason.
	OnPromptResult func(s *Session, result json.RawMessage)

	// OnFinish runs once as the session ends, before its terminal event,
	// with the error it ends on.
	OnFinish func(s *Session, err error)

	// DenyReadOnlyAsks answers a one-turn read_only run's asks "no". Set it
	// where no sandbox stands behind read_only, so an allow would be an allow
	// (Gemini's plan mode is the agent's own policy, nothing more).
	DenyReadOnlyAsks bool

	// Heartbeat coalesces streamed message and thought chunks into at most
	// one progress event per interval, so a long turn is not silence to a
	// watchdog. Zero sends none.
	Heartbeat time.Duration
}

// Process is one agent process, or a test's stand-in.
type Process struct {
	Stdin  io.WriteCloser
	Stdout io.Reader
	// Stderr is the last lines the process wrote, for an error. Optional.
	Stderr func() string
	// Wait blocks until the process has exited; it is called more than once.
	Wait func() error
	Kill func()
	// ExitCode is the exit code once Wait has returned. Optional.
	ExitCode func() int
	// Cleanup runs once after the process has exited. Optional.
	Cleanup func()
}

// ProtocolVersion is the ACP version this client speaks.
const ProtocolVersion = 1

// update is one session/update: a union by sessionUpdate, read as one
// permissive struct.
type update struct {
	SessionUpdate string `json:"sessionUpdate"`
	// A chunk's {type, text}; a tool update's array of blocks.
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	Title      string          `json:"title"`
	Status     string          `json:"status"`
	RawInput   json.RawMessage `json:"rawInput"`
}

type permissionParams struct {
	ToolCall struct {
		Title    string          `json:"title"`
		Kind     string          `json:"kind"`
		RawInput json.RawMessage `json:"rawInput"`
	} `json:"toolCall"`
	Options []option `json:"options"`
}

// option is one answer the agent offers: allow_once, allow_always,
// reject_once or reject_always.
type option struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

// MCPServers turns Rein's name-keyed servers into the array session/new
// takes: each entry named by its key, and an http or sse entry given the
// headers member ACP's McpServer requires. An adapter refuses what its agent
// cannot take before this.
func MCPServers(in map[string]any) []any {
	out := make([]any, 0, len(in))
	for name, cfg := range in {
		m, ok := cfg.(map[string]any)
		if !ok {
			continue
		}
		entry := make(map[string]any, len(m)+1)
		for k, v := range m {
			entry[k] = v
		}
		entry["name"] = name
		if _, ok := entry["headers"]; !ok && (m["type"] == "http" || m["type"] == "sse") {
			entry["headers"] = []any{}
		}
		out = append(out, entry)
	}
	return out
}
