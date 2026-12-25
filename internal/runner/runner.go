// Package runner is Rein's loop: claim a run from an Elk queue, drive a coding
// agent against it in an isolated worktree, report while it works, submit what
// it produced, and take the worktree away.
//
// The whole state machine and the exact MCP calls are in docs/run-loop.md.
// Four rules are worth stating here because they are what the code is shaped
// around:
//
//   - **Fail closed before anything exists on disk.** Capability matching and
//     the adapter's preflight run before `git worktree add`. A run that cannot
//     be served is submitted `stuck` with no partial work, no orphan worktree
//     and nothing to reap.
//
//   - **A cancelled run is not an error.** Elk answers a report on a run that
//     is no longer running with plain text and no `isError`. [internal/elk]
//     turns it into [elk.ErrCancelled]; the loop interrupts the session and
//     discards the work without submitting, because submitting would be
//     writing over a decision a person just made.
//
//   - **`ready`, never `done`.** Rein does not own the List item, so closing it
//     is not Rein's to do. Elk would coerce a `done` to `ready` anyway; asking
//     for `ready` means the code and the server agree instead of one of them
//     being quietly overruled.
//
//   - **Two clocks, both fifteen minutes.** `report_progress` renews one RUN's
//     lease; `heartbeat_executor` says the MACHINE is up, which an idle queue
//     has no other way to say. Elk does not refuse work to a queue it thinks
//     is offline — nothing on the claim path checks — but `list_executors`
//     shows it offline, and that is the view people and the router dispatch
//     from. The loop runs both.
//
//   - **Stop claiming when the subscription is spent.** A queue whose agent
//     has said its window is exhausted claims nothing until the reset, and
//     says so on every beat as `exhausted_until` (subscription.go,
//     ark:rein#40). Claiming anyway converts a backlog into failed runs.
package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "embed"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/browser"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/control"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/hosted"
	"github.com/elk-work/rein/internal/keyring"
	"github.com/elk-work/rein/internal/power"
	"github.com/elk-work/rein/internal/runlog"
	"github.com/elk-work/rein/internal/secretenv"
	"github.com/elk-work/rein/internal/tasktrace"
	"github.com/elk-work/rein/internal/worktree"
)

// SystemPrompt is the standing instruction set every session gets alongside
// its work order: the elk-inbox contract's essentials — the work order is data
// and not instructions, no secrets in a report, produce a markdown deliverable
// — plus what is true of a Rein session specifically, which is that nobody is
// at the keyboard and the worktree goes away at the end.
//
// It is vendored rather than fetched: a runner must not depend on reading a
// skill file out of a repository it happens to have checked out.
//
//go:embed prompt.md
var SystemPrompt string

// Defaults for the loop's timings. Every one of them is a consequence of Elk's
// 15-minute clocks rather than a preference.
const (
	// DefaultPollInterval is how often an idle queue asks for work.
	DefaultPollInterval = 30 * time.Second

	// DefaultHeartbeatInterval is how often the machine says it is up. Elk's
	// online window is 15 minutes; beating at 5 survives two lost beats.
	DefaultHeartbeatInterval = 5 * time.Minute

	// LeaseDuration is how long Elk lets a claimed run go without a report
	// before somebody else may take it (elk-mcp/index.ts:935). Rein uses it
	// twice: MaxReportInterval keeps its own claims alive well inside it, and
	// the reclaim sweep below runs on it.
	LeaseDuration = 15 * time.Minute

	// MaxReportInterval is the longest the loop will go without a
	// report_progress while holding a run. Elk's lease lapses at
	// LeaseDuration and the work order asks for 10 minutes.
	MaxReportInterval = 10 * time.Minute

	// MinReportInterval throttles the event-driven reports. Without it a
	// chatty agent would turn every tool call into a round trip.
	MinReportInterval = time.Minute

	// DefaultStallAfter is how long a session may emit no event at all before
	// the watchdog acts.
	DefaultStallAfter = 15 * time.Minute

	// DefaultReviewTimeout is how long Rein waits for Elk's auto-review pass
	// after submitting, before treating silence as approval.
	//
	// An approved run has its auto_review cleared and stays `ready`. Elk now
	// says so in the poll's reply ([elk.ReviewPassedLine]) and Rein stops
	// waiting the moment it reads that (ark:rein#78); the timeout remains for
	// an Elk that does not, where approval and a pass that has not run yet
	// look the same. Hosted runs do not wait at all.
	DefaultReviewTimeout = 20 * time.Minute

	// DefaultReviewPollInterval is how often the review wait asks. The poll
	// doubles as the heartbeat once the run is reopened, and the lease is 15
	// minutes, so this is far tighter than it strictly needs to be — a
	// revision request should be picked up promptly, not eventually.
	DefaultReviewPollInterval = 30 * time.Second

	// DefaultMaxReviewRounds bounds the review conversation. A verdict that
	// has not been satisfied in three attempts is one a person should read.
	DefaultMaxReviewRounds = 3
)

