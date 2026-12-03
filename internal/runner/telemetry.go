package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/runlog"
	"github.com/elk-work/rein/internal/secretenv"
)

// Fleet telemetry: what this machine looks like, and what the session on each
// queue is doing, shipped to Elk on the beat.
//
// # Where it rides, and why that was the only workable answer
//
// Elk carries the reading on `heartbeat_executor`, as two optional objects
// stored verbatim. So "ride the existing heartbeat" and "make a separate call"
// are the same HTTP request either way; the real question is WHICH CLOCK fires
// it, and the loop as it stood answered that for us:
//
// **A queue's own heartbeat stops while a session is running.** [queueRunner.serve]
// is one goroutine per queue that beats, then calls claimAndDrive — which
// blocks until the run is submitted. The review wait continues beside the loop
// (review_detach.go), so the beat resumes while Elk reviews; a long session
// still goes quiet for its whole length. A thirty-seven-minute
// run is thirty-seven minutes with no beat, and Elk's online window is fifteen.
// So the queue that has the most interesting session reading in the fleet is
// exactly the queue that cannot send one, and — separately, and worse — has
// been showing as offline in `list_executors` the whole time it was working.
//
// Hence both halves of the answer:
//
//   - **Every beat carries the reading**, from whichever clock sent it. It
//     costs nothing: the call is happening anyway and the reply is still the
//     poll loop's queue-depth signal.
//   - **One goroutine, [Runner.telemetryTick], is a second clock that beats a
//     queue that has gone quiet.** It is a backstop, not a duplicate: a queue
//     whose serve loop beat within the interval is left alone, so an idle
//     machine sends exactly the beats it always did, and a busy one gets a beat
//     a minute from the tick instead of nothing for half an hour.
//
// Beating more often would also poll more often, and shorter claim latency is a
// feature — but that is a claiming decision and it belongs to
// [Options.PollInterval]. Wiring it to the telemetry cadence would mean nobody
// could make the fleet view fresher without also making the runner greedier.
// The two clocks stay separate, which is the same reasoning the package doc
// gives for `report_progress` and `heartbeat_executor` being separate already.
//
// # What is measured, and when
//
// The machine is sampled ONCE per interval and cached, not once per beat per
// queue. On macOS the free-memory half is a `/usr/bin/vm_stat` subprocess (see
// headroom_darwin.go for why), and a machine serving three queues at two beats
// a minute each would otherwise fork it a dozen times a minute to answer the
// same question. The sample refreshes on demand when it is older than the
// interval, so the first beat after startup is not a hole.
//
// # The rule the whole thing rests on
//
// **Omit what could not be measured; never send zero for it.** Elk renders
// "could not measure" and "zero" differently and they mean opposite things —
// a Windows box has no load average, while a load average of 0.0 is a machine
// doing nothing at all. Every measurement below therefore travels as a pointer
// or behind a known-flag, and internal/elk/telemetry.go holds the wire types
// that make that survive the encoding.

const (
	// DefaultTelemetryInterval is how often the machine is measured, and how
	// long a queue may go without a beat before the tick sends one for it.
	//
	// Sixty seconds against a fifteen-minute online window is fourteen
	// consecutive failures before Elk calls the queue offline, and a fleet
	// view that is at most a minute stale — which is the granularity at which
	// "is that box wedged" is a question anyone asks.
	DefaultTelemetryInterval = 60 * time.Second

	// MinTelemetryInterval is the floor a config may ask for. A reading is a
	// round trip to Elk per queue; there is no view that gets better below
	// this, and there is a fleet that gets noisier.
	MinTelemetryInterval = 10 * time.Second
)

// SessionState is what a queue is doing, as the fleet reading reports it. The
// vocabulary is Elk's.
type SessionState string

const (
	// StateIdle — no run. The queue is polling and there is nothing to claim.
	StateIdle SessionState = "idle"

	// StateRunning — this queue holds a run and is working it. It covers the
	// gap after a submit while Elk's review pass is thinking, which is a
	// window with no agent process but very much not an idle queue.
	StateRunning SessionState = "running"

	// StateAttached — a person has taken the session over through
	// `rein attach`. The watchdog is held for as long as they are there.
	StateAttached SessionState = "attached"

	// StateAsked — the agent asked a question and has done nothing since.
	StateAsked SessionState = "asked"

	// StateApproval — a permission request is in front of an attached person
	// and has not been answered. It outranks `attached` because it is the more
	// specific and the more actionable of the two.
	StateApproval SessionState = "approval"

	// StateFaulted — no run, and the last one ended `stuck`. An idle queue and
	// an idle-because-its-runs-keep-failing queue look identical otherwise,
	// and they are the two most different things on a fleet page.
	StateFaulted SessionState = "faulted"
)

