package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
)

// session is one `grok agent stdio` process: an [acp.Session] on Grok's
// Profile, plus what Grok reports as a session ends that the run loop reads.
//
// The turn *is* the `session/prompt` call: a request that does not return
// until the agent has finished, whose result carries the stop reason and,
// in `_meta`, the turn's token accounting.
type session struct {
	*acp.Session
	proc *process

	mu sync.Mutex
	// rateLimit is set when the session ended on a rate limit, and nil
	// otherwise: Grok says nothing about its window at any other time.
	rateLimit *adapter.RateLimit
	// stopFailures is every StopFailure report the session left behind, kept
	// so the integration test can prove the hook fires under ACP at all.
	stopFailures []stopFailure
}

// Telemetry implements [adapter.Telemeter]: the model, and whether the
// session ended on a rate limit. Nothing else: Grok reports no context fill
// and no window, and a guessed one would be worse than none.
func (s *session) Telemetry() adapter.SessionTelemetry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return adapter.SessionTelemetry{Model: s.Model(), RateLimit: s.rateLimit}
}

// profile is Grok's ACP for one session: its spawn, and the hooks where Grok
// departs from plain ACP.
func (a *Adapter) profile(s *session, spec adapter.RunSpec, mode permissionMode) acp.Profile {
	return acp.Profile{
		Kind: Kind,
		Start: func(ctx context.Context, spec adapter.RunSpec) (*acp.Process, error) {
			proc, err := a.spawn(ctx, specWithSandbox(spec, mode))
			if err != nil {
				return nil, fmt.Errorf("grok: starting `%s agent stdio`: %w", a.binary, err)
			}
			s.proc = proc
			return &acp.Process{Stdin: proc.stdin, Stdout: proc.stdout, Stderr: proc.stderrTail.String,
				Wait: proc.wait, Kill: proc.kill, ExitCode: proc.exitCode,
				// Only once the process is gone: it writes its session state
				// right up to exit, and session/load needs that.
				Cleanup: proc.home.remove}, nil
		},
		OnInitialize: func(raw json.RawMessage) error {
			var res initializeResponse
			_ = json.Unmarshal(raw, &res)
			// The plan-login check, before any session exists (planauth.go).
			if err := checkPlanAuthMethod(res.Meta.DefaultAuthMethodID); err != nil {
				return err
			}
			// Grok's own documentation says a built-in sandbox profile that
			// fails to apply warns and carries on unprotected. Reading and
			// continuing would turn read_only into read-write silently.
			if mode.sandboxProfile != "" {
				if line, bad := s.proc.stderrTail.sandboxFailed(); bad {
					return fmt.Errorf("grok: the %q sandbox did not apply, so %s cannot be enforced: %s",
						mode.sandboxProfile, spec.PermissionMode, line)
				}
			}
			return nil
		},
		SessionMeta: func(spec adapter.RunSpec) any {
			return &sessionNewMeta{YoloMode: mode.yolo, Rules: spec.SystemPrompt}
		},
		OnExtension:    onExtension,
		OnPromptResult: onPromptResult,
		OnFinish:       s.onFinish,
		Heartbeat:      a.heartbeat,
	}
}

// onExtension takes Grok's x.ai notifications, and the x.ai kinds it sends
// on session/update.
func onExtension(s *acp.Session, method string, params json.RawMessage) bool {
	switch method {
	case notifyXSessionNotification:
		s.OnNotification(notifySessionUpdate, params)
	case notifyXSessionsChanged:
		var n sessionsChangedNotification
		if json.Unmarshal(params, &n) != nil {
			return true
		}
		for _, u := range n.Upserted {
			if u.SessionID == s.ID() && u.Activity == "idle" {
				// The agent's own account of what it is doing: the honest
				// idle signal, not a spinner scraped from a terminal
				// (docs/adapters.md).
				s.Emit(adapter.Event{Kind: adapter.EventIdle, Text: "session idle", Raw: params})
			}
		}
	case notifyXPromptComplete:
		// The prompt's own reply is the turn's end; this is the same news
		// arriving early, and useful only as progress.
		s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: "prompt complete", Raw: params})
	case notifySessionUpdate:
		var n sessionUpdateNotification
		if json.Unmarshal(params, &n) != nil {
			return false
		}
		return onUpdate(s, n.Update, params)
	default:
		return false
	}
	return true
}