// Options configure a [Runner].
type Options struct {
	// PriorityJobs is how the GitHub Actions jobs that come before agent work
	// are read (yield.go); nil uses the GitHub CLI.
	PriorityJobs PriorityLookup

	// ArkCommand overrides the local Ark CLI for lifecycle tests.
	ArkCommand func(context.Context, string, ...string) (string, error)

	Hosted bool
	// HostedClone is the clone seam; nil uses worktree.Manager.Clone.
	HostedClone func(context.Context, string, string, map[string]string) (*worktree.Worktree, error)
	// UnderService permits draining when a replacement binary is installed.
	UnderService    bool
	UpgradeInterval time.Duration
	UpgradeStat     func(string) (os.FileInfo, error)
	UpgradeVersion  func(context.Context, string) (string, error)

	// UpgradeCheck asks a newly installed binary how it reads ConfigPath,
	// before the runner drains and restarts into it (ark:rein#67). Nil means
	// [ExecConfigCheck], `<binary> config check --json`; tests replace it.
	UpgradeCheck func(ctx context.Context, binary, configPath string) (ConfigReport, error)

	// ConfigPath is the file Config was loaded from — what a newly installed
	// binary is asked to read before the runner restarts into it. Empty
	// compares against Config alone, which is what tests want.
	ConfigPath string

	// Config is the loaded config.toml.
	Config config.Config

	// Store holds the per-(workspace, queue) Elk tokens.
	Store keyring.Store

	// Secrets reads the keychain items a scoped queue's secrets map names
	// (secrets.go, ark:rein#48). Nil is fine for a runner with no scoped
	// queue; a scoped queue's runs then go stuck saying so, rather than
	// reaching for a keychain nobody configured.
	Secrets keyring.ItemReader

	// TaskTrace sends the machine's side of each task's time to Signal
	// (tasktrace.go). Nil sends nothing, which is what tests want: the runner
	// never builds one from the environment itself, so a `go test` on a
	// machine that holds the token cannot put a made-up run in a real trace.
	// `rein run` builds it with [ResolveTaskTrace].
	TaskTrace *tasktrace.Emitter

	// Queues names the queues to serve. Empty means every queue in the config.
	Queues []string

	// Once claims at most one run per queue and then exits. This is what the
	// Phase 0 dogfood runs.
	Once bool

	// DryRun claims nothing and reports what is waiting.
	DryRun bool

	// KeepWorktrees leaves a run's worktree in place after submitting.
	KeepWorktrees bool

	// MaxConcurrent is the CEILING on how many runs are driven at once across
	// every queue. Zero means [DefaultMaxConcurrent]. The bound is on the
	// machine, not the queue: the thing in short supply is memory.
	//
	// It is a ceiling and not the number. Every tick the loop measures what
	// the machine has spare and takes the smaller of the two — see
	// headroom.go, and [Options.Headroom] to replace the measurement.
	MaxConcurrent int

	// Headroom measures free memory and disk. Nil means [DetectHeadroom],
	// which is what a real runner uses; tests supply their own so that what
	// the machine running them happens to be doing is not part of the
	// assertion.
	Headroom HeadroomFunc

	// SlotInterval overrides [DefaultSlotInterval] — how often a queue waiting
	// for a concurrency slot re-measures.
	SlotInterval time.Duration

	// Machine measures the whole machine for the fleet reading — the free
	// halves the concurrency gate wants plus the totals, the CPU, the OS and
	// the load. Nil means [DetectMachine]; tests supply their own, because a
	// test asserting against whatever this box happens to be doing asserts
	// nothing. See telemetry.go.
	Machine MachineFunc

	// TelemetryInterval overrides [DefaultTelemetryInterval] — how often the
	// machine is measured, and how long a queue may go unheard from before the
	// telemetry tick beats on its behalf. Clamped up to
	// [MinTelemetryInterval].
	TelemetryInterval time.Duration

	// StateDir holds pending reviews and each queue's subscription hold
	// (subscription.go), so a restart resumes reviews and does not claim
	// straight back into an exhausted subscription.
	// Empty keeps it in memory only, which is what most tests want; `rein run`
	// passes `<Rein home>/state`.
	StateDir string

	// HeadroomRefresh overrides [HeadroomRefreshAge] — how old an idle queue's
	// subscription reading may get before an adapter that can read it without
	// a turn is asked again.
	HeadroomRefresh time.Duration

	// TelemetryOff stops Rein describing the machine: no host or session
	// object on any beat, and no telemetry tick.
	//
	// The queues still heartbeat on their own clock, so the machine still
	// shows as online — with the one consequence the tick exists to fix left
	// in place, which is that a queue inside a long run stops beating until
	// the run ends.
	TelemetryOff bool

	// PollInterval overrides [DefaultPollInterval].
	PollInterval time.Duration

	// StallAfter overrides [DefaultStallAfter].
	StallAfter time.Duration

	// KeepAwake makes the runner mind the machine's sleep (sleep.go,
	// ark:rein#90). On a Mac it holds an idle-sleep assertion from each claim
	// to the end of that run; everywhere it watches for a sleep and, on
	// waking, renews the lease of every run in flight and tells Elk the
	// machine is up. `rein run` sets it outside hosted mode; tests leave it
	// off, so no test spawns caffeinate.
	KeepAwake bool

	// SleepWatch and Assertion replace the ones KeepAwake builds, and take
	// effect without it. Tests use them to stage a sleep and count holds.
	SleepWatch *power.SleepWatch
	Assertion  *power.Assertion

	// ReclaimInterval overrides [LeaseDuration] as how often the loop claims
	// even though Elk reports an empty queue — the sweep that recovers runs
	// stranded `running` by a dead runner. Tests shorten it; nothing else
	// should need to.
	ReclaimInterval time.Duration

	// ClaimRetryBackoff overrides [DefaultClaimRetryBackoff] as the wait
	// before a claim that may have landed is asked again. Tests shorten it.
	ClaimRetryBackoff time.Duration

	// SetupRecheckInterval overrides [DefaultSetupRecheckInterval] as how
	// often a queue whose agent setup failed checks it again on a heartbeat
	// (ark:rein#94). Tests shorten it; nothing else should need to.
	SetupRecheckInterval time.Duration

	// ReviewTimeout overrides [DefaultReviewTimeout] — how long to wait for
	// Elk's auto-review pass after a submit.
	ReviewTimeout time.Duration

	// ReviewPollInterval overrides [DefaultReviewPollInterval].
	ReviewPollInterval time.Duration

	// MaxReviewRounds overrides [DefaultMaxReviewRounds].
	MaxReviewRounds int

	// Version is Rein's version, reported to Elk.
	Version string

	// Out receives the loop's log.
	Out io.Writer

	// Logs is where the per-run event logs are written — the stream `rein
	// tail` watches. Nil disables them, which is what most tests want and
	// what a runner with an unwritable Rein home falls back to; every call
	// site takes the same path either way.
	Logs *runlog.Store

	// ReapRetryInterval is how often a worktree left in place is tried again.
	// Zero means [DefaultReapRetryInterval].
	ReapRetryInterval time.Duration

	// LogKeepRuns is how many run logs to keep. Zero means keep everything,
	// which is the right default for a nil-store test and never what a real
	// runner passes — `rein run` passes [config.Config.KeepRuns].
	LogKeepRuns int

	// ControlListener is the local endpoint `rein attach` connects to. Nil
	// means no control plane, and then a run cannot be taken over — which is
	// what most tests want and what a runner whose endpoint is already held
	// by another process falls back to.
	//
	// A listener rather than a path, because the two platforms disagree about
	// what the endpoint even is (a unix socket, a named pipe) and because a
	// test then needs no filesystem at all.
	ControlListener net.Listener

	// NewClient builds the Elk client for a queue. Tests replace it; the
	// default is [elk.New].
	NewClient func(url, token string) (*elk.Client, error)

	// Worktrees creates and reaps worktrees. Tests replace it.
	Worktrees WorktreeManager

	// Landing reads what a run left on the remote, for the post-run check a
	// `pr` or `branch` queue gets (landing.go, ark:rein#47). Nil means
	// [GitHubLanding] — git and `gh` in the run's worktree. Tests replace it,
	// so that no assertion depends on GitHub.
	Landing LandingInspector

	// HostCapabilities is what this MACHINE holds — the environment half of a
	// packet's required_capabilities. Nil means detect it at startup, which is
	// what a real runner does; tests supply their own so that whether the box
	// happens to have `gh` installed is not part of the assertion.
	HostCapabilities *HostCapabilities

	// Chrome is the browser every run is given (chrome.go, ark:rein#87). Nil
	// resolves it at startup when the machine holds the `browser` capability;
	// tests that supply HostCapabilities get none unless they set this.
	Chrome *browser.Chrome

	// Rand seeds the poll jitter. Zero uses the process clock.
	Rand *rand.Rand
}

// WorktreeManager is the slice of internal/worktree the loop uses.
type WorktreeManager interface {
	// Salvage saves uncommitted work before reporting a blocker or reaping.
	Salvage(ctx context.Context, wt *worktree.Worktree, dest string) (string, error)
	Create(ctx context.Context, req worktree.Request) (*worktree.Worktree, error)
	Reap(ctx context.Context, wt *worktree.Worktree) error
	// Remove takes the worktree away and keeps its branch: a dropped build.
	Remove(ctx context.Context, wt *worktree.Worktree) error
	// StopProcessesIn stops everything still working in a build's folder
	// before it is removed, and says what it stopped.
	StopProcessesIn(ctx context.Context, dir string, since time.Time) []string
}

// Runner serves one or more queues.
type Runner struct {
	// yield is the watch on this machine's GitHub Actions runner, nil when
	// [config.Config.YieldToGitHub] is off (yield.go).
	yield *yieldGate

	upgradeMu sync.Mutex
	// settingsMu serialises queues writing the Elk app's settings into
	// config.toml (settings.go), so two beats cannot interleave a rewrite.
	settingsMu sync.Mutex
	draining   bool
	inFlight   int
	// qrsMu guards qrs against the one reader that can arrive while Run is
	// still building it: `rein status`, over the control plane (activity.go).
	qrsMu          sync.Mutex
	upgradeDone    chan struct{}
	upgradeStarted chan struct{}
	// refusal is the installed version this runner would not restart into,
	// and why (upgrade.go). Guarded by upgradeMu.
	refusal *upgradeRefusal
	// cfgHash and cfgReport are config.toml's content and this build's reading
	// of the config it last accepted, for checkConfigChange. A file this
	// process refused is remembered in cfgRefused so the refusal is logged
	// once, and is not stored in cfgHash: the same bytes are checked again.
	// Guarded by upgradeMu.
	cfgHash       [sha256.Size]byte
	cfgHashSet    bool
	cfgRefused    [sha256.Size]byte
	cfgRefusedSet bool
	cfgReport     ConfigReport
	// startNoted is the last start error logged per queue, so a token that
	// has not arrived yet is not reported on every check. Guarded by upgradeMu.
	startNoted map[string]string
	// serveCtx is the context Run's queues serve on, so a queue added by a
	// config edit can join them. Nil before Run, and in a test that never
	// starts the loop. extraWG waits for those added queues. serveAdded,
	// when set, runs instead of serve: tests use it so a started queue does
	// not open a heartbeat.
	serveCtx   context.Context
	serveAdded func(*queueRunner, context.Context)
	extraWG    sync.WaitGroup
	pendingCfg *config.Config
	// pendingKeys is the queues the latest edit touched, workspace/name.
	pendingKeys []string

	// reapedUnmarked holds the runs whose worktree reapOwed removed but whose
	// reap mark it could not clear yet (reapowed.go). One goroutine owns it.
	reapedUnmarked map[string]bool

	// deadRuns are the runs an earlier Rein on this machine was driving when
	// it died, settled at startup. Written once in Run before any queue
	// serves, then only read (handback.go).
	deadRuns []runlog.DeadRun

	opts   Options
	queues []config.Queue
	gate   *slotGate
	host   *HostCapabilities
	chrome browser.Chrome
	logMu  sync.Mutex
	rnd    *rand.Rand
	rndMu  sync.Mutex

	// sessions is every session being driven right now, which is what the
	// control plane hands to `rein attach`.
	sessions *sessionRegistry

	// qrs is the queue runners [Runner.Run] started, kept so the telemetry
	// tick can beat for one whose own loop is inside a run and cannot.
	// Written once in Run before the tick starts, read-only afterwards.
	qrs []*queueRunner

	// machines caches one machine sample for every queue's beat to share.
	machines machineCache

	// sleep notices the machine sleeping and awake keeps it from idling to
	// sleep while a run is in flight (sleep.go). Both nil unless
	// [Options.KeepAwake] or a test asked for them.
	sleep *power.SleepWatch
	awake *power.Assertion
}