// RunnerName is what Rein calls itself in a host reading.
const RunnerName = "rein"

// ---------------------------------------------------------------- the machine

// machineCache holds the most recent sample and when it was taken. One sample
// serves every queue's beat until it ages out.
type machineCache struct {
	mu sync.Mutex
	at time.Time
	m  Machine
	ok bool
}

// machine returns a sample no older than maxAge, taking a fresh one if needed.
func (r *Runner) machine(maxAge time.Duration) Machine {
	r.machines.mu.Lock()
	defer r.machines.mu.Unlock()
	if r.machines.ok && time.Since(r.machines.at) < maxAge {
		return r.machines.m
	}
	r.machines.m = r.opts.Machine(r.gate.workDir)
	r.machines.at = time.Now()
	r.machines.ok = true
	return r.machines.m
}

// hostReading is the `host` half: what the machine is and how it is doing,
// plus Rein's own account of how much of it is in use.
//
// Every field that could fail to measure is set only when it did. GOOS, GOARCH
// and the CPU count are always present because the runtime answers them, which
// is what stops a reading from an unsupported platform being an empty object —
// and Elk discards an empty object as no reading at all.
func (r *Runner) hostReading() *elk.HostReading {
	m := r.machine(r.telemetryInterval())

	h := &elk.HostReading{
		OSKind:   m.OSKind,
		Arch:     m.Arch,
		CPUCount: m.CPUCount,
	}
	h.MachineName, _ = os.Hostname()
	if m.OSKnown {
		h.OS = m.OS
	}
	if m.CPUModelKnown {
		h.CPUModel = m.CPUModel
	}
	if m.Load1Known {
		load := m.Load1
		h.Load1 = &load
	}
	if m.TotalRAMKnown {
		total := m.TotalRAM
		h.MemTotalBytes = &total
	}
	if m.Headroom.RAMKnown {
		free := m.Headroom.FreeRAM
		h.MemFreeBytes = &free
	}
	if m.TotalDiskKnown {
		total := m.TotalDisk
		h.DiskTotalBytes = &total
	}
	if m.Headroom.DiskKnown {
		free := m.Headroom.FreeDisk
		h.DiskFreeBytes = &free
	}

	// The runner's own half. slots_total is what the machine can afford right
	// now, not the configured ceiling — the two differ on any laptop with a
	// simulator open, and the difference IS the interesting number.
	// Through the gate's hysteresis, so the fleet reading and the gate agree
	// rather than the reading flapping where the gate holds (ark:rein#33).
	total, used, limited := r.gate.capacity(m.Headroom)
	h.Runner = &elk.RunnerReading{
		Name:           RunnerName,
		Version:        r.opts.Version,
		SlotsTotal:     total,
		SlotsUsed:      used,
		SlotsLimitedBy: limited,
	}
	return h
}

// ---------------------------------------------------------------- the session

