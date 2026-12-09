// Package adapter is the contract between Rein's run loop and the coding
// agents it drives.
//
// One adapter per agent kind, each living in its own package under
// internal/adapter/<kind>/ — internal/adapter/claude, internal/adapter/codex,
// internal/adapter/grok. This package owns the interface, the capability
// vocabulary and the registry; it owns no vendor knowledge at all, and an
// adapter package owns nothing but its own vendor. That split is the whole
// point: the run loop is written once against [Adapter] and never learns that
// Claude Code speaks stream-json while Codex speaks JSON-RPC.
//
// The shape of the capability manifest is borrowed from Loom's
// defaults/docs/runtime-adapters.md §7 (rjwalters/loom, read 2026-08-29),
// including the rule that matters: matching **fails closed**, so only a
// declared "yes" satisfies a requirement. See [Manifest.Satisfies] and
// docs/adapters.md.
//
// The lifecycle:
//
//	a, ok := adapter.Lookup(queue.AgentKind)   // registry
//	missing := a.Manifest().Satisfies(packet.RequiredCapabilities)
//	// non-empty → report the run stuck; create no worktree, do no partial work
//	a.Preflight(ctx)                           // binary present, logged in
//	sess, err := a.Start(ctx, spec)            // one agent process
//	for ev := range sess.Events() { … }        // watch structured events
//	res, err := sess.Wait()                    // terminal result
//
// [Session.Events] must be drained: an adapter that cannot deliver an event
// blocks, and a run loop that stops reading stalls the agent it is watching.
package adapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/fetchcred"
	"github.com/elk-work/rein/internal/hosted"
	"github.com/elk-work/rein/internal/secretenv"
)

// ProgramVersioner is an adapter that can say which version of its AI program
// is installed. Optional, and only ever a label for a person: nothing decides
// anything by it.
type ProgramVersioner interface {
	// ProgramVersion is the program's own words, or "" when it can't be read.
	ProgramVersion(ctx context.Context) string
}

// ModelLister is an adapter whose program itself reports the models it can use,
// as of its last Preflight. Optional: nil means "not known", never "none", and
// an adapter whose program has no list does not implement it.
type ModelLister interface {
	Models() []string
}

// programVersionMax caps what a program's --version may put on a reading.
const programVersionMax = 80