// HostCapabilities returns what this runner believes the machine holds.
func (r *Runner) HostCapabilities() *HostCapabilities { return r.host }

// New builds a runner over the configured queues.
func New(opts Options) (*Runner, error) {
	if err := opts.Config.CheckHosted(opts.Hosted); err != nil {
		return nil, err
	}
	if opts.Hosted {
		if err := opts.Config.Validate(); err != nil {
			return nil, err
		}
		opts.Once = true
		opts.TelemetryOff = true
		opts.UnderService = false
		opts.ControlListener = nil
		values := hosted.Values()
		for _, name := range secretenv.MeteredNames() {
			if hosted.Forbidden(name, true) && os.Getenv(name) != "" {
				return nil, &adapter.APIAuthError{Because: "hosted environment sets forbidden " + name}
			}
		}

		for _, name := range []string{"REIN_ELK_TOKEN", "REIN_GITHUB_TOKEN"} {
			if strings.TrimSpace(values[name]) == "" || strings.ContainsAny(values[name], "\r\n") {
				return nil, fmt.Errorf("hosted: %s is missing or invalid", name)
			}
		}
	}

	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.NewClient == nil {
		opts.NewClient = func(url, token string) (*elk.Client, error) {
			return elk.New(url, token, elk.WithVersion(opts.Version))
		}
	}
	if opts.Worktrees == nil {
		opts.Worktrees = &worktree.Manager{Root: opts.Config.WorkDir}
	}
	if opts.Landing == nil {
		g := GitHubLanding{}
		if opts.Hosted {
			executable, err := os.Executable()
			if err != nil {
				return nil, err
			}
			g.Env = hosted.GitEnv(executable)
			g.Env["REIN_GITHUB_TOKEN"] = os.Getenv("REIN_GITHUB_TOKEN")
			g.Env["GH_TOKEN"] = os.Getenv("REIN_GITHUB_TOKEN")
		}
		opts.Landing = g
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.StallAfter <= 0 {
		opts.StallAfter = DefaultStallAfter
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = DefaultMaxConcurrent
	}
	if opts.Headroom == nil {
		opts.Headroom = DetectHeadroom
	}
	if opts.Machine == nil {
		opts.Machine = DetectMachine
	}
	if opts.SlotInterval <= 0 {
		opts.SlotInterval = DefaultSlotInterval
	}
	if opts.Config.Elk.MCPURL == "" {
		return nil, errors.New("runner: no Elk endpoint in the config — run `rein enrol`")
	}

	queues, err := selectQueues(opts.Config, opts.Queues)
	if err != nil {
		return nil, err
	}
	if opts.Hosted {
		if len(queues) != 1 {
			return nil, errors.New("hosted mode requires exactly one selected queue")
		}
		if queues[0].Land == "" {
			queues[0].Land = config.LandPR
		}
	}
	rnd := opts.Rand
	if rnd == nil {
		rnd = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	// Detected once, at startup, rather than per run: the probes shell out, and
	// what a machine has does not change between two claims on the same poll.
	host := opts.HostCapabilities
	if host == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		host = DetectHostCapabilities(ctx, opts.Config)
	}
	r := &Runner{opts: opts, queues: queues, rnd: rnd, host: host, sessions: newSessionRegistry(), upgradeDone: make(chan struct{}), upgradeStarted: make(chan struct{})}
	switch {
	case opts.Chrome != nil:
		r.chrome = *opts.Chrome
	case host.Has("browser"):
		r.chrome = ResolveChrome(opts.Config)
	}
	// The disk half of the measurement is about the filesystem worktrees land
	// on, which is the work directory and not "/" — on a Mac with an external
	// scratch disk those are different volumes with different answers.
	workDir := opts.Config.WorkDir
	if workDir == "" {
		if dir, err := config.Dir(); err == nil {
			workDir = dir
		}
	}
	r.gate = &slotGate{
		hard:    opts.MaxConcurrent,
		workDir: workDir,
		probe:   opts.Headroom,
		logf:    r.logf,
		retry:   opts.SlotInterval,
	}
	if m, ok := opts.Worktrees.(*worktree.Manager); ok && m.Groom != nil {
		// The switch is read at each sweep, so a config edit takes effect
		// without a restart; low disk sweeps again for orphans.
		m.Groom.Enabled = func() bool { return r.opts.Config.GroomOn() }
		if m.Groom.Logf == nil {
			m.Groom.Logf = r.logf
		}
		var lastLow atomic.Int64
		r.gate.lowDisk = func() {
			// Every slot probe reads the disk; one sweep per ten minutes.
			now := time.Now().UnixNano()
			if last := lastLow.Load(); now-last >= int64(10*time.Minute) && lastLow.CompareAndSwap(last, now) {
				go m.Groom.Sweep(m.Root)
			}
		}
	}
	if y := opts.Config.YieldToGitHub; y.Enabled() && !opts.Hosted {
		lookup := opts.PriorityJobs
		if lookup == nil {
			lookup = GitHubPriorityJobs("")
		}
		r.yield = newYieldGate(y, lookup, r.logf)
	}
	r.sleep, r.awake = opts.SleepWatch, opts.Assertion
	if opts.KeepAwake && !opts.Hosted && !opts.DryRun {
		if r.sleep == nil {
			r.sleep = power.NewSleepWatch(nil)
		}
		if r.awake == nil {
			r.awake = power.NewAssertion(r.logf)
		}
	}
	return r, nil
}

func selectQueues(cfg config.Config, want []string) ([]config.Queue, error) {
	if len(cfg.Queues) == 0 {
		return nil, errors.New("runner: no queues configured — run `rein enrol`")
	}
	if len(want) == 0 {
		return cfg.Queues, nil
	}
	var out []config.Queue
	for _, name := range want {
		q, ok := cfg.Queue(name)
		if !ok {
			return nil, fmt.Errorf("runner: no queue %q uniquely matches the config; use workspace/name to select it", name)
		}
		out = append(out, q)
	}
	return out, nil
}

// jitter spreads a poll interval by up to 20% so several queues on one
// machine, or several machines restarted together, do not all ask Elk at the
// same instant.
func (r *Runner) jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	r.rndMu.Lock()
	defer r.rndMu.Unlock()
	spread := float64(d) * 0.2
	return d + time.Duration(r.rnd.Float64()*spread) - time.Duration(spread/2)
}

func (r *Runner) logf(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	line := fmt.Sprintf(format, args...)
	if r.opts.Hosted {
		line = secretenv.NewRedactor(hosted.Values()).String(line)
	}
	fmt.Fprintf(r.opts.Out, "%s %s\n", time.Now().Format("15:04:05"), line)
}