// queueTelemetry is a queue's own state, as opposed to its session's. It is
// guarded because the telemetry tick reads it from a goroutine that is not the
// one driving the run.
//
// The run id lives here rather than being taken from the session registry
// because the two disagree in a way that matters: between a submit and Elk's
// review verdict there is no agent process, and a queue whose state came from
// the registry would report itself idle while it was in fact holding a run and
// waiting on the server.
type queueTelemetry struct {
	runID   string
	started time.Time

	// tokens is what THIS RUN has spent, across every turn, review round and
	// stall-restart it took.
	tokens tokens

	// asked records that the agent put a question to a person and has done
	// nothing since. Any other event clears it.
	asked bool

	// faulted records that the last run on this queue ended `stuck`. It
	// survives into the idle period after it, which is the only time it is
	// reported.
	faulted bool

	// lastBeat is when this queue last told Elk it was alive, from either
	// clock. It is what makes the tick a backstop rather than a duplicate.
	lastBeat time.Time

	// waitingOn is why work Elk counts on this queue is not being started,
	// and waitingSince when that began — see [elk.SessionReading.WaitingOn].
	// Reported idle or running: a run reopened for revisions can be the one
	// waiting for a slot.
	waitingOn    string
	waitingSince time.Time
	// waitingFrom is the run whose review fork put waitingOn on a parallel
	// queue's reading, or "" when the queue's own loop did.
	waitingFrom string

	// model is the last model a live session on this queue reported. It is
	// what an idle queue says it runs on when its config names none (the
	// CLI's default), so Elk's agent card can name a model between runs.
	model string

	// programVersion is what the AI program last said its version is, and
	// programVersionAt when that was asked: see [queueRunner.recheckProgramVersion].
	programVersion   string
	programVersionAt time.Time

	// effort is the resolved effort passed to the most recent run, retained
	// between runs. Empty means the CLI chose its own unknown default.
	effort string
}

// tokens is a cumulative spend. Four plain counters: this is a running total
// that is only reported when something has been spent, so a zero here is
// genuinely zero rather than unmeasured.
type tokens struct {
	in, out, cacheRead, cacheWrite int64
}

func (t tokens) empty() bool {
	return t.in == 0 && t.out == 0 && t.cacheRead == 0 && t.cacheWrite == 0
}

func (t *tokens) add(u adapter.Usage) {
	t.in += u.InputTokens
	t.out += u.OutputTokens
	t.cacheRead += u.CacheReadTokens
	t.cacheWrite += u.CacheWriteTokens
}

// startRun marks the beginning of a run: a fresh spend, no question
// outstanding, and no fault carried over from the last one.
func (qr *queueRunner) startRun(runID string) {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	qr.tel.runID = runID
	qr.tel.started = time.Now()
	qr.tel.tokens = tokens{}
	qr.tel.effort = ""
	qr.tel.asked = false
	qr.tel.faulted = false
}

// endRun marks the end of one, remembering whether it ended badly. Only
// `stuck` counts: a cancellation is a person's decision and a shutdown is not
// the machine's fault, and neither should make a queue look broken.
func (qr *queueRunner) endRun(status runlog.Status) {
	qr.telMu.Lock()
	qr.tel.runID = ""
	qr.tel.started = time.Time{}
	qr.tel.faulted = status == runlog.StatusStuck
	qr.telMu.Unlock()
	switch {
	case qr.reviewParent != nil:
		qr.reviewParent.endRunIfCurrent(qr.handedRunID, status)
	case qr.owner != nil:
		// A run driven beside the loop (parallel.go). The queue's reading
		// follows the runs still being driven; how this one ended is what
		// it says once none are.
		qr.owner.telMu.Lock()
		qr.owner.tel.faulted = status == runlog.StatusStuck
		qr.owner.telMu.Unlock()
	}
}

// endRunIfCurrent closes the fleet's view of runID when it is still the run
// this queue is showing. A review continuation finishes on a fork; if the
// queue has since claimed another run, that run's reading is left alone.
func (qr *queueRunner) endRunIfCurrent(runID string, status runlog.Status) {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	if qr.tel.runID != runID {
		if qr.parallel > 1 {
			// A parallel queue's own reading never holds a run (the forks
			// do), so how the last one ended is recorded regardless.
			qr.tel.faulted = status == runlog.StatusStuck
		}
		return
	}
	qr.tel.runID = ""
	qr.tel.started = time.Time{}
	qr.tel.faulted = status == runlog.StatusStuck
}

// noteUsage folds one usage increment into the run's total.
func (qr *queueRunner) noteUsage(u adapter.Usage) {
	qr.telMu.Lock()
	qr.tel.tokens.add(u)
	qr.telMu.Unlock()
	if qr.reviewParent != nil {
		qr.reviewParent.noteUsageIf(qr.handedRunID, u)
	}
}

// noteUsageIf adds u when runID is still the run this queue is showing.
func (qr *queueRunner) noteUsageIf(runID string, u adapter.Usage) {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	if qr.tel.runID != runID {
		return
	}
	qr.tel.tokens.add(u)
}

