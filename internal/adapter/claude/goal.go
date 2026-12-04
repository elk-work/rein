package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// A live session's goal: Claude Code's own `/goal`, measured on 2.1.336
// under a build's argv (docs/2026-12-04-goal-spike.md).
//
// Every `/goal` command is a local command: no model call, an init line, one
// assistant line whose model is `<synthetic>`, and a `num_turns: 0` result,
// except `/goal <condition>`, whose `Goal set:` line is followed by the model
// working toward it in the same turn. Each check that is not met is a
// synthetic user line `Stop hook feedback:\n[<condition>]: <note>`; a met goal
// ends in one result. An interrupt leaves the goal set.
//
// So Rein writes `/goal <goal>` and swallows the echo; turns each feedback
// line for that condition into an [adapter.EventGoalCheck]; and after every
// result while a goal is set, writes a bare `/goal` and holds the turn's end
// until the reply says whether the goal is still set. None of its own
// commands' lines is relayed.

const (
	goalSetPrefix     = "Goal set: "
	goalNonePrefix    = "No goal set"
	goalActivePrefix  = "Goal active: "
	goalClearedPrefix = "Goal cleared: "
	goalFeedback      = "Stop hook feedback:\n["
	syntheticModel    = "<synthetic>"
)

// localReplyWithin is how long after Rein writes one of its own `/goal`
// commands a synthetic line is taken as that command's reply.
const localReplyWithin = 10 * time.Second

// probeWait bounds the wait for the probe's reply: past it, the held turn
// end goes out as open rather than wedge the build.
var probeWait = 10 * time.Second

type localKind int

const (
	localSet localKind = iota
	localProbe
	localClear
)

// localCmd is one of Rein's `/goal` commands, waiting for its reply.
type localCmd struct {
	kind localKind
	at   time.Time
}

// goalLine is a line to write once the running turn has ended.
type goalLine struct {
	kind localKind
	text string
}

// goalState is the session's goal, guarded by goalMu. Nothing is emitted or
// written while goalMu is held: the run loop may be calling SetGoal.
type goalState struct {
	// goal is the condition as the CLI echoed it, "" when none is set.
	goal string
	// pending are Rein's commands whose replies have not come yet, in order.
	pending []localCmd
	// swallow counts the local results still to come for replies already
	// taken.
	swallow int
	// queued are commands to write when the running turn ends.
	queued []goalLine
	// held is a turn end waiting for the probe's reply.
	held      *adapter.TurnEnd
	heldTimer *time.Timer
}

// SetGoal implements [adapter.GoalSetter].
func (s *Session) SetGoal(ctx context.Context, goal string) error {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return s.ClearGoal(ctx)
	}
	if !s.spec.Live {
		return fmt.Errorf("%w: only a live session takes a goal", adapter.ErrNotSupported)
	}
	s.goalMu.Lock()
	var lines []goalLine
	if s.gs.goal != "" {
		lines = append(lines, goalLine{localClear, "/goal clear"}) // never measured: one goal over another
	}
	lines = append(lines, goalLine{localSet, "/goal " + goal})
	stop := s.queueOrWrite(lines)
	s.goalMu.Unlock()
	return s.afterQueue(ctx, stop, lines)
}

// ClearGoal implements [adapter.GoalSetter].
func (s *Session) ClearGoal(ctx context.Context) error {
	s.goalMu.Lock()
	if s.gs.goal == "" && !s.setPending() {
		s.goalMu.Unlock()
		return nil
	}
	lines := []goalLine{{localClear, "/goal clear"}}
	stop := s.queueOrWrite(lines)
	s.goalMu.Unlock()
	return s.afterQueue(ctx, stop, lines)
}

func (s *Session) setPending() bool {
	for _, c := range s.gs.pending {
		if c.kind == localSet {
			return true
		}
	}
	for _, q := range s.gs.queued {
		if q.kind == localSet {
			return true
		}
	}
	return false
}

// queueOrWrite decides, under goalMu, whether lines wait for the running
// turn's end. It returns "stop" when the turn must be stopped first, "wait"
// when they wait for the probe, and "" when they go now.
func (s *Session) queueOrWrite(lines []goalLine) string {
	switch {
	case s.gs.held != nil:
		s.gs.queued = append(s.gs.queued, lines...)
		return "wait"
	case s.inTurn.Load():
		s.gs.queued = append(s.gs.queued, lines...)
		return "stop"
	}
	s.notePending(lines)
	return ""
}

func (s *Session) afterQueue(ctx context.Context, how string, lines []goalLine) error {
	switch how {
	case "stop":
		return s.StopTurn(ctx)
	case "wait":
		return nil
	}
	return s.writeGoalLines(lines)
}

// notePending records lines as written, under goalMu, before they are.
func (s *Session) notePending(lines []goalLine) {
	now := time.Now()
	for _, l := range lines {
		s.gs.pending = append(s.gs.pending, localCmd{l.kind, now})
	}
}