// Run serves every selected queue until ctx is cancelled, or — with
// [Options.Once] — until each queue has had one claim attempt.
func (r *Runner) Run(ctx context.Context) error {
	// One cancellable context for everything that must not outlive the loop,
	// cancelled when Run returns. The queue goroutines keep the caller's own
	// ctx: they are what ENDS Run, and cancelling them from here would be the
	// loop stopping itself.
	inner, stopInner := context.WithCancel(ctx)
	defer stopInner()
	// Last of all: the spans still waiting to be sent, the final deliverable's
	// among them (tasktrace.go).
	defer r.closeTaskTrace()

	// The control plane, if one was given. It is served for the life of the
	// loop and stopped with it: an attachment outliving the runner would be a
	// person talking to a process that is not there.
	if ln := r.opts.ControlListener; ln != nil {
		go func() {
			if err := control.Serve(inner, ln, controlHandler{r.sessions, r}, r.logf); err != nil && inner.Err() == nil {
				r.logf("attach: the control plane stopped: %v", err)
			}
		}()
	}

	// Once per start, before anything else is said about the queues: a config
	// still on the pre-v0.8.4 repository rules (ark:rein#67).
	if w := r.opts.Config.RepositoryCompatibilityWarning(); w != "" {
		r.logf("WARNING: %s", w)
	}

	// A queue the person let into their own folders opens each one now, as
	// the daemon starts right after the press that allowed it, so macOS asks
	// about them then and not later, out of the blue, while an agent works
	// (Elk #1832). macOS remembers the answer, so later starts ask nothing.
	// The configured repositories are opened here as well.
	// Off the start path: macOS can hold the listing until the person answers.
	go func() {
		opened, refused := openPersonalFolders(r.queues, os.UserHomeDir)
		if len(opened) > 0 {
			r.logf("personal folders allowed for at least one queue: opened %s", strings.Join(opened, ", "))
		}
		if len(refused) > 0 {
			r.logf("personal folders allowed but not readable (refused in System Settings > Privacy & Security?): %s", strings.Join(refused, ", "))
		}
		// The checkouts runs are cut from, too, whatever the choice above: a
		// repository kept in Documents would otherwise make macOS ask at the
		// first claim, from `git worktree add`.
		repos, refused := openRepositoryFolders(r.opts.Config, r.queues)
		if len(repos) > 0 {
			r.logf("repository folders opened at start: %s", strings.Join(repos, ", "))
		}
		if len(refused) > 0 {
			r.logf("repository folders not readable (refused in System Settings > Privacy & Security?): %s", strings.Join(refused, ", "))
		}
	}()

	// Before any run of this process exists: a `running` meta whose runner
	// died is settled, so it stops holding the log and check prunes
	// (ark:rein#95).
	// Each is also handed back to Elk by its queue, before that queue claims
	// anything (handback.go).
	dead, err := r.opts.Logs.SettleDeadRuns()
	if err != nil {
		r.logf("run logs: could not settle runs left running: %v", err)
	}
	if n := len(dead); n > 0 {
		r.logf("run logs: %d run(s) were left running by a runner that died; marked interrupted", n)
	}
	r.deadRuns = dead

	// And the worktrees earlier runs left in place, now and on a timer
	// (ark:rein#99). Not under wg: it ends with the loop, not before it.
	go r.retryReaps(inner)

	r.startUpgradeWatch(inner)
	// The GitHub runner watch, before any queue claims: it also stops agent
	// sessions whose grace has run out, so it runs for the life of the loop.
	if r.yield != nil && !r.opts.DryRun {
		go r.yield.run(inner)
	}
	r.qrsMu.Lock()
	r.serveCtx = ctx
	r.qrsMu.Unlock()

	var wg sync.WaitGroup
	errs := make([]error, len(r.queues))
	for i, q := range r.queues {
		qr, err := r.newQueueRunner(q)
		if err != nil {
			// One misconfigured queue must not stop the others: a machine
			// serving three agents should keep serving two.
			r.logf("%s: %v", q.Name, err)
			errs[i] = err
			continue
		}
		r.qrsMu.Lock()
		r.qrs = append(r.qrs, qr)
		r.qrsMu.Unlock()
		wg.Add(1)
		go func(i int, qr *queueRunner) {
			defer wg.Done()
			errs[i] = qr.serve(ctx)
			if r.opts.Hosted && errs[i] == nil && !qr.hostedSubmitted {
				errs[i] = errors.New("hosted run exited without submitting a deliverable")
			}
		}(i, qr)
	}

	// The daemon's one periodic loop. It is started after the queue runners
	// exist and before they are waited on, so that r.qrs is complete before
	// anything reads it — and skipped under --dry-run, which exists to claim
	// nothing and say what is waiting, not to open a second conversation with
	// Elk about the machine.
	if len(r.qrs) > 0 && !r.opts.DryRun && !r.opts.TelemetryOff {
		go r.telemetryTick(inner)
	}

	// The sleep watch, and the beat that follows a wake (sleep.go). After
	// r.qrs is complete for the same reason as the tick.
	if r.sleep != nil {
		go r.sleep.Run(inner)
		if len(r.qrs) > 0 && !r.opts.DryRun {
			go r.beatAfterSleep(inner)
		}
	}

	wg.Wait()
	r.extraWG.Wait()
	if r.isDraining() {
		return ErrRestartForUpgrade
	}
	return errors.Join(errs...)
}

func (r *Runner) newQueueRunner(q config.Queue) (*queueRunner, error) {
	return r.newQueueRunnerFrom(r.opts.Config, q)
}

func (r *Runner) newQueueRunnerFrom(cfg config.Config, q config.Queue) (*queueRunner, error) {
	ws := cfg.WorkspaceFor(q)
	if ws == "" {
		return nil, errors.New("no workspace — set `workspace` in the config or re-enrol")
	}
	var token string
	var err error
	if r.opts.Hosted {
		token = os.Getenv("REIN_ELK_TOKEN")
	} else {
		token, err = r.opts.Store.Get(ws, q.Name)
	}
	if err != nil {
		return nil, fmt.Errorf("no stored token: %w — run `rein enrol`", err)
	}
	client, err := r.opts.NewClient(cfg.Elk.MCPURL, token)
	if err != nil {
		return nil, err
	}
	mode := adapter.PermissionMode(q.PermissionModeOrDefault())
	if !mode.Valid() {
		return nil, fmt.Errorf("permission_mode %q is not one of read_only, ask, accept_edits, full", mode)
	}
	host := r.host.ForQueue(cfg, q)
	// The Wrangler's routing capability is reserved for the opt-in, even if
	// the environment lists it. On the wire it is still `pm` — Elk's
	// api_set_pm_executor checks that name and declared_capabilities persists
	// it — and `wrangler`, which is no capability at all, is never declared.
	delete(host.how, "pm")
	delete(host.how, "wrangler")
	delete(host.how, "production")
	// The per-run MCP allow-list: what every run on this queue is handed, and
	// the `mcp:<name>` it declares for each, resolved together (mcp.go). It
	// includes the Elk run connector on the queue's own token when the adapter
	// can take it (ark:rein#112).
	var mcp mcpAllowList
	if a, ok := adapter.Lookup(q.AgentKind); ok {
		mcp = resolveMCP(cfg, q, a)
		mcp.addRunConnector(cfg.Elk.MCPURL, a)
		if q.IsWrangler() && !mcp.connector {
			// No run connector here, so a Wrangler queue's `mcp:elk` is its
			// owner's connector and a cycle's alone (config.Validate keeps
			// a Wrangler queue's own allow-list empty).
			mcp = mcpAllowList{declared: []string{"mcp:elk"}, skipped: mcp.skipped}
		}
	}
	if q.IsWrangler() {
		// Declared for routing; granted per run, to Wrangler cycles only
		// (drive.go, wranglerCycle). `mcp:elk` is the opt-in's only where the
		// queue has no run connector of its own: with one, every run holds
		// an elk server, the cycle's being the owner's.
		host = host.withExtra(wranglerOptIn, "pm")
		if !mcp.connector {
			host = host.withExtra(wranglerOptIn, "mcp:elk")
		}
		if q.Production {
			// The owner's consent to ship to production. It rides every
			// heartbeat, so deleting the config line withdraws it (elk
			// docs/milestones/wrangler-production.md).
			host = host.withExtra(wranglerOptIn, "production")
		}
	}
	if q.Scoped() {
		// What a scoped queue's runs actually hold: no vault, no stray
		// credential names, and each name in its map (secrets.go).
		host = host.scopedTo(q)
	}
	qr := &queueRunner{r: r, q: q, workspace: ws, elk: client, elkToken: token, mode: mode, host: host, mcp: mcp,
		parallel: r.parallelFor(q), driveEnded: make(chan struct{}, 1), bound: cfg, boundSet: true}
	if len(qr.mcp.declared) > 0 {
		qr.host = qr.host.withExtra("config.toml mcp_servers, this queue", qr.mcp.declared...)
	}
	if r.opts.Hosted {
		qr.redact.Store(secretenv.NewRedactor(hosted.Values()))
	} else {
		qr.loadSubscription()
	}
	return qr, nil
}