// noteEvent tracks whether the agent is waiting on an answer: a question sets
// it, and the next thing the agent does clears it.
//
// EventIdle is the exception, because idleness after a question is the agent
// STILL waiting — the very state this is trying to report — and treating it as
// activity would clear the flag at exactly the wrong moment.
func (qr *queueRunner) noteEvent(kind adapter.EventKind) {
	if kind == adapter.EventIdle {
		return
	}
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	qr.tel.asked = kind == adapter.EventQuestion
}

// setWaiting records why work Elk counts on this queue is not being started,
// or clears it with "". It reports whether the reason changed in substance —
// compared with its numbers blanked, the way heartbeat replies are, so that a
// wait whose sentence only counts up the minutes is still the same wait.
func (qr *queueRunner) setWaiting(reason string) (changed bool) {
	changed = qr.storeWaiting(reason)
	switch p := qr.reviewParent; {
	case p == nil:
	case p.parallel > 1:
		p.forwardWaiting(qr.handedRunID, reason)
	case p.showing(qr.handedRunID):
		p.storeWaiting(reason)
	}
	return changed
}

// forwardWaiting is a review fork's wait reaching a parallel queue's beat. The
// queue's own reason (its parallel limit, a sign-in it needs) is the loop's to
// set and clear, so a fork's reason only fills a silence, and a fork clears
// only what a fork put there.
func (qr *queueRunner) forwardWaiting(runID, reason string) {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	switch {
	case reason != "" && (qr.tel.waitingOn == "" || qr.tel.waitingFrom != ""):
		if qr.tel.waitingOn == "" {
			qr.tel.waitingSince = time.Now()
		}
		qr.tel.waitingOn, qr.tel.waitingFrom = reason, runID
	case reason == "" && qr.tel.waitingFrom == runID:
		qr.tel.waitingOn, qr.tel.waitingFrom, qr.tel.waitingSince = "", "", time.Time{}
	}
}

// showing reports whether the fleet reading is this run, or idle. A review
// fork forwards its wait onto the parent only then: once the queue has claimed
// another run, that run is what the beat is about.
func (qr *queueRunner) showing(runID string) bool {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	return qr.tel.runID == "" || qr.tel.runID == runID
}

func (qr *queueRunner) storeWaiting(reason string) (changed bool) {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	changed = digitsRE.ReplaceAllString(reason, "#") != digitsRE.ReplaceAllString(qr.tel.waitingOn, "#")
	switch {
	case reason == "":
		qr.tel.waitingSince = time.Time{}
	case qr.tel.waitingOn == "":
		qr.tel.waitingSince = time.Now()
	}
	qr.tel.waitingOn = reason
	qr.tel.waitingFrom = ""
	return changed
}

// waiting is the current reason, if any.
func (qr *queueRunner) waiting() string {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	return qr.tel.waitingOn
}

// noteBeat records that this queue has just told Elk it is alive.
func (qr *queueRunner) noteBeat() {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	qr.tel.lastBeat = time.Now()
}

// beatDue reports whether this queue has gone longer than d without a beat —
// which, given the serve loop beats every poll, means its serve loop is inside
// a run and cannot.
func (qr *queueRunner) beatDue(d time.Duration) bool {
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	return time.Since(qr.tel.lastBeat) >= d
}