func onUpdate(s *acp.Session, u updatePayload, raw json.RawMessage) bool {
	switch u.SessionUpdate {
	case updResponseCompleted:
		// One model call finished. Flush what it said as text, and report its
		// tokens as an increment. A subagent's call (Grok's spawn_subagent
		// runs on a session of its own) flushes nothing: its words were never
		// gathered into this session's message, and flushing here would cut
		// the main agent's message in two (ark:rein#236). Its tokens are
		// still the run's spend.
		if s.OwnUpdate(raw) {
			s.Flush(raw)
		}
		if u.Usage != nil {
			// Grok's per-response input_tokens excludes the cached read,
			// where the turn total includes it. Adding it back makes the
			// increments sum to the turn total exactly, and matches how
			// every other adapter here reports input tokens.
			s.AddUsage(adapter.Usage{
				InputTokens:      u.Usage.InputTokens + u.Usage.CacheReadInputTokens,
				OutputTokens:     u.Usage.OutputTokens,
				CacheReadTokens:  u.Usage.CacheReadInputTokens,
				CacheWriteTokens: u.Usage.CacheCreationInputToken,
			}, raw)
		}
	case updTurnCompleted:
		s.Emit(adapter.Event{Kind: adapter.EventProgress,
			Text: "turn completed: " + orString(u.StopReason, "(no stop reason)"), Raw: raw})
	case updLastTurnSummary:
		if !s.OwnUpdate(raw) {
			s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: "subagent: " + u.Summary, Raw: raw})
			break
		}
		s.SetSummary(u.Summary)
		s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: u.Summary, Raw: raw})
	case updPendingInteract:
		// Grok announcing that a tool call is sitting at a permission gate.
		// On every probe so far the gate was resolved inside the agent,
		// without a session/request_permission ever reaching Rein, which is
		// why approvals is declared `partial`. See docs/adapter-grok.md.
		s.Emit(adapter.Event{Kind: adapter.EventProgress,
			Text: "waiting on a " + orString(u.Kind, "permission") + " gate inside the agent", Raw: raw})
	case updInteractResolved:
		s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: "gate resolved by the agent", Raw: raw})
	case updModelChanged:
		if u.ModelID != "" {
			s.SetModel(u.ModelID)
		}
		s.Emit(adapter.Event{Kind: adapter.EventProgress, Text: "model: " + u.ModelID, Raw: raw})
	default:
		return false
	}
	return true
}

// onPromptResult reads `_meta` on the session/prompt reply: the model, and
// the turn's total, which is authoritative where the increments are
// reconstructed from per-response payloads.
func onPromptResult(s *acp.Session, raw json.RawMessage) {
	var res sessionPromptResponse
	_ = json.Unmarshal(raw, &res)
	if res.Meta.ModelID != "" {
		s.SetModel(res.Meta.ModelID)
	}
	if u := res.Meta.Usage; u != nil {
		s.SetTurnUsage(adapter.Usage{
			InputTokens:      u.InputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CachedReadTokens,
			CacheWriteTokens: u.CacheCreationToks,
			Model:            s.Model(),
		})
	}
}

// onFinish decides whether the session ended on a rate limit (ratelimit.go),
// and says out loud a login the agent rotated.
//
// With Rein's StopFailure hook in the home, it first lets Grok finish its
// turn-end reporting: stdin is closed, which is how the agent is told the
// client is done, and the process gets [hookSettle] to exit. Grok flushes
// queued turn-end hooks at teardown, so waiting is what makes the report
// readable before the terminal event goes out, which is when the run loop
// reads it.
func (s *session) onFinish(as *acp.Session, ferr error) {
	var fails []stopFailure
	if h := s.proc.home; h != nil && h.stopFailureLog != "" {
		_ = s.proc.stdin.Close()
		exited := make(chan struct{})
		go func() { _ = s.proc.wait(); close(exited) }()
		select {
		case <-exited:
		case <-time.After(hookSettle):
		}
		fails = readStopFailures(h.stopFailureLog)
	}
	errText := ""
	if ferr != nil {
		errText = ferr.Error()
	}
	rl := rateLimitFrom(fails, errText, time.Now())
	s.mu.Lock()
	s.stopFailures = fails
	if rl != nil {
		s.rateLimit = rl
	}
	s.mu.Unlock()

	// A rotated login has to be said before the channel closes: the private
	// home will be left on disk holding a newer credential than the real
	// one, and nobody would think to look for it.
	if warning := s.proc.home.rotatedLogin(); warning != "" {
		as.Emit(adapter.Event{Kind: adapter.EventProgress, Text: warning})
	}
}

func orString(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