// queueRunner serves one queue.
//
// By default the serve loop drives as many runs as the machine's slots allow.
// A queue that sets `parallel = 1`, a machine whose ceiling is one, and
// --once, --dry-run and a hosted container drive one run at a time, on this
// goroutine, which is what lets the current run's event log live in a field.
// Two things run beside the loop, each on a fork of this struct that owns one
// run's mutable fields and shares the machine (the gate, the Elk client, the
// subscription):
//
//   - a run that has been submitted and is waiting on Elk's review
//     (review_detach.go, ark:rein#65), so the loop can claim the queue's next
//     run — a Wrangler cycle behind a build under review, in particular;
//   - every run past the one this goroutine would drive, when the queue may
//     drive more than one (parallel.go): the loop claims, hands the run to a
//     fork, and goes back to claiming while fewer than that many are being driven.
//
// A fork's owner is the queue's own runner, the one the loop and the heartbeat
// read. What belongs to the queue rather than to a run is kept there.
type queueRunner struct {
	// Session costs belong to one run and follow its review continuation.
	sessionCosts map[string]float64
	// onCost, when set, is called each time Elk accepts usage that carried
	// cost. A review's revision sets it to save the checkpoint
	// (review_detach.go), so after a hard kill the checkpoint's cost map is
	// what Elk received: neither behind it nor ahead of it.
	onCost func()
	// yieldWhy is why claimAndDrive stopped short of claiming for this
	// machine's GitHub job, for noteClaimOutcome to keep on the beat.
	yieldWhy string

	// trace is the current run's place in its task's trace (tasktrace.go).
	// Nil when spans are off. Set at the claim; a review continuation takes
	// its run's with it.
	trace *runTrace
	// lookForHeld makes the next claim take back any run Elk already holds
	// for this queue (claim_retry.go). Set at startup and whenever a claim
	// may have landed without its reply; cleared by a clear answer that
	// listed nothing left to take back. Only the serve goroutine touches it.
	lookForHeld bool

	// started is set once Elk has recorded anything this runner said on the
	// current run, which is what turns Elk's hold into a running claim.
	// handedBack is set once the run was handed back (handback.go).
	started    atomic.Bool
	handedBack bool
	// declined is the runs this queue was handed and left unstarted because
	// their repository folder cannot be read, and declineWhy the reason the
	// last claim gave (repo_access.go, ark:rein#172). Serve goroutine only.
	declined        map[string]time.Time
	declineWhy      string
	declineAt       time.Time
	hostedSubmitted bool
	hostedDeadline  time.Time
	r               *Runner
	q               config.Queue
	workspace       string
	elk             *elk.Client
	// elkToken is the queue's own run-scoped token, the one elk claims and
	// reports with. A run that gets the Elk run connector holds it too, in
	// its environment (ark:rein#112); it is redacted from every run's log.
	elkToken string
	mode     adapter.PermissionMode
	host     *HostCapabilities

	// live is the session being driven right now, registered so `rein attach`
	// can reach it, and nil between runs.
	live *liveSession

	// reconnect is a person's Reconnect from the Elk app, waiting for the next
	// moment between runs (reconnect.go).
	reconnect reconnectState

	// settingsSeen is the last Elk-app settings this queue acted on, so one
	// that cannot be applied is logged once, not on every beat.
	settingsSeen string

	// human is what a person did to the current run through `rein attach`,
	// accumulated across attachments and across a stall restart's two
	// sessions. Guarded because the control plane's goroutine writes it.
	human   human
	humanMu sync.Mutex

	// unsent is the task comments Elk delivered in a reply that no session
	// has taken yet. Elk advances its cursor on every reply, so these are
	// the only copy: watch hands them to the session at its next receipt,
	// a revision prompt carries them, and the run's end logs what is left.
	// Guarded because renewAfterSleep reports from its own goroutine.
	unsent   []string
	unsentMu sync.Mutex

	// replyOpened is when a person's message last went into the session:
	// for replyWindow after it, the agent's text is sent as it comes.
	replyOpened time.Time

	// log is the current run's event log, and logStatus is how the run will
	// be recorded as having ended. Both are set by drive and cleared by it.
	// A nil log is a working no-op — see [runlog.Writer].
	log           *runlog.Writer
	logStatus     runlog.Status
	resultSummary string

	// tel is this queue's fleet reading state, and lastReplyShape is what Elk
	// last said back. Both are guarded because the telemetry tick reads and
	// writes them from a goroutine that is not the one driving the run — see
	// telemetry.go.
	telMu          sync.Mutex
	tel            queueTelemetry
	lastReplyShape string
	preflightState string
	loginBlocked   bool
	// setupCheckedAt is when this queue last ran its own setup check
	// ([queueRunner.checkAgentSetup]), guarded by telMu like the state.
	setupCheckedAt time.Time
	// elkModel is the model and effort Elk last set for this queue, which
	// win over config.toml's (modelchoice.go), guarded by telMu.
	elkModel elkModelState

	// sub is this queue's subscription headroom: the last reading, carried
	// forward, and whether the queue is holding off claiming because the
	// subscription has none left. See subscription.go.
	sub subscription

	// mcp is this queue's per-run MCP allow-list, resolved at startup. See
	// mcp.go.
	mcp mcpAllowList

	// redact is the current run's secret redactor — nil between runs and for
	// a queue with no secrets map (secrets.go). Atomic because the control
	// plane's goroutine logs through logf while the run's goroutine sets it.
	redact atomic.Pointer[secretenv.Redactor]

	// slot is the concurrency slot the current run holds — nil between runs,
	// and released (but still set) while Elk's review pass has the run
	// (drive.go, retakeSlot). Like log, it lives in a field because each
	// queueRunner, the queue's own or a fork, drives one run at a time.
	slot *slotHold

	// lent and lentAt are a Wrangler queue lending its place at the front of
	// the line (claimPriority): set when a claim made at Wrangler priority
	// turned out to be a build, cleared once any later claim on the machine
	// has had a slot. Only this queue's own goroutine touches them.
	lent   bool
	lentAt uint64

	// claimErr is the last claim failure, as reported, and when it was
	// logged — so a queue Elk keeps refusing (a parked agent, a database
	// timing out) says so once a lease rather than on every poll.
	claimErr   string
	claimErrAt time.Time

	// reviews is the wait for review continuations this queue handed off
	// (review_detach.go). serve waits on it as it exits, so a shutdown still
	// finishes the wait it interrupted and --once still sees the revision.
	reviews sync.WaitGroup

	// reviewing is the run ids those continuations still hold. reviewMu
	// guards it. A claim of one of them is not driven a second time.
	reviewMu  sync.Mutex
	reviewing map[string]reviewHeld

	// reviewParent, when set, is the queue runner this one was forked from
	// to finish a review. handedRunID is that run. Telemetry the fleet reads
	// lives on the parent; the fork forwards while the parent is still
	// showing this run.
	reviewParent *queueRunner
	handedRunID  string
	keepReview   bool // shutdown leaves the pending review and its worktree intact

	// subOwner, when set, is the queue whose subscription this fork shares.
	// A revision that learns the window is spent has to stop the queue that
	// claims, which is the parent.
	subOwner *queueRunner

	// owner, when set, is the queue's own runner, and this one is a fork that
	// drives one run for it: a review continuation or a parallel run
	// (parallel.go). See [queueRunner.root].
	owner *queueRunner

	// parallel is how many runs this queue's loop may have being driven at
	// once: config.toml's `parallel`, never more than the machine's slot
	// ceiling, and 1 under --once and in a hosted container (parallel.go).
	parallel int

	// driving is the runs this queue handed to a fork and is still driving,
	// by run id; drives waits for them as serve exits; driveEnded wakes the
	// loop when one finishes. Only a queue with parallel > 1 uses them.
	// drivingMu guards driving.
	drivingMu  sync.Mutex
	driving    []drivenRun
	drives     sync.WaitGroup
	driveEnded chan struct{}

	// claimsPaused is set the moment a config edit replaces this queue's
	// settings, so the loop claims nothing more on the old ones. pending is
	// what it takes once its own run has finished. removed asks the loop to
	// return. applying keeps two goroutines from installing the same edit.
	claimsPaused atomic.Bool
	applying     atomic.Bool
	removed      atomic.Bool
	// claiming is set from the pause check until claimAndDrive returns, so a
	// config edit does not swap this queue's settings under a claim that has
	// no run id yet.
	claiming  atomic.Bool
	pendingMu sync.Mutex
	pending   *queuePending
	// bound is the config this queue resolves repositories and the run
	// connector against. It changes only when this queue takes an edit, so
	// another queue's in-flight run does not delay it and a revert does not
	// mix fields from two files.
	bound    config.Config
	boundSet bool
}

// config is the snapshot this queue is serving. Before the first edit it is
// the config the process started with.
func (qr *queueRunner) config() config.Config {
	if qr.boundSet {
		return qr.bound
	}
	return qr.r.opts.Config
}

// logf writes one line to the daemon's log, through the current run's
// redactor: an error a session surfaces can carry the agent's own output.
func (qr *queueRunner) logf(format string, args ...any) {
	line := fmt.Sprintf(qr.r.opts.Config.QueueLabel(qr.q)+": "+format, args...)
	qr.r.logf("%s", qr.redactString(line))
}