// sessionReading is the `session` half: what this queue is doing.
//
// It is never nil and always carries a state, because "there is no session" is
// itself the answer a fleet page needs — a queue that reported nothing would be
// indistinguishable from a queue whose runner is not running.
//
// Everything it returns passes through the queue's own redactor and, when it
// describes a run another runner drives (a parallel fork, a run back from
// Elk's review), through that run's redactor too: each run's secrets are its
// own, and the queue's redactor does not know them.
func (qr *queueRunner) sessionReading() (reading *elk.SessionReading) {
	reds := []*secretenv.Redactor{qr.redact.Load()}
	defer func() { reading = redactReading(reading, reds) }()
	qr.telMu.Lock()
	tel := qr.tel
	qr.telMu.Unlock()

	// A queue driving runs beside its loop keeps each run's reading on the
	// fork that drives it (parallel.go). Elk's reading is one session a
	// queue, so it describes the run the queue has had longest; how many
	// runs the machine is driving is the host half's slots_used.
	beside := qr.oldestDriving()
	if beside != nil {
		beside.telMu.Lock()
		run := beside.tel
		beside.telMu.Unlock()
		reds = append(reds, beside.redact.Load())
		tel.runID, tel.started, tel.tokens, tel.asked = run.runID, run.started, run.tokens, run.asked
	} else if qr.parallel > 1 {
		// Nothing in its first session, but a run Elk's review sent back may
		// have an agent at work on its revisions: that is the queue running.
		// A run only parked with the review is not (Elk #1690).
		if l := qr.r.sessions.byQueue(qr.r.opts.Config.QueueLabel(qr.q)); l != nil {
			if fork := qr.reviewFork(l.runID); fork != nil {
				beside = fork
				reds = append(reds, fork.redact.Load())
				fork.telMu.Lock()
				run := fork.tel
				fork.telMu.Unlock()
				tel.runID, tel.started, tel.tokens, tel.asked = l.runID, run.started, run.tokens, run.asked
			}
		}
	}

	if tel.runID == "" {
		state := StateIdle
		if tel.faulted {
			state = StateFaulted
		}
		s := &elk.SessionReading{State: string(state), Land: qr.q.LandOrDefault(), Permission: qr.q.PermissionModeOrDefault(), Effort: tel.effort, ProgramVersion: tel.programVersion}
		putWaiting(s, tel)
		qr.r.putRefusal(s)
		// No session, but the subscription is still there: the last reading,
		// carried forward, and whether the queue is holding (ark:rein#40).
		qr.fillHeadroom(s, nil)
		qr.putModel(s, tel)
		qr.putModels(s)
		return s
	}

	s := &elk.SessionReading{
		State:          string(StateRunning),
		RunID:          tel.runID,
		Effort:         tel.effort,
		ProgramVersion: tel.programVersion,
		StartedAt:      elk.RFC3339(tel.started),
		Land:           qr.q.LandOrDefault(),
		Permission:     qr.q.PermissionModeOrDefault(),
	}
	if !tel.tokens.empty() {
		s.Tokens = &elk.TokenReading{
			In:         tel.tokens.in,
			Out:        tel.tokens.out,
			CacheRead:  tel.tokens.cacheRead,
			CacheWrite: tel.tokens.cacheWrite,
		}
	}
	if tel.asked {
		s.State = string(StateAsked)
	}
	putWaiting(s, tel)
	qr.r.putRefusal(s)

	// The live session, if there is one. There is not, between a submit and
	// Elk's review verdict — the run is still this queue's, so the state above
	// stands, and there is simply nothing more to say about it.
	live := qr.r.sessions.byQueue(qr.r.opts.Config.QueueLabel(qr.q))
	if beside != nil {
		// The session of the run being described, not the queue's newest.
		live = qr.r.sessions.forRun(tel.runID)
	}
	if live == nil {
		qr.fillHeadroom(s, nil)
		qr.putModel(s, tel)
		qr.putModels(s)
		return s
	}
	reds = append(reds, live.redact)
	if state, ok := live.state(); ok {
		s.State = string(state)
	}
	fillSessionTelemetry(s, live.sess)
	qr.fillHeadroom(s, live.sess)
	if s.Model != "" {
		// The cached name outlives the session and its redactor, and is
		// reported on idle beats after both are gone: redact it before
		// keeping it, with the redactors that know this run's secrets.
		s.Model = redactString(s.Model, reds)
		qr.telMu.Lock()
		qr.tel.model = s.Model
		qr.telMu.Unlock()
	}
	qr.putModel(s, tel)
	qr.putModels(s)
	return s
}

// putModel names the model when no live session did: the one the next run
// will use (Elk's, else config.toml's — modelchoice.go), else the last a
// session reported. Left out only when Rein has never known it (a CLI
// default, before the first run).
func (qr *queueRunner) putModel(s *elk.SessionReading, tel queueTelemetry) {
	if s.Model != "" {
		return
	}
	if m := qr.modelChoice().Model; m != "" {
		s.Model = m
		return
	}
	s.Model = tel.model
}

// putModels adds the models the queue's program reported, when it reports any.
func (qr *queueRunner) putModels(s *elk.SessionReading) {
	if a, ok := adapter.Lookup(qr.q.AgentKind); ok {
		if l, ok := a.(adapter.ModelLister); ok {
			if m := l.Models(); len(m) > 0 {
				s.Models = &m
			}
		}
	}
}