// ReadProgramVersion runs `bin --version` and returns its first line, or ""
// for any failure: a missing version is no reading, never an error.
func ReadProgramVersion(ctx context.Context, bin string) string {
	if bin == "" {
		return ""
	}
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Env = secretenv.Filter(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	line = strings.TrimSpace(line)
	if len(line) > programVersionMax {
		return ""
	}
	return line
}

// Adapter drives one kind of coding agent. Implementations are safe for
// concurrent use: the run loop may hold a single adapter and start several
// sessions from it.
type Adapter interface {
	// Name is the agent kind — "claude", "codex", "grok", "gemini". It is the registry
	// key and must equal Manifest().Kind.
	Name() string

	// Manifest is what this adapter declares about itself. It must not vary
	// between calls: the run loop caches it, and Elk is told about it at
	// enrolment as `declared_capabilities`.
	Manifest() Manifest

	// Preflight checks that this adapter can actually run here and now — the
	// binary is on PATH, the vendor login is present and not expired, the
	// version is one the adapter understands. It talks to the local machine
	// only; it never mints, reads or replays a credential (elk docs/rein.md:
	// shell out to the vendor binary, never extract a token).
	//
	// The error must be actionable: say which binary or which login, so a
	// human reading a stuck run knows what to do. Wrap [ErrPreflight].
	Preflight(ctx context.Context) error

	// Start launches one agent session against spec and returns as soon as the
	// process is running — it does not wait for the agent to finish. The
	// returned [Session] owns the process until [Session.Wait] returns.
	//
	// Start must reject a spec it cannot honour rather than silently degrading
	// it: an unsupported [RunSpec.PermissionMode], a resume it cannot do, a
	// timeout it cannot enforce. Downgrading a permission mode is the one
	// failure mode this contract exists to prevent.
	//
	// Cancelling ctx after Start returns does not stop the session; use
	// [Session.Interrupt].
	Start(ctx context.Context, spec RunSpec) (Session, error)
}

// Session is one running agent process.
//
// Exactly one goroutine should read [Session.Events]; the others may call
// [Session.Send], [Session.Interrupt] and [Session.Respond] concurrently.
type Session interface {
	// ID is the vendor's own session identifier — a Claude Code session id, a
	// Codex thread id, a Grok session id. It is what [RunSpec.ResumeID] takes
	// and what `rein attach` needs, so a session that has one must expose it
	// before it finishes, not only in its [Result].
	ID() string

	// Events is the structured event stream, closed when the session ends. It
	// is the only sanctioned way to watch a session: Rein reads events, never
	// scrollback.
	//
	// The channel must be drained. The final event before close is
	// [EventDone] or [EventError].
	Events() <-chan Event

	// Send delivers follow-up text to a running session — the answer to an
	// [EventQuestion], or a mid-run steer.
	//
	// Adapters that cannot take input after start return [ErrNotSupported];
	// they are the ones that do not declare a multi-turn channel.
	Send(ctx context.Context, input string) error

	// Respond answers an [EventPermissionRequest]. Adapters declaring
	// [CapApprovals] as anything but [SupportYes] return [ErrNotSupported] —
	// which is why [PermissionAsk] is unusable on them, and why the run loop
	// must check the manifest before choosing a mode rather than discovering
	// it here.
	Respond(ctx context.Context, resp PermissionResponse) error

	// Interrupt asks the session to stop: the agent's own interrupt where it
	// has one, escalating to signalling the process. It returns once the
	// request is delivered; [Session.Wait] still reports the outcome.
	Interrupt(ctx context.Context) error

	// Wait blocks until the session ends and returns its terminal result. It
	// is safe to call more than once and returns the same answer each time.
	//
	// A session that failed returns a [Result] with a non-succeeded status
	// AND a non-nil error; a caller that only inspects the error still learns
	// something went wrong, and one that only inspects the status does too.
	Wait() (Result, error)
}

// RunSpec is everything an adapter needs to start one session. The run loop
// builds it from the Elk packet plus the worktree it just created.
type RunSpec struct {
	// Hosted is fixed by the runner config, never by the packet.
	Auth      string // local queue choice, never supplied by a work packet
	Hosted    bool
	AgentKind string
	// RunID is Elk's action_run id. Adapters use it for logging and for
	// naming anything they persist; it is not the vendor session id.
	RunID string

	// WorktreeDir is the isolated git worktree the session runs in — created,
	// and reaped, by the run loop. It is the process's working directory and
	// the boundary [CapWorktree] is about.
	WorktreeDir string

	// Prompt is the packet: what the agent is being asked to do.
	Prompt string

	// SystemPrompt is the standing instruction set — the vendored elk-inbox
	// contract (elk docs/rein.md §5a step 4). Adapters that have no system
	// prompt channel must prepend it to Prompt rather than dropping it.
	SystemPrompt string

	// Model is a vendor model id, passed through verbatim. Empty leaves the
	// vendor's own default alone: Rein does not keep a logical-tier table,
	// because tier names are one vendor's vocabulary and mapping them across
	// vendors is a judgement Elk should make, not an adapter. The run loop
	// fills it from the queue's `model` in config.toml.
	Model string

	// Effort is a vendor reasoning-effort level, passed through verbatim —
	// `--effort` for Claude Code, the turn's `effort` for Codex,
	// `--reasoning-effort` for Grok. Empty leaves the vendor's default. The
	// run loop fills it from the queue's `effort` in config.toml.
	Effort string

	// PermissionMode is how mutations are authorised. See [PermissionMode] —
	// an adapter that cannot honour the mode asked for must fail Start.
	PermissionMode PermissionMode

	// AllowedTools and DeniedTools narrow what the session may call, in the
	// vendor's own tool names. Empty AllowedTools means the vendor's default
	// set; DeniedTools always wins over AllowedTools.
	AllowedTools []string
	DeniedTools  []string

	// PersonalFolders is true when the person let this queue's agents into
	// their own folders (config Queue.PersonalFolders). False, the default,
	// keeps an adapter that can enforce it out of them.
	PersonalFolders bool

	// RequiredCapabilities is the packet's `required_capabilities`, carried
	// here so an adapter can re-check what the run loop already checked.
	// Checking twice is cheap; the run loop checking and an adapter assuming
	// is how a mismatch reaches a worktree.
	RequiredCapabilities []string

	// ResumeID continues a prior session instead of starting a new one.
	// Requires [CapResume].
	ResumeID string

	// Live keeps the session open across turns (an Elk V2 build): a turn's
	// end is [EventTurnEnd], never [EventDone], and the session takes the
	// next message through [Session.Send] until it is interrupted. Only an
	// adapter that implements [TurnStopper] serves it.
	Live bool

	// SessionID is the vendor session id a live session starts with when
	// ResumeID is empty, so the caller knows it before the first event.
	SessionID string

	// BaseSHA is the commit the live session's worktree was cut from.
	BaseSHA string
	// SourceRepo is the run's source repository, the person's checkout the
	// worktree was cut from: the trusted root its git folders are pinned to
	// when a sandbox profile is written. Empty when unknown.
	SourceRepo string
	// BaseTracked is every path tracked at BaseSHA, read by the runner
	// through the source repository's own git (worktree.TrackedAtBase), never
	// through the worktree: what existed before the build. Asks read it
	// (deletes of what was there ask, deletes of what the build made do
	// not). Nil is unknown, and everything counts as existing.
	BaseTracked []string
	// RepoLists is the repository's own permission lists, "deny" and "ask"
	// only, from its .claude/settings.json as committed at the base commit,
	// read by the runner once before the first session through the source
	// repository's own git. Adapters run no git for them.
	RepoLists map[string][]string
	// CostBaseline is already reported cumulative cost for ResumeID.
	CostBaseline float64

	// MCPServers are the MCP servers to expose to the session, by the vendor's
	// own configuration shape, opaque here. Requires [CapMCP].
	MCPServers map[string]any

	// WranglerConnectorAccount is a secret NAME resolved at session start,
	// never a URL: the keychain account holding a Wrangler queue's owner Elk
	// connector. Empty on every other queue.
	WranglerConnectorAccount string

	// Env is added to the inherited environment for the child process; a key
	// present here overrides the inherited value. Adapters must not put
	// credentials of their own in it — the vendor binary uses the developer's
	// own login. The run loop puts exactly one kind of credential here: a
	// scoped queue's secrets map, resolved from the keychain for this run
	// (ark:rein#48). The queue's own Elk token is never here: the Elk run
	// connector reaches it through a proxy that holds it (ark:rein#112). An
	// adapter passes Env to the agent process and nowhere else — never on a
	// command line, never in a log line, never in a file.
	Env map[string]string

	// PassEnv names daemon variables the child inherits on top of the system
	// variables in internal/secretenv. Every run is scoped: nothing else the
	// daemon holds reaches the agent. The run loop fills it for a queue with
	// no secrets map (its inherit_env, credential-shaped capabilities and MCP
	// server keys) and leaves it empty for a queue with one, whose Env is its
	// only source of credentials. A metered-billing variable is never passed
	// whatever this says ([secretenv.Metered]).
	PassEnv []string

	// ProviderKey is the person's own model-provider key, for the one adapter
	// that runs on one: gemini, Google's Gemini CLI on the person's own Gemini
	// API key (Casey's ruling, 2026-11-04 — Google bills the person and
	// Elk never sees the key; Google's terms forbid driving its agent on a
	// personal Google sign-in, so the key is the only way). The run loop reads
	// it from this machine's keychain for a gemini queue alone, arms the run's
	// redactors with it, and leaves it empty for every other kind. It is never
	// in Env, so [RunSpec.CheckPlanEnv] keeps refusing GEMINI_API_KEY there for
	// every adapter, and the gemini adapter sets it on its own child only —
	// never on a command line, in a log line or in a file.
	ProviderKey string

	// ProviderKeys are the person's own provider keys for an opencode build,
	// provider name to key ("openrouter", "openai", "anthropic"): exactly the
	// providers of PlanModel and Model. Handled like ProviderKey: read from
	// this machine's keychain, armed in every redactor, set on the opencode
	// child alone, never in Env, a command line, a log line or a file.
	ProviderKeys map[string]string

	// PlanModel is the model a build plans on, "<provider>/<id>" like Model;
	// empty plans on Model. Only opencode reads it: Claude Code's plan mode
	// picks its own.
	PlanModel string

	// Sandbox asks for the agent to be started under the macOS write sandbox
	// (internal/adapter/sandbox): a build on autonomy auto. An adapter that
	// cannot start it there starts it as before, and its session's
	// [Sandboxed] says which happened.
	Sandbox bool

	// NoTools starts the session with no tools at all (a build's review,
	// runner review_build.go, which only reads its prompt). Only the claude
	// adapter honours it; a caller that needs it checks the agent kind.
	NoTools bool

	// Timeouts bound the session. Zero values mean the adapter's default.
	Timeouts Timeouts

	// Queue is the name of the queue the run was claimed on. An adapter that
	// records the run somewhere of its own names it by this — the check
	// adapter's suite record carries it as `runner`.
	Queue string

	// Settings is the queue's `[queues.settings]` table from config.toml,
	// passed verbatim. An adapter reads the keys its own doc names and must
	// refuse a value it does not understand rather than guess; every other
	// adapter ignores the table. The run loop fills it and never reads it.
	Settings map[string]string
}

// LiveCapable is an adapter that serves [RunSpec.Live]: its sessions stay
// open across turns and implement [TurnStopper]. A build is refused on any
// other.
type LiveCapable interface {
	LiveSessions() bool
}

// TurnStopper is a session whose current turn can be stopped without ending
// the session: a live session's Stop. The turn ends with an [EventTurnEnd]
// whose Stopped is true, and the session takes the next message as before.
type TurnStopper interface {
	StopTurn(ctx context.Context) error
}

// Sandboxed is a live session that reports whether its agent really runs
// under the write sandbox RunSpec.Sandbox asked for, and when it was asked
// for and does not, why.
type Sandboxed interface {
	Sandboxed() bool
	SandboxFailure() string
}

// GoalSetter is a live session that can pursue a goal by itself, across
// turns, with the runtime's own goal mode: it keeps working, checks the goal
// whenever it tries to stop, and reports each check ([EventGoalCheck]) until
// the goal is met. A runtime without one does not implement it.
type GoalSetter interface {
	// SetGoal starts working toward goal, stopping a running turn first.
	SetGoal(ctx context.Context, goal string) error
	// ClearGoal stops a running turn and removes the goal.
	ClearGoal(ctx context.Context) error
}

// RunPreparer is implemented by an adapter whose work order names something
// the run loop must honour before anything exists on disk — today the check
// adapter, whose packet names the exact commit a workflow job runs at.
//
// The run loop calls Prepare INSTEAD of [Adapter.Preflight], at the same
// point: after the capability checks, before the worktree. spec carries the
// work order, the queue and its settings, but not yet a worktree or the
// queue's secrets. An error is reported exactly as a preflight error is —
// wrap [ErrPreflight] for a machine that is not ready — and nothing is
// created.
type RunPreparer interface {
	Prepare(ctx context.Context, spec RunSpec) (Prepared, error)
}

// Prepared is what [RunPreparer.Prepare] tells the run loop about the run.
type Prepared struct {
	Fetch *fetchcred.Credential
	// Commit, when set, is the full commit id the worktree is cut at,
	// detached, in place of a branch from the queue's base ref.
	Commit string
}

// RunReaper is implemented by an adapter that keeps something of its own
// outside the worktree — today the check adapter, whose records and whose
// tool's scratch directories would otherwise pile up on a runner forever
// (ark:rein#91).
//
// The run loop calls ReapRun where it reaps the worktree: once at the end of
// every run that got one, after the session has ended, with that run's spec.
// It calls it only when it can tell which runs are live on this machine, and
// an adapter must never remove anything a run in [ReapPolicy.Live] could be
// using. The lines it returns say what it removed, for the daemon's log. An
// error is logged and never fails the run: the deliverable is already saved.
type RunReaper interface {
	ReapRun(spec RunSpec, policy ReapPolicy) ([]string, error)
}

// ReapPolicy is what the run loop tells a [RunReaper].
type ReapPolicy struct {
	// KeepRuns is how many runs' records to keep, newest first, live runs
	// counted against it and never removed. Zero or less keeps everything.
	// It is the machine's log_keep_runs, so a run's records and its event
	// log age out together.
	KeepRuns int

	// Live is every run still being driven on this machine, the one just
	// ending included, by run id, with when it started.
	Live map[string]time.Time

	// Now is when the policy was taken.
	Now time.Time
}

// InheritedEnv is the base environment for the child process, before Env and
// an adapter's own isolation variables are laid over it: the daemon's system
// variables plus those [RunSpec.PassEnv] names, never a metered-billing one.
func (s RunSpec) InheritedEnv() []string {
	return secretenv.Filter(os.Environ(), s.PassEnv...)
}

// LocalKey reports whether this is a run on this machine that pays with the
// person's own API key (`auth = "api_key"` on its queue), not the plan login.
func (s RunSpec) LocalKey() bool { return !s.Hosted && s.Auth == "api_key" }

// APIKeyAuth reports whether the run authenticates with an API key at all:
// hosted mode, or a local queue on the person's own key.
func (s RunSpec) APIKeyAuth() bool { return s.Hosted || s.LocalKey() }

// CheckPlanEnv refuses a spec whose Env would move the agent off the
// developer's plan login onto metered API billing. Every adapter calls it at
// the top of Start. InheritedEnv already drops such variables from what the
// daemon passes down; Env is the one door left, so it is checked here.
func (s RunSpec) CheckPlanEnv() error {
	if s.LocalKey() {
		key := secretenv.LocalAPIKey(s.AgentKind)
		if key == "" {
			return &APIAuthError{Because: "local API authentication requires a Claude or Codex queue"}
		}
		for _, name := range secretenv.MeteredIn(s.Env) {
			if name != key {
				return &APIAuthError{Because: "the run environment sets forbidden " + name}
			}
		}
		if strings.TrimSpace(s.Env[key]) == "" {
			return &APIAuthError{Because: key + " is required from the queue secrets map"}
		}
		return nil
	}
	if s.Hosted {
		if s.AgentKind != "claude" && s.AgentKind != "codex" {
			return &APIAuthError{Because: "hosted mode requires Claude Code or Codex"}
		}
		for name := range s.Env {
			if hosted.Forbidden(name, true) {
				return &APIAuthError{Because: "the run environment sets forbidden " + name}
			}
		}
		key := "ANTHROPIC_API_KEY"
		if s.AgentKind == "codex" {
			if s.Env["OPENAI_API_KEY"] != "" || s.Env["CODEX_API_KEY"] != "" {
				return nil
			}
			key = "OPENAI_API_KEY or CODEX_API_KEY"
		} else if s.Env[key] != "" {
			return nil
		}
		return &APIAuthError{Because: key + " is required"}
	}

	if bad := secretenv.MeteredIn(s.Env); len(bad) > 0 {
		return &PlanAuthError{Because: "the run's environment sets " + strings.Join(bad, ", ") +
			", which would switch the agent from the plan login to metered API billing"}
	}
	return nil
}

// PlanAuthError reports a session refused because it would not run on the
// developer's plan login — a metered key in its environment, a repository
// setting that supplies one, or a start-up line naming any auth but the plan.
// Its message is written to be pasted into a run's `stuck` reason.
type PlanAuthError struct {
	Because string
}

func (e *PlanAuthError) Error() string {
	return "not on the plan login: " + e.Because +
		". Rein runs agents on the developer's own subscription only; nothing further was run"
}

// Is makes [errors.Is] match [ErrNotPlanAuth].
func (e *PlanAuthError) Is(target error) bool { return target == ErrNotPlanAuth }

// Timeouts bound a session. Every duration is zero-means-default so a partly
// filled RunSpec is still usable.
type Timeouts struct {
	// Startup is how long Start waits for the process to be usable.
	Startup time.Duration

	// Idle is how long the session may emit no event before the run loop
	// treats it as stalled. This is the input to the watchdog ladder Rein
	// borrows from Loom — no progress, one bounded restart, then quarantine.
	Idle time.Duration

	// Total bounds the whole session regardless of progress.
	Total time.Duration
}

// PermissionMode is how a session authorises mutations. The four values are
// Rein's; each adapter maps them onto its vendor's own flags, and the mapping
// table is in docs/adapters.md.
//
// The mode is explicit and has no zero-value default on purpose. `claude -p`
// starts in Manual mode on every plan and hangs on its first edit
// (elk docs/rein.md §3), so a spec that forgets to say must be rejected, not
// guessed at.
type PermissionMode string

const (
	// PermissionUnset is the zero value. Adapters reject it.
	PermissionUnset PermissionMode = ""

	// PermissionReadOnly — the session may read and reason, and mutate
	// nothing. For review and triage runs.
	PermissionReadOnly PermissionMode = "read_only"

	// PermissionAsk — every mutation raises an [EventPermissionRequest] the
	// run loop must answer. Requires [CapApprovals].
	PermissionAsk PermissionMode = "ask"

	// PermissionAcceptEdits — file edits inside the worktree are approved
	// automatically; shell and network still ask. Requires [CapApprovals] for
	// the half that still asks.
	PermissionAcceptEdits PermissionMode = "accept_edits"

	// PermissionFull — everything is approved automatically. Only ever for a
	// worktree of a repository we own: `-p` skips the workspace-trust dialog,
	// so a queue-driven daemon runs a repo's hooks and MCP servers unprompted
	// (elk docs/rein.md §3).
	PermissionFull PermissionMode = "full"
)

// Valid reports whether m is one of the four defined modes. [PermissionUnset]
// is not valid — see [PermissionMode].
func (m PermissionMode) Valid() bool {
	switch m {
	case PermissionReadOnly, PermissionAsk, PermissionAcceptEdits, PermissionFull:
		return true
	}
	return false
}

// NeedsApprovals reports whether the mode requires [CapApprovals] to be
// serviceable.
func (m PermissionMode) NeedsApprovals() bool {
	return m == PermissionAsk || m == PermissionAcceptEdits
}

// Validate reports the first thing wrong with the spec that an adapter should
// refuse. Adapters call it at the top of Start; it checks what is
// vendor-independent and leaves the rest to them.
func (s RunSpec) Validate() error {
	if s.WorktreeDir == "" {
		return errors.New("adapter: RunSpec has no worktree directory")
	}
	if s.Prompt == "" && s.ResumeID == "" {
		return errors.New("adapter: RunSpec has neither a prompt nor a resume id")
	}
	if !s.PermissionMode.Valid() {
		return fmt.Errorf("adapter: permission mode %q: want read_only, ask, accept_edits or full",
			string(s.PermissionMode))
	}
	for _, d := range []struct {
		name string
		v    time.Duration
	}{{"startup", s.Timeouts.Startup}, {"idle", s.Timeouts.Idle}, {"total", s.Timeouts.Total}} {
		if d.v < 0 {
			return fmt.Errorf("adapter: %s timeout is negative", d.name)
		}
	}
	return nil
}

// CheckSupport is the single fail-closed gate a run must pass before anything
// is created on disk. It checks, in order, that the adapter runs on this host,
// that the permission mode is serviceable, and that every required capability
// is declared [SupportYes].
//
// The run loop calls this before `git worktree add`. Returning a
// [*CapabilityError] rather than a bare error lets the caller put the missing
// names straight into the `stuck` reason Elk shows a human.
func CheckSupport(m Manifest, spec RunSpec) error {
	if !m.SupportsHost() {
		return &PlatformError{Kind: m.Kind, Platforms: m.Platforms}
	}
	if spec.PermissionMode.NeedsApprovals() && !m.Has(CapApprovals) {
		return &CapabilityError{Kind: m.Kind, Missing: []string{string(CapApprovals)},
			Because: fmt.Sprintf("permission mode %q", spec.PermissionMode)}
	}
	if spec.ResumeID != "" && !m.Has(CapResume) {
		return &CapabilityError{Kind: m.Kind, Missing: []string{string(CapResume)},
			Because: "a resume id was given"}
	}
	if (len(spec.MCPServers) > 0 || spec.WranglerConnectorAccount != "") && !m.Has(CapMCP) {
		return &CapabilityError{Kind: m.Kind, Missing: []string{string(CapMCP)},
			Because: "MCP servers were requested"}
	}
	if missing := m.Satisfies(spec.RequiredCapabilities); len(missing) > 0 {
		return &CapabilityError{Kind: m.Kind, Missing: missing,
			Because: "the packet's required_capabilities"}
	}
	return nil
}

// CapabilityError reports a fail-closed capability refusal. Its message is
// written to be pasted into a run's `stuck` reason.
type CapabilityError struct {
	Kind    string   // the adapter that refused
	Missing []string // capability names, in the order they were required
	Because string   // what asked for them
}

func (e *CapabilityError) Error() string {
	return fmt.Sprintf("adapter %s does not declare %s (required by %s)",
		e.Kind, strings.Join(e.Missing, ", "), e.Because)
}

// Is makes [errors.Is] match [ErrCapability].
func (e *CapabilityError) Is(target error) bool { return target == ErrCapability }

// PlatformError reports that an adapter does not run on this machine.
type PlatformError struct {
	Kind      string
	Platforms []Platform
}

func (e *PlatformError) Error() string {
	names := make([]string, len(e.Platforms))
	for i, p := range e.Platforms {
		names[i] = p.String()
	}
	return fmt.Sprintf("adapter %s does not run on this host; supported: %s",
		e.Kind, strings.Join(names, ", "))
}

// Is makes [errors.Is] match [ErrPlatform].
func (e *PlatformError) Is(target error) bool { return target == ErrPlatform }

// Sentinel errors. Adapters wrap these so the run loop can route an outcome
// without knowing which vendor produced it.
var (
	// ErrNotSupported — the adapter cannot do this at all. Not a failure of
	// the run; a statement about the adapter.
	ErrNotSupported = errors.New("adapter: not supported")

	// ErrCapability — a fail-closed capability refusal. Match with
	// [errors.Is]; the value is a [*CapabilityError].
	ErrCapability = errors.New("adapter: required capability not declared")

	// ErrPlatform — the adapter does not run on this host.
	ErrPlatform = errors.New("adapter: unsupported platform")

	// ErrPreflight — the local machine is not ready: the binary is missing,
	// the login has expired, the version is wrong. Wrap it with something a
	// human can act on.
	ErrPreflight = errors.New("adapter: preflight failed")

	// ErrLoginRequired is a vendor authentication failure, including one discovered mid-session.
	ErrLoginRequired = errors.New("adapter: login required")

	// ErrNotPlanAuth — the session would not run, or did not start, on the
	// developer's plan login. Match with [errors.Is]; the value is a
	// [*PlanAuthError].
	ErrNotPlanAuth = errors.New("adapter: not on the plan login")

	// ErrNoProviderKey — the adapter runs on the person's own provider key
	// and none is stored on this machine. Its message is the plain line the
	// person reads; the run loop treats it as a missing sign-in.
	ErrNoProviderKey = errors.New("adapter: no provider key")

	// ErrSessionNotFound — a resume named a session the vendor no longer
	// has. Nothing ran; a caller that needs the session starts a new one.
	ErrSessionNotFound = errors.New("adapter: the session to resume was not found")

	// ErrSessionClosed — an operation was attempted on a session that has
	// already ended.
	ErrSessionClosed = errors.New("adapter: session closed")

	// ErrWorkOrder — the work order itself cannot be served as written: a
	// check packet that is missing or malformed. Not the machine's fault, so
	// the run loop says so instead of blaming a binary or a login.
	ErrWorkOrder = errors.New("adapter: the work order cannot be run as written")
)

// Refusal is a start refused for a reason the person can act on. Line says
// it in plain words, for the person to read as it is; Err is the sentinel it
// matches, usually [ErrNotSupported].
type Refusal struct {
	Line string
	Err  error
}

func (e *Refusal) Error() string { return e.Line }
func (e *Refusal) Unwrap() error { return e.Err }

// APIAuthError is a refusal of hosted API-key billing.
type APIAuthError struct{ Because string }

func (e *APIAuthError) Error() string        { return "not on an API key: " + e.Because }
func (e *APIAuthError) Is(target error) bool { return target == ErrNotAPIAuth }

var ErrNotAPIAuth = errors.New("adapter: not on an API key")