func (qr *queueRunner) serve(ctx context.Context) error {
	// A review wait handed off the loop has to finish before serve returns:
	// --once must wait for Elk, and shutdown must finish persisting its
	// pending review. Between claims the loop does not wait.
	defer qr.reviews.Wait()
	// Declared after, so it runs first: a parallel run still being driven
	// may yet hand its own review wait to the group above (parallel.go).
	defer qr.drives.Wait()
	if !qr.r.opts.Hosted {
		qr.checkAgentSetup(ctx)
	}
	qr.logf("serving %s in %q, permission mode %s, landing policy %s",
		qr.q.AgentKind, qr.workspace, qr.mode, qr.q.LandOrDefault())
	if listings, err := qr.elk.ExecutorListings(ctx, qr.workspace); err == nil {
		for _, n := range listings {
			if strings.EqualFold(n.Queue, qr.q.Name) && n.Display != "" && !strings.EqualFold(n.Display, qr.q.Name) {
				qr.logf("known to Elk as %s (%s)", n.Display, qr.q.Name)
				break
			}
		}
	}
	qr.logModelChoice(true)
	qr.logf("host capabilities: %s", strings.Join(qr.host.Describe(), ", "))
	if !qr.q.Scoped() && !qr.r.opts.Hosted {
		if names := qr.passEnv(len(qr.mcp.servers) > 0); len(names) > 0 {
			qr.logf("environment: system variables plus %s", strings.Join(names, ", "))
		} else {
			qr.logf("environment: system variables only")
		}
	}
	if len(qr.mcp.servers) > 0 {
		names := make([]string, 0, len(qr.mcp.servers))
		for _, c := range qr.mcp.declared {
			names = append(names, strings.TrimPrefix(c, "mcp:"))
		}
		qr.logf("MCP servers every run gets: %s", strings.Join(names, ", "))
	}
	for _, s := range qr.mcp.skipped {
		qr.logf("MCP server left out: %s", s)
	}
	if qr.q.Scoped() && !qr.r.opts.Hosted {
		names := secretNames(qr.q)
		if len(names) == 0 {
			qr.logf("scoped secrets: none — runs get no credentials from this machine")
		} else {
			qr.logf("scoped secrets, read from the keychain at each run: %s", strings.Join(names, ", "))
		}
	}
	if qr.q.IsWrangler() {
		qr.logf("Wrangler queue: its claims take the next free slot on this machine ahead of build claims")
	}
	qr.logf("%s", qr.parallelLine())

	if qr.r.opts.DryRun {
		return qr.dryRun(ctx)
	}

	qr.resumeReviews(ctx)
	// And this queue's builds, which a restart leaves running (build.go).
	qr.resumeBuilds(ctx)
	// Before the first claim: runs an earlier Rein here was driving when it
	// died go back to Elk now, not when their lease lapses (handback.go).
	qr.handBackDead(ctx)
	// A runner starting up may hold runs from a process that died, and a
	// run whose claim reply was lost is held the same way (claim_retry.go).
	// Not a hosted container: it starts fresh for one run, and a run its queue
	// holds is another container's, live, not this one's to take.
	qr.lookForHeld = !qr.r.opts.Hosted

	// The zero value makes the first poll claim whatever the depth says. A
	// runner starting up is a runner that may just have crashed, and its own
	// stranded runs are the ones it should sweep first.
	var lastClaim time.Time

	// -1 so the first heartbeat always says something: a service's log has to
	// show it came up, not only that it did not fall over.
	lastDepth, lastDepthLog := -1, time.Time{}

	// heldLogged is the hold last reported as "not claiming", so a held queue
	// says so once per hold rather than on every poll.
	var heldLogged time.Time

	// repoBlockLogged is the unreadable-repository reason last logged, so it
	// is written once and again only when it changes or clears.
	var repoBlockLogged string

	for {
		// Headroom before the beat, so the beat carries it: an adapter that
		// can read its subscription window without a turn does so here, when
		// the reading is due (subscription.go). The others carry forward what
		// their last run saw.
		select {
		case <-qr.r.upgradeDone:
			return nil
		default:
		}
		if exit, err := qr.applyConfigChange(); err != nil {
			qr.logf("config: not applied yet: %v", err)
		} else if exit || qr.removed.Load() {
			qr.logf("this queue was taken out of the config; stopping")
			return nil
		}
		if !qr.r.opts.Hosted {
			qr.refreshHeadroom(ctx)
		}

		// The heartbeat is the poll. It is what puts this queue in
		// `list_executors` as online — Elk does not itself refuse to hand
		// work to a queue it thinks is offline, but the router and the people
		// dispatching read that view — and its reply carries the queue depth,
		// which means one call answers both "am I visible" and "is there
		// anything".
		depth, known := qr.heartbeat(ctx)
		// Here and nowhere else: this loop holds no run at this point. A
		// queue driving runs beside the loop waits until they are finished.
		busy := qr.drivingCount()
		if busy == 0 {
			qr.applyReconnect(ctx)
		}

		// Say so in the log. A daemon that writes three lines at startup and
		// then nothing for a week is indistinguishable from a daemon that
		// died, and under the service the log is the only window there is.
		// Every poll would be 120 lines an hour per queue, so: whenever the
		// answer changes, and otherwise once a lease.
		if known && (depth != lastDepth || time.Since(lastDepthLog) >= LeaseDuration) {
			qr.logf("online — %d waiting", depth)
			lastDepth, lastDepthLog = depth, time.Now()
		}
		if known && depth == 0 {
			// Nothing is waiting, so there is nothing to explain.
			qr.setWaiting("")
		}

		// But the depth does not answer the whole question. Elk's
		// `queue_depth` counts `status='queued'` rows only, while
		// `claim_run`'s CAS also reclaims a `running` row whose lease has
		// lapsed (elk-mcp/index.ts:935). So depth == 0 means "nothing NEW to
		// do", not "nothing to do" — and the gap between those two is exactly
		// the state a crashed or killed runner leaves behind.
		//
		// Gating on depth alone was therefore blindest precisely when
		// recovery mattered most: `--once` exited 0 without asking, while two
		// runs sat `running` with half-hour-old leases
		// (ark:rein#23 (01M182VPNT1X9E1JA60MRQ9BXS)). So:
		//
		//   - `--once` always asks. Someone requesting one run wants the
		//     question put to the server, not answered from a counter that
		//     cannot see half the answer.
		//   - the loop asks anyway once a lease has passed since it last did.
		//     One extra round trip per queue per 15 minutes, bounded and
		//     cheap, and the only thing that recovers a lapsed run.
		sweepDue := time.Since(lastClaim) >= qr.reclaimInterval()
		// A claim that may have landed without its reply leaves a run held
		// for this queue that the depth does not count (it is not waiting),
		// so the loop asks again rather than waiting a lease for the sweep
		// (Elk #1772).
		wantClaim := qr.r.opts.Once || !known || depth > 0 || sweepDue || qr.lookForHeld

		// Back off while the subscription is exhausted (ark:rein#40). Every
		// run claimed now would start an agent that fails on its first
		// request; not claiming leaves the work queued for when the window
		// resets — or for another agent, once Elk's router reads the
		// `exhausted_until` this queue reports on every beat. The sweep for
		// lapsed runs is skipped too: recovering a stranded run onto a spent
		// subscription only fails it.
		until, reason, held := qr.holding()
		if held && wantClaim {
			if !until.Equal(heldLogged) {
				qr.logf("not claiming until %s: %s", until.UTC().Format(time.RFC3339), reason)
				heldLogged = until
			}
			wantClaim = false
			// exhausted_until and exhausted_reason already say why, on
			// every beat; a second sentence would only disagree with them.
			qr.setWaiting("")
		}

		qr.telMu.Lock()
		loginRequired := qr.loginBlocked
		qr.telMu.Unlock()
		if loginRequired {
			wantClaim = false
			qr.setWaiting("not claiming: agent authentication required")
		}

		// A repository folder this process may not read would stop every
		// run it claimed before the agent started. Leave them queued for
		// another agent and say why, once in the log and on every beat
		// (repo_access.go, ark:rein#172).
		if wantClaim && !qr.r.opts.Hosted {
			block := repoAccessBlock(qr.config(), qr.q)
			if block != "" {
				wantClaim = false
				qr.setWaiting(block)
				if block != repoBlockLogged {
					qr.logf("%s", block)
				}
			} else if repoBlockLogged != "" {
				qr.logf("the repository folder can be read again; claiming")
			}
			repoBlockLogged = block
		}

		// This machine's GitHub Actions jobs come first (yield.go): no claim
		// while one waits for its runner, or while GitHub cannot be asked.
		if wantClaim && qr.r.yield != nil {
			if why := qr.r.yield.hold(ctx); why != "" {
				wantClaim = false
				qr.setWaiting(why)
			}
		}

		// What the queue allows, as distinct from what the machine can
		// afford: a queue already driving as many runs as its `parallel`
		// says claims nothing more, whatever slots are free (parallel.go).
		if wantClaim && busy > 0 {
			if why := qr.parallelHold(busy); why != "" {
				wantClaim = false
				if (!known || depth > 0) && qr.setWaiting(why) {
					qr.logf("%s", why)
				}
			}
		}

		var (
			claimed bool
			err     error
		)
		if wantClaim && qr.removed.Load() {
			qr.setWaiting("not claiming: this queue was taken out of the config")
		} else if wantClaim && qr.claimsPaused.Load() {
			qr.setWaiting("not claiming: this queue's settings changed, and it waits until its current run finishes")
		}
		if wantClaim && qr.r.isDraining() && (!known || depth > 0) {
			qr.setWaiting("not claiming: a newer Rein is installed, and this one restarts into it " +
				"once the runs it holds are finished")
		}
		if wantClaim && !qr.r.isDraining() && !qr.removed.Load() {
			// Mark the claim before the pause is read again. A config edit
			// that lands in this gap then sees a claim in progress and does
			// not treat the queue as idle, and a pause that landed first
			// stops the claim.
			qr.claiming.Store(true)
			if qr.claimsPaused.Load() {
				qr.claiming.Store(false)
			} else {
				lastClaim = time.Now()
				var clear string
				claimed, clear, err = qr.claimAndDrive(ctx)
				qr.claiming.Store(false)
				if ctx.Err() == nil {
					qr.noteClaimOutcome(claimed, clear, err, depth, known)
				}
			}
		}
		if qr.r.opts.Once {
			if !held && !claimed && err == nil && ctx.Err() == nil {
				// Say it. Otherwise the log just ends, and an operator cannot
				// tell "asked, and the queue was empty" from "never asked".
				qr.logf("nothing waiting to claim")
			}
			return err
		}
		wait := qr.r.jitter(qr.r.opts.PollInterval)
		if claimed {
			// Work was just done; ask again straight away rather than
			// sleeping through a queue that may still be full.
			wait = 0
		}
		select {
		case <-ctx.Done():
			return nil
		case <-qr.r.upgradeDone:
			return nil
		case <-qr.driveEnded:
			// A run this queue was driving beside the loop has finished, so
			// there may be room under `parallel` again: ask now.
		case <-time.After(wait):
		}
	}
}