// putWaiting adds why the queue's work is held up, when something is.
//
// The state stays what it was — idle, or running for a run waiting to work its
// revisions — rather than becoming a new word: the apps render Elk's state
// vocabulary and nothing else, and a state they do not know reads as "No
// reading", which is the opposite of what this is for.
func putWaiting(s *elk.SessionReading, tel queueTelemetry) {
	if tel.waitingOn == "" {
		return
	}
	s.WaitingOn = tel.waitingOn
	s.WaitingSince = elk.RFC3339(tel.waitingSince)
}

// fillHeadroom adds the subscription half of the reading: the window as the
// newest source knows it, and `exhausted_until` while the queue is holding.
//
// A live session's own reading is folded into the queue's state first, so a
// window that runs out mid-run is on the next beat rather than the first one
// after the run ends. Where the session has said nothing about its window —
// Codex before its first update, Grok always — the carried reading stands in,
// marked with its own `sampled_at`, so a reader can see how old it is.
func (qr *queueRunner) fillHeadroom(s *elk.SessionReading, sess adapter.Session) {
	if sess != nil {
		qr.absorbSession(sess)
	}
	until, reason, held := qr.holding()
	if held {
		s.ExhaustedUntil = elk.RFC3339(until)
		s.ExhaustedReason = reason
	}
	if s.RateLimit == nil && len(s.Limits) == 0 {
		if rl := qr.carriedReading(time.Now()); rl != nil {
			putRateLimit(s, rl)
		}
	}
	if s.RateLimit != nil {
		s.RateLimit.Exhausted = &held
	}
}

// state is what a person has done to this session, if anything. It reports
// false when nobody has, leaving the queue's own state to stand.
func (l *liveSession) state() (SessionState, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.pendingID != "":
		return StateApproval, true
	case l.attached:
		return StateAttached, true
	}
	return "", false
}

// fillSessionTelemetry copies whatever the adapter can say about its own
// session into the reading.
//
// [adapter.Telemeter] is optional, and what each adapter answers differs:
// Claude says nearly everything, Codex its model and subscription window, Grok
// its model and whether the turn ended on a rate limit. A field an adapter
// does not answer is left out, which is honest — the alternative is a fleet
// page showing every Codex run at 0% context.
func fillSessionTelemetry(s *elk.SessionReading, sess adapter.Session) {
	t, ok := sess.(adapter.Telemeter)
	if !ok {
		return
	}
	tel := t.Telemetry()
	s.Model = tel.Model
	s.ContextUsedTokens = tel.ContextUsedTokens
	s.ContextWindowTokens = tel.ContextWindowTokens

	if rl := tel.RateLimit; rl != nil {
		putRateLimit(s, rl)
	}

	// The empty list is a real answer and is reported as one. A Rein-driven
	// Claude run has no MCP servers by construction — every session is started
	// with --strict-mcp-config and an explicit empty set, after ark:rein#21 —
	// so `[]` here is the truth, and an omitted key would wrongly say the
	// question was never put.
	if tel.MCPServers != nil {
		servers := make([]elk.MCPServerReading, 0, len(*tel.MCPServers))
		for _, m := range *tel.MCPServers {
			servers = append(servers, elk.MCPServerReading{Name: m.Name, Status: m.Status})
		}
		s.MCPServers = &servers
	}
}

// putRateLimit writes a subscription reading into the session half: the
// scalars under `rate_limit`, the windows under `limits`.
func putRateLimit(s *elk.SessionReading, rl *adapter.RateLimit) {
	s.RateLimit = &elk.RateLimitState{
		Status:          rl.Status,
		Type:            rl.Type,
		ResetsAt:        elk.RFC3339(rl.ResetsAt),
		UsingOverage:    rl.UsingOverage,
		OverageStatus:   rl.OverageStatus,
		OverageResetsAt: elk.RFC3339(rl.OverageResetsAt),
		Source:          rl.Source,
		SampledAt:       elk.RFC3339(rl.SampledAt),
	}
	if len(rl.Windows) > 0 {
		s.Limits = make(map[string]elk.RateLimitWindow, len(rl.Windows))
		for name, w := range rl.Windows {
			s.Limits[name] = elk.RateLimitWindow{
				Utilization:   w.Utilization,
				ResetsAt:      elk.RFC3339(w.ResetsAt),
				WindowMinutes: w.Minutes,
			}
		}
	}
}