// writeGoalLines writes lines already noted pending. `/goal <x>` starts a
// model turn and arms its clocks; the others are local and start none.
func (s *Session) writeGoalLines(lines []goalLine) error {
	for _, l := range lines {
		var err error
		if l.kind == localSet {
			err = s.writeUserMessage(l.text)
		} else {
			err = s.writeLocal(l.text)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// writeLocal writes a user message without starting a turn.
func (s *Session) writeLocal(text string) error {
	blob, err := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": text}}},
	})
	if err != nil {
		return err
	}
	return s.writeLine(blob)
}

// goalStreamLine looks at a stream line before it is decoded, and reports
// whether it is Rein's own and is not to be decoded at all.
func (s *Session) goalStreamLine(raw []byte) bool {
	switch {
	case bytes.Contains(raw, []byte(`"`+syntheticModel+`"`)):
		return s.localReply(raw)
	case bytes.Contains(raw, []byte(`Stop hook feedback`)):
		return s.goalCheck(raw)
	case bytes.Contains(raw, []byte(`"type":"result"`)):
		s.goalMu.Lock()
		defer s.goalMu.Unlock()
		if s.gs.swallow > 0 && lineType(raw) == "result" {
			s.gs.swallow-- // the result of a command whose reply was taken
			return true
		}
	}
	return false
}

func lineType(raw []byte) string {
	var l struct{ Type string }
	_ = json.Unmarshal(raw, &l)
	return l.Type
}

// localReply takes a `<synthetic>` assistant line as the reply to Rein's
// oldest pending command, when there is one written in the last ten seconds.
func (s *Session) localReply(raw []byte) bool {
	var l struct {
		Type    string
		Message struct {
			Model   string
			Content []struct{ Type, Text string }
		}
	}
	if json.Unmarshal(raw, &l) != nil || l.Type != "assistant" || l.Message.Model != syntheticModel ||
		len(l.Message.Content) == 0 {
		return false
	}
	text := l.Message.Content[0].Text
	s.goalMu.Lock()
	for len(s.gs.pending) > 0 && time.Since(s.gs.pending[0].at) > localReplyWithin {
		s.gs.pending = s.gs.pending[1:]
	}
	if len(s.gs.pending) == 0 {
		s.goalMu.Unlock()
		return false
	}
	cmd := s.gs.pending[0]
	s.gs.pending = s.gs.pending[1:]
	switch cmd.kind {
	case localSet:
		if !strings.HasPrefix(text, goalSetPrefix) {
			// Refused (hooks restricted, an untrusted folder): the CLI's
			// own sentence goes to the builder, and its result ends the
			// turn with no goal.
			s.goalMu.Unlock()
			return false
		}
		s.gs.goal = strings.TrimPrefix(text, goalSetPrefix)
		s.goalMu.Unlock()
		return true
	case localClear:
		s.gs.goal = ""
		s.gs.swallow++
		s.goalMu.Unlock()
		return true
	}
	// The probe.
	s.gs.swallow++
	verdict := "open"
	if strings.HasPrefix(text, goalNonePrefix) {
		verdict = "met"
	}
	s.goalMu.Unlock()
	s.releaseHeld(verdict)
	return true
}

// goalCheck turns the goal's own feedback line into a goal check. Feedback
// for any other text (a repository's own Stop hook) is left alone.
func (s *Session) goalCheck(raw []byte) bool {
	var l struct {
		Type    string
		Message struct{ Content []struct{ Type, Text string } }
	}
	if json.Unmarshal(raw, &l) != nil || l.Type != "user" || len(l.Message.Content) == 0 {
		return false
	}
	s.goalMu.Lock()
	goal := s.gs.goal
	s.goalMu.Unlock()
	prefix := goalFeedback + goal + "]: "
	text := l.Message.Content[0].Text
	if goal == "" || !strings.HasPrefix(text, prefix) {
		return false
	}
	s.emit(adapter.Event{Kind: adapter.EventGoalCheck, GoalCheck: &adapter.GoalCheck{Note: strings.TrimPrefix(text, prefix)}})
	return true
}

// turnOver ends a live turn at its result: at once with no goal set, after
// the probe's reply with one. Commands queued behind the turn go out after.
func (s *Session) turnOver(res *adapter.Result) {
	te := s.turnEnd(res)
	s.goalMu.Lock()
	queued := s.gs.queued
	s.gs.queued = nil
	if len(queued) > 0 || s.gs.goal == "" {
		s.notePending(queued)
		s.inTurn.Store(false)
		s.goalMu.Unlock()
		s.emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: te, Text: te.Text})
		_ = s.writeGoalLines(queued)
		return
	}
	s.gs.held = te
	s.gs.heldTimer = time.AfterFunc(probeWait, func() { s.releaseHeld("open") })
	s.notePending([]goalLine{{localProbe, "/goal"}})
	s.goalMu.Unlock()
	_ = s.writeLocal("/goal")
}

// releaseHeld sends the held turn end with the probe's verdict, then
// whatever was queued behind it.
func (s *Session) releaseHeld(verdict string) {
	s.goalMu.Lock()
	te := s.gs.held
	if te == nil {
		s.goalMu.Unlock()
		return
	}
	s.gs.held = nil
	s.gs.heldTimer.Stop()
	te.Goal = verdict
	if verdict == "met" {
		s.gs.goal = ""
	}
	queued := s.gs.queued
	s.gs.queued = nil
	s.notePending(queued)
	s.inTurn.Store(false)
	s.goalMu.Unlock()
	s.emit(adapter.Event{Kind: adapter.EventTurnEnd, TurnEnd: te, Text: te.Text})
	_ = s.writeGoalLines(queued)
}