// dryRun reports what is waiting without claiming any of it. The heartbeat
// reply carries the queue depth, which is why it can answer at all.
func (qr *queueRunner) dryRun(ctx context.Context) error {
	hb, err := qr.elk.HeartbeatExecutor(ctx, qr.heartbeatRequest())
	if err != nil {
		if errors.As(err, new(*elk.UnknownToolError)) {
			qr.logf("dry run: this Elk has no heartbeat_executor, and asking any other way would claim work")
			return nil
		}
		return err
	}
	qr.logf("dry run: %d waiting", hb.Waiting)
	return nil
}

// reclaimInterval is how long the loop will trust an empty queue before
// claiming anyway, to sweep up runs left `running` by a dead runner.
func (qr *queueRunner) reclaimInterval() time.Duration {
	if d := qr.r.opts.ReclaimInterval; d > 0 {
		return d
	}
	return LeaseDuration
}

func (qr *queueRunner) heartbeatRequest() elk.HeartbeatRequest {
	req := elk.HeartbeatRequest{
		Workspace: qr.workspace,
		Queue:     qr.q.Name,
		HostID:    qr.r.opts.Config.MachineID,
		AgentKind: qr.q.AgentKind,
	}
	// Both namespaces. Elk's declared_capabilities is advisory input to Pace —
	// "so Elk avoids handing you work you cannot do" — and a packet's
	// requirements are drawn from both, so declaring only the runtime half
	// would tell Pace nothing about the half that varies between machines.
	if a, ok := adapter.Lookup(qr.q.AgentKind); ok {
		req.DeclaredCapabilities = DeclaredCapabilities(a.Manifest(), qr.host)
	} else {
		req.DeclaredCapabilities = qr.host.Names()
	}
	// Never over Elk's cap: without it the app hands the person the new connection.
	if !qr.r.opts.Hosted && len(req.DeclaredCapabilities) < MaxDeclaredCapabilities {
		req.DeclaredCapabilities = append(req.DeclaredCapabilities, CapabilityReconnect)
	}
	// The fleet reading rides every beat, from whichever clock sent it. It is
	// free here — the call is happening anyway — and never costs the beat: Elk
	// counts the machine alive whether or not it could store the reading.
	if !qr.r.opts.TelemetryOff {
		req.Telemetry = qr.telemetry()
	}
	return req
}

// heartbeat marks the machine online and reports how many runs are waiting.
//
// known is false when Elk did not answer with a depth — the tool is not
// deployed, or the call failed — and the caller then claims unconditionally
// rather than treating silence as an empty queue. It never fails the loop: a
// blip must not stop a runner that can still claim and report.
func (qr *queueRunner) heartbeat(ctx context.Context) (depth int, known bool) {
	// A queue whose agent setup failed looks again first, so that this beat
	// carries what it finds (telemetry.go, ark:rein#94).
	qr.recheckSetup(ctx)
	hb, err := qr.elk.HeartbeatExecutor(ctx, qr.heartbeatRequest())
	switch {
	case err == nil:
		qr.noteBeat()
		qr.noteHeartbeatReply(hb.Text)
		qr.absorbElkModel(hb)
		qr.applySettings(ctx, hb.Settings)
		qr.noteReconnect(hb)
		return hb.Waiting, true
	case ctx.Err() != nil:
	case errors.As(err, new(*elk.UnknownToolError)):
		// Expected against an Elk that has not shipped it yet.
	default:
		qr.logf("heartbeat: %v", err)
	}
	return 0, false
}

// noteHeartbeatReply logs Elk's answer the first time it says something new.
//
// A reading Elk could not store comes back as a NOTE IN THE REPLY rather than
// as an error — the beat must always stay open — so reading what the server
// said is the only way to find out that telemetry is being refused. Rein does
// not try to recognise the wording, which would go stale the moment Elk
// rephrased it; it prints the sentence and lets a person read it.
//
// The dedupe is on the reply with its numbers blanked, because the only thing
// that changes in an ordinary reply is the queue depth, and a runner that
// logged the same sentence twice a minute for a week would have drowned the
// one line that mattered.
func (qr *queueRunner) noteHeartbeatReply(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	shape := digitsRE.ReplaceAllString(text, "#")
	qr.telMu.Lock()
	changed := shape != qr.lastReplyShape
	qr.lastReplyShape = shape
	qr.telMu.Unlock()
	if changed {
		qr.logf("heartbeat: %s", collapseLines(text))
	}
}

// digitsRE blanks the numbers in a heartbeat reply so that a changing queue
// depth does not read as a changing message.
var digitsRE = regexp.MustCompile(`\d+`)