// telemetry is the pair of readings for one queue's beat.
func (qr *queueRunner) telemetry() elk.Telemetry {
	host := qr.r.hostReading()
	qr.telMu.Lock()
	host.PreflightState = qr.preflightState
	qr.telMu.Unlock()
	return elk.Telemetry{Host: host, Session: qr.sessionReading()}
}

// ---------------------------------------------------------------- the tick

func (r *Runner) telemetryInterval() time.Duration {
	d := r.opts.TelemetryInterval
	if d <= 0 {
		d = DefaultTelemetryInterval
	}
	if d < MinTelemetryInterval {
		d = MinTelemetryInterval
	}
	return d
}

// telemetryTick is the daemon's one periodic loop: keep the machine sample
// warm, and beat for any queue whose own loop has gone quiet.
//
// It exits with ctx, which is cancelled when [Runner.Run] returns — so
// `--once` does not leave a goroutine beating for a runner that has finished.
func (r *Runner) telemetryTick(ctx context.Context) {
	d := r.telemetryInterval()
	t := time.NewTicker(d)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.telemetryPass(ctx, d)
	}
}

// telemetryPass is one turn of the tick: take a fresh sample, then beat for
// every queue that has not beaten inside d.
//
// Separated from the ticker so the policy — which queues get a beat, and that
// the sample is taken exactly once for all of them — is testable without a
// test that has to wait out a real interval.
func (r *Runner) telemetryPass(ctx context.Context, d time.Duration) {
	// Refresh first, so this pass's beats and any beat a serve loop sends
	// before the next pass all describe the same instant.
	r.machine(0)
	for _, qr := range r.qrs {
		if ctx.Err() != nil {
			return
		}
		if !qr.beatDue(d) {
			// Its own loop is beating; a second call would say the same thing
			// twice a minute for nothing.
			continue
		}
		qr.heartbeat(ctx)
	}
}

// Setup state is the last check, not a claim that an unchecked queue is ready.
// Never ship error text: vendor failures may contain credentials or URLs.
func (qr *queueRunner) setPreflightState(state string) {
	// The queue's, whichever fork's run found it out: the beat and the serve
	// loop read the queue's own runner.
	fork := qr.owner != nil
	qr = qr.root()
	qr.telMu.Lock()
	defer qr.telMu.Unlock()
	if fork && state == "ready" && qr.loginBlocked {
		// Another run on this queue has just been told to sign in again.
		// This run's preflight, which passed before that, does not undo it:
		// the queue's own setup check is what clears the block.
		return
	}
	qr.preflightState = state
	if state == "ready" {
		qr.loginBlocked = false
	}
}

// The states [agentSetupFailure] reports: the agent's own setup failed, as
// opposed to one run asking for something this machine lacks.
const (
	setupMissing  = "Missing agent capability"
	setupLogin    = "Agent authentication required"
	setupNotReady = "The agent is not ready on this machine"
)

func agentSetupFailure(err error) string {
	if errors.Is(err, exec.ErrNotFound) {
		return setupMissing
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "login") || strings.Contains(text, "auth") || errors.Is(err, adapter.ErrNotPlanAuth) ||
		errors.Is(err, adapter.ErrNoProviderKey) || errors.Is(err, adapter.ErrLoginRequired) {
		return setupLogin
	}
	return setupNotReady
}

// DefaultSetupRecheckInterval is how often a queue whose agent setup failed
// checks it again, on a heartbeat. The heartbeat is the poll, every thirty
// seconds; checking on every one would start the agent's login check — for
// Grok two `grok models`, each a call to xAI — some 5,700 times a day on a
// machine whose login really is gone.
const DefaultSetupRecheckInterval = 5 * time.Minute

func (qr *queueRunner) setupRecheckInterval() time.Duration {
	if d := qr.r.opts.SetupRecheckInterval; d > 0 {
		return d
	}
	return DefaultSetupRecheckInterval
}

