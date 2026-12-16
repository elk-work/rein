package runner

import "github.com/elk-work/rein/internal/adapter"

// ContextFullShare is how full a build session's context may get before the
// session writes a handoff and the next turn starts a new session from it
// (fresh_session_on_full).
const ContextFullShare = 0.8

// handoffFile is where, inside the build's worktree, the session writes it.
const handoffFile = ".elk/handoff.md"

const handoffAsk = "Your context is nearly full, so this conversation will be replaced by a fresh one. " +
	"Write a handoff for it to `" + handoffFile + "` in this folder: the goal, what is done, what is next, " +
	"open questions, and the branch. Do not commit that file and do nothing else; stop once it is written."

const handoffSeed = "\n\nThis is a fresh session continuing this build: the earlier session's context filled, " +
	"and it left this handoff. Carry on from it, and take the message after it as the next thing asked; " +
	"if nothing is next, wait.\n\n"

// contextLine is what the build's chat shows when a session is replaced.
const contextLine = "Context was nearly full, so Elk started a fresh session from the handoff."

// freshDue decides, at a turn end, whether to ask for a handoff. armed is the
// loop guard: once a handoff is asked, nothing is due again until a reading
// shows the context back under the threshold. No reading is never due.
func freshDue(used, window *int64, armed bool) (due, nextArmed bool) {
	if used == nil || window == nil || *window <= 0 {
		return false, armed
	}
	if float64(*used) < ContextFullShare*float64(*window) {
		return false, true
	}
	return armed, false
}

// sessionContext is the session's context reading; only adapters that
// report one (Claude today) ever start fresh.
func sessionContext(s adapter.Session) (used, window *int64) {
	if t, ok := s.(adapter.Telemeter); ok {
		tel := t.Telemetry()
		return tel.ContextUsedTokens, tel.ContextWindowTokens
	}
	return nil, nil
}