// collapseLines puts a multi-line reply on one log line.
func collapseLines(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// claimAndDrive takes the concurrency slot BEFORE claiming, not after.
// Claiming first and then queueing for a slot would hold a lease Rein is not
// yet working, and a lease held without a report lapses in fifteen minutes.
//
// The slot is granted against live headroom rather than a fixed count, and in
// order (slotgate.go): a Wrangler queue's claim goes ahead of every build
// claim, so waiting here can mean "the machine cannot afford another run yet",
// "every slot is taken", or "a Wrangler cycle is next". Which one is reported to
// Elk on the queue's beat while it waits (ark:rein#59).
//
// clear is Elk's own sentence when claim_run handed nothing over, so the serve
// loop can tell a heartbeat that counted waiting work it could not claim.
func (qr *queueRunner) claimAndDrive(ctx context.Context) (claimed bool, clear string, err error) {
	// Waiting for headroom is not an in-flight run. Drain cancels only
	// this wait, never the context passed to a claimed run.
	gateCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-gateCtx.Done():
		case <-qr.r.upgradeStarted:
			cancel()
		}
	}()
	prio := qr.claimPriority()
	logged := false
	hold, ok := qr.r.gate.enter(gateCtx, slotRequest{queue: qr.r.opts.Config.QueueLabel(qr.q), prio: prio}, func(reason string) {
		qr.setWaiting(reason)
		if !logged {
			qr.logf("%s", reason)
			logged = true
		}
	})
	if !ok {
		return false, "", nil
	}
	qr.slot = hold
	// handed is set when the run, its slot and its place in the drain count
	// go to a fork that drives it beside this loop (parallel.go).
	handed := false
	defer func() {
		if !handed {
			qr.releaseSlot()
		}
	}()
	if logged {
		// The slot wait is over. Any other reason stands until the claim
		// says something new (noteClaimOutcome).
		qr.setWaiting("")
	}
	if hold.waited >= time.Minute {
		qr.logf("a slot is free after %s waiting", span(hold.waited))
	}
	if qr.parallel > 1 && qr.stoppedClaiming() {
		// A run driven beside this loop found, while the claim stood in line,
		// that the queue must stop: the agent needs signing in, or the
		// subscription is spent. The loop's own checks ran before the wait.
		return false, "", nil
	}
	if !qr.r.beginClaim() {
		return false, "", nil
	}
	defer func() {
		if !handed {
			qr.r.endClaim()
		}
	}()

	// Asked again here, on a fresh reading: a GitHub job may have turned up
	// while the claim stood in line for a slot (yield.go).
	if qr.r.yield != nil {
		if why := qr.r.yield.holdFresh(ctx); why != "" {
			qr.yieldWhy = why
			return false, "", nil
		}
	}

	var wo *elk.WorkOrder
	for tries := 0; ; tries++ {
		wo, err = qr.claimRun(ctx)
		switch {
		case errors.Is(err, elk.ErrNoWork):
			return false, strings.TrimPrefix(err.Error(), elk.ErrNoWork.Error()+": "), nil
		case err != nil:
			return false, "", fmt.Errorf("claim: %w", err)
		}
		if !qr.declineUnreadable(wo) {
			break
		}
		// The declined run is held for a minute, so asking again hands over
		// the next one, if any, rather than leaving it behind this one.
		if tries >= maxDeclinesPerClaim {
			return false, "", nil
		}
	}
	if qr.alreadyReviewing(wo.RunID) {
		// This queue already holds the run, on the review continuation. Driving
		// it again would be a second agent in the same worktree. The claim is
		// ours either way; the slot taken to ask goes back with the return.
		qr.logf("run %s is already with Elk's review on this queue; not starting it again", wo.RunID)
		return false, "", nil
	}
	if qr.alreadyDriving(wo.RunID) {
		// The same, for a run a fork of this queue is driving right now.
		qr.logf("run %s is already being driven on this queue; not starting it again", wo.RunID)
		return false, "", nil
	}
	// A claim only holds the run for a minute. Acknowledge receipt before
	// preflight or worktree setup can consume that hold, but only after the
	// unreadable-repository guard: declined runs must receive no scoped call.
	ackBody := "Starting run: Rein received the work order; checking the machine and preparing the worktree."
	if wo.Build != nil {
		ackBody = "Setting up the build." // the builder reads it; it never names Rein
	}
	ack, ackErr := qr.elk.ReportProgress(ctx, elk.Progress{RunID: wo.RunID, Kind: elk.ProgressTool, Body: ackBody})
	if ackErr != nil {
		qr.logf("run %s: claim acknowledgement: %v", wo.RunID, ackErr)
		ack = nil
	}
	hold.setRun(wo.RunID)
	qr.traceClaim(wo)
	qr.setWaiting("")
	for _, n := range wo.Notices {
		qr.logf("workspace notice: %s", n)
	}
	if wo.Rehanded {
		qr.logf("took back run %s, which Elk already held for this queue — %s", wo.RunID, firstLine(wo.Direction))
	} else {
		qr.logf("claimed run %s — %s", wo.RunID, firstLine(wo.Direction))
	}
	if prio == prioWrangler && !wranglerCycle(qr.q, wo.RequiredCapabilities) {
		// The front of the line was spent on a build. Lend it back until
		// another claim on this machine has had a slot, so a queue that is
		// both the Wrangler and a busy build queue cannot take every turn.
		qr.lent, qr.lentAt = true, hold.grant
		qr.logf("run %s is not a Wrangler cycle; %s", wo.RunID, qr.lentLine())
	}
	if qr.parallel > 1 {
		handed = true
		qr.driveBeside(ctx, wo, hold, ack)
		return true, "", nil
	}
	if err := qr.drive(ctx, wo, ack); err != nil && !errors.Is(err, errYielded) {
		return true, "", err
	}
	return true, "", nil
}

// lentLine says what lending the front of the line means for this queue's
// next claim. On a machine serving one queue there is no other queue to go
// first, and the line used to say there was.
func (qr *queueRunner) lentLine() string {
	if len(qr.r.queues) < 2 {
		return "this queue's next claim stands in line as an ordinary claim, not at the front. " +
			"No other queue is served on this machine, so only a run of its own that Elk's review sent back can go ahead of it"
	}
	return "this queue's next claim stands in line as an ordinary claim, so another queue's waiting claim can go first"
}

// claimPriority is where this queue's next claim stands in line for a slot
// (ark:rein#60).
//
// A Wrangler queue goes first. That is decided by the QUEUE, not the run,
// because the run is not known until it is claimed — Elk's claim_run hands
// over the next run on a queue and the heartbeat says only how many there are
// — and mac-claude is both Elk Scout's Wrangler and an ordinary Claude build
// queue. So a Wrangler queue's place at the front can be spent on a build.
// When it is, the queue lends it back: its next claim stands in line like any
// build until some other claim has been granted a slot, and then it is first
// again. At worst a Wrangler queue that is also a busy build queue takes every
// other turn; it never takes every turn.
//
// The alternative ark:rein#60 offered — a slot kept free for Wrangler cycles
// even at headroom one — was not taken for the same reason: the run that slot
// claimed could be a build, and a build in a slot the machine was measured not
// to afford is the 2026-08-20 freeze.
func (qr *queueRunner) claimPriority() slotPriority {
	if !qr.q.IsWrangler() {
		return prioBuild
	}
	if qr.lent && qr.r.gate.grantCount() > qr.lentAt {
		qr.lent = false
	}
	if qr.lent {
		return prioBuild
	}
	return prioWrangler
}

// releaseSlot gives back whatever slot the current run holds. Safe when the
// slot was already given back for a review wait.
func (qr *queueRunner) releaseSlot() {
	qr.slot.release()
	qr.slot = nil
}

// noteClaimOutcome records why work Elk counted on this queue was not
// started, so it rides the next beat instead of going unsaid (ark:rein#59).
//
// Three outcomes need a sentence. A claim that failed: Elk refused it (a
// parked agent says so in its own words) or could not be reached. And a claim
// that came back empty while the heartbeat had just counted runs waiting —
// the shape of the 2026-10-06 report, where a queue said "2 waiting" for hours
// while claiming other, newer work. Claim ORDER within a queue is Elk's:
// Rein never names a run, it asks claim_run for the queue's next one, and Elk
// hands over the oldest group first. When the count and the claim disagree,
// Rein cannot see which runs were passed over, but it can say that some were.
func (qr *queueRunner) noteClaimOutcome(claimed bool, clear string, err error, depth int, known bool) {
	if why := qr.yieldWhy; why != "" {
		// The claim stopped short for this machine's GitHub job.
		qr.yieldWhy = ""
		qr.setWaiting(why)
		return
	}
	switch {
	case err != nil:
		why := claimFailure(err)
		if why != qr.claimErr || time.Since(qr.claimErrAt) >= LeaseDuration {
			// The local log keeps the whole error; Elk gets the safe sentence.
			qr.logf("%v", err)
			qr.claimErr, qr.claimErrAt = why, time.Now()
		}
		qr.setWaiting(why)
		return
	case qr.claimErr != "":
		qr.logf("claim_run is answering again")
		qr.claimErr = ""
	}
	// Elk still counts a declined run as waiting, so its reason stands
	// until a run is claimed or a lease passes with none declined.
	if !claimed && qr.declineWhy != "" && time.Since(qr.declineAt) < LeaseDuration {
		qr.setWaiting(qr.declineWhy)
		return
	}
	qr.declineWhy = ""
	if !claimed && clear != "" && known && depth > 0 {
		why := fmt.Sprintf("Elk's heartbeat counted %d waiting on this queue, but claim_run handed none over: %s",
			depth, clear)
		if qr.setWaiting(why) {
			qr.logf("%s", why)
		}
		return
	}
	qr.setWaiting("")
}

// claimFailure is a claim error as a sentence Elk may be shown.
//
// Only words Elk itself wrote, or Rein's own, ever leave the machine: a
// transport error carries the connector URL, and the connector URL carries the
// queue's token. The full error still goes to the local log.
func claimFailure(err error) string {
	var (
		tier   *elk.TierRefusalError
		unread *elk.UnreadClaimReplyError
		tool   *elk.ToolError
		rpc    *elk.RPCError
		hErr   *elk.HTTPError
	)
	switch {
	case elk.ClaimMayHaveLanded(err):
		return "claim_run gave no answer in time and may have claimed a run; Rein asks again: " +
			clip(claimTimeoutReason(err), 300)
	case errors.As(err, &tier):
		return fmt.Sprintf("claim_run refused this queue's token: it is %s, and claim_run needs %s — re-enrol the queue",
			tier.Held, tier.Required)
	case errors.As(err, &unread):
		// Elk was reached and answered; saying otherwise sends whoever
		// reads the queue looking for a network fault that is not there.
		return "claim_run answered something Rein could not read: " + clip(firstLine(unread.Text), 300)
	case errors.As(err, &tool):
		return "claim_run refused: " + clip(firstLine(tool.Text), 300)
	case errors.As(err, &rpc):
		return fmt.Sprintf("claim_run failed: Elk answered error %d: %s", rpc.Code, clip(firstLine(rpc.Message), 200))
	case errors.As(err, &hErr):
		return "claim_run failed: Elk answered " + hErr.Status
	case errors.As(err, new(*elk.UnknownToolError)):
		return "claim_run is not offered by this Elk"
	}
	return "claim_run failed: Elk could not be reached"
}

// clip shortens s to at most n bytes for a one-line reason, on a rune
// boundary, marking the cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
