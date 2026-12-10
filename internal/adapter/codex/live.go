package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// A live session (RunSpec.Live, an Elk V2 build) keeps `codex app-server`
// and its thread open across turns. Each turn is a turn/start on the same
// thread; its turn/completed is an EventTurnEnd, never the session's end.
// Send starts the next turn, or steers the running one. StopTurn is
// turn/interrupt, and the session waits for the next message. Interrupt
// ends the session.

// LiveSessions implements [adapter.LiveCapable].
//
// A live Codex build runs as a one-turn run in `full` does: Codex's
// danger-full-access sandbox and approvalPolicy `never`, so it never asks,
// not before an install, a push or a delete. On autonomy auto on a Mac it
// runs inside Rein's write sandbox, and does not start when that fails
// (spawnProcess). On autonomy ask, or off a Mac, nothing contains it.
func (a *Adapter) LiveSessions() bool { return true }

// startTurn starts a turn on the session's thread with the spec's model and
// effort, which is also how a build's model change reaches a resumed thread.
func (s *session) startTurn(ctx context.Context, text string) error {
	s.mu.Lock()
	threadID := s.threadID
	s.inTurn, s.turnID = true, ""
	s.mu.Unlock()
	s.emitMu.Lock()
	s.lastEmit = time.Now() // the idle guard measures the turn from here
	s.emitMu.Unlock()

	var res turnStartResponse
	err := s.conn.call(ctx, methodTurnStart, turnStartParams{
		ThreadID: threadID,
		Input:    textInput(text),
		Model:    s.spec.Model,
		Effort:   s.spec.Effort,
	}, &res)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.inTurn = false
		return err
	}
	if s.inTurn { // a very short turn can complete before its answer arrives
		s.turnID = res.Turn.ID
	}
	return nil
}

// The build loop that calls Send and StopTurn is also the one reading the
// session's events, and the app server's answer to a call arrives on the
// read loop, which waits while it hands an event over. So a live session
// never makes those calls on the caller's goroutine: they queue, in order,
// for one worker (work), and Send and StopTurn return at once. A turn that
// cannot start ends at once as failed, in Codex's words.

// sendLive queues a message: the next turn, or a steer of the running one.
func (s *session) sendLive(input string) error {
	return s.enqueue(func() {
		s.mu.Lock()
		threadID, turnID, inTurn := s.threadID, s.turnID, s.inTurn
		s.mu.Unlock()
		if inTurn {
			err := s.conn.call(context.Background(), methodTurnSteer, turnSteerParams{
				ThreadID: threadID, ExpectedTurnID: turnID, Input: textInput(input),
			}, nil)
			// A steer that lost a race with the turn's end, or landed on a
			// stopped turn, starts the next turn once that one has ended.
			if err == nil || !s.waitTurnEnd(2*time.Minute) {
				return
			}
		}
		if err := s.startTurn(context.Background(), input); err != nil {
			te := adapter.TurnEnd{Failed: true, Text: "Codex did not start the turn: " + err.Error()}
			s.emit(adapter.Event{Kind: adapter.EventTurnEnd, Text: te.Text, TurnEnd: &te})
		}
	})
}

// StopTurn implements [adapter.TurnStopper]: turn/interrupt, which ends the
// running turn as interrupted and leaves the thread and the process open.
// Queued behind any message sent before it, so it stops that message's turn.
func (s *session) StopTurn(ctx context.Context) error {
	return s.enqueue(func() {
		s.mu.Lock()
		if !s.inTurn || s.turnID == "" {
			s.mu.Unlock()
			return
		}
		s.stopping = true
		threadID, turnID := s.threadID, s.turnID
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.conn.call(ctx, methodTurnInterrupt, turnInterruptParams{ThreadID: threadID, TurnID: turnID}, nil)
	})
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

// waitTurnEnd waits up to d for the running turn to end.
// ponytail: polls every 50ms; a turn-end channel if this ever shows in a profile.
func (s *session) waitTurnEnd(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		s.mu.Lock()
		inTurn := s.inTurn
		s.mu.Unlock()
		if !inTurn {
			return true
		}
		if time.Now().After(deadline) {
			return false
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
	// would take the next message as its answer.
	s.inTurn, s.stopping, s.turnID = false, false, ""
	s.finalText, s.lastText = "", ""
	s.questions, s.pending = nil, map[string]pendingApproval{}
	interrupted := s.interrupted
	s.mu.Unlock()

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
		s.mu.Unlock()
		s.emitMu.Lock()
		quiet := time.Since(s.lastEmit) > idle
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