// recheckSetup runs the setup check again for a queue whose agent setup
// failed, so that a login that has come back — refreshed by the vendor's own
// CLI, or signed in again by a person — clears the fault on its own
// (ark:rein#94). Until then the state changed only on a claim, so a queue
// reporting "Agent authentication required" stayed that way, and Elk kept
// asking somebody to sign in, until a run was requeued onto it.
//
// Only a queue in one of [agentSetupFailure]'s states looks again, so a
// healthy machine never starts its agent's login check on a heartbeat. Every
// other state stays as it is today: "ready", the states one run's
// requirements set, hosted mode, and an adapter whose claim-time check is
// [adapter.RunPreparer.Prepare] rather than Preflight — the check adapter's
// Prepare asks Docker, which its Preflight does not, so a passing Preflight
// would say ready while Docker is still down.
//
// It is throttled by [DefaultSetupRecheckInterval] from the last time this
// queue ran its own check. A failure found at a claim does not stamp that
// time, and neither does a beat that finds the queue healthy, so the first
// beat after a run goes stuck looks again at once unless this queue already
// looked inside the interval: that is the case that matters, because the
// failed check has usually just refreshed the login itself.
func (qr *queueRunner) recheckSetup(ctx context.Context) {
	qr.recheckProgramVersion(ctx)
	if qr.r.opts.Hosted {
		return
	}
	qr.telMu.Lock()
	state := qr.preflightState
	failed := state == setupMissing || state == setupLogin || state == setupNotReady
	due := failed && time.Since(qr.setupCheckedAt) >= qr.setupRecheckInterval()
	if due {
		// Claimed under the lock, so the tick and the loop beating at once
		// run one check, not two. Only a check that runs stamps the time: a
		// healthy beat must not push back the first look after a failure.
		qr.setupCheckedAt = time.Now()
	}
	qr.telMu.Unlock()
	if !due {
		return
	}
	if a, ok := adapter.Lookup(qr.q.AgentKind); ok {
		if _, prepares := a.(adapter.RunPreparer); prepares {
			return
		}
	}
	qr.checkAgentSetup(ctx)
	qr.telMu.Lock()
	now := qr.preflightState
	qr.telMu.Unlock()
	if now != state {
		qr.logf("agent setup: %s (was: %s)", now, state)
	}
}

// programVersionEvery is how often a queue asks its AI program for its version.
// Programs update themselves, so once at start-up would go stale, and the answer
// never changes fast enough to matter by the minute.
const programVersionEvery = time.Hour

// recheckProgramVersion refreshes the version on the queue's reading. Bounded,
// and a failure only means no version on the reading: it can't touch a run.
func (qr *queueRunner) recheckProgramVersion(ctx context.Context) {
	qr.telMu.Lock()
	due := time.Since(qr.tel.programVersionAt) >= programVersionEvery
	if due {
		qr.tel.programVersionAt = time.Now()
	}
	qr.telMu.Unlock()
	if !due {
		return
	}
	a, ok := adapter.Lookup(qr.q.AgentKind)
	if !ok {
		return
	}
	v, ok := a.(adapter.ProgramVersioner)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	version := v.ProgramVersion(ctx)
	qr.telMu.Lock()
	qr.tel.programVersion = version
	qr.telMu.Unlock()
}

func (qr *queueRunner) checkAgentSetup(ctx context.Context) {
	qr.telMu.Lock()
	qr.setupCheckedAt = time.Now()
	qr.telMu.Unlock()
	a, ok := adapter.Lookup(qr.q.AgentKind)
	if !ok {
		qr.setPreflightState("No adapter for this queue")
		return
	}
	if !a.Manifest().SupportsHost() {
		qr.setPreflightState("Missing agent capability for this host")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := qr.preflightAgent(ctx, a); err != nil {
		qr.setPreflightState(agentSetupFailure(err))
		return
	}
	qr.setPreflightState("ready")
}

// Key queues check the binary without requiring a subscription login. The
// mapped key is resolved afresh at claim time, before starting any work.
func (qr *queueRunner) preflightAgent(ctx context.Context, a adapter.Adapter) error {
	if qr.q.Auth == "api_key" {
		if p, ok := a.(interface{ PreflightHosted(context.Context) error }); ok {
			return p.PreflightHosted(ctx)
		}
		return &adapter.APIAuthError{Because: "this adapter cannot check API authentication"}
	}
	return a.Preflight(ctx)
}
