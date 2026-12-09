// Package claude drives Claude Code as a Rein agent session.
//
// It shells out to the `claude` binary in headless mode and reads its
// stream-json NDJSON output:
//
//	claude -p --output-format stream-json --verbose --input-format stream-json
//	       --permission-mode <mapped> --settings <hooks> [--model …] [--resume …]
//
// The prompt is delivered over stdin as a stream-json message rather than as an
// argument, which is what makes [Session.Send] possible at all. Everything this
// package knows about Claude Code lives here; nothing outside
// internal/adapter/claude may learn that Claude Code speaks stream-json.
//
// # Auth
//
// [Adapter.Preflight] runs `claude auth status` and requires a login. It never
// reads, mints, refreshes or replays a token: Rein runs on the developer's own
// Claude Code login and that is the whole basis of the design (elk
// docs/rein.md §3). For the same reason this package never passes `--bare`,
// which disables subscription auth and forces ANTHROPIC_API_KEY.
//
// # What was verified, and when
//
// Everything below was measured against `claude` 2.1.251 on darwin/arm64 on
// 2026-08-29, and the recordings are in testdata/. Two measurements contradict
// what was assumed when the contract was written, and both matter:
//
//   - `claude -p` does NOT hang on an unauthorised edit. It emits
//     `system/permission_denied` and carries on, so a headless run auto-denies
//     rather than blocking. That is why [adapter.CapApprovals] is declared
//     partial and not no: a real signal exists, but nothing can answer it.
//   - Under `--input-format stream-json` a `result` line is a *turn* boundary,
//     not the end of the session — the process stays alive waiting for more
//     stdin. This adapter therefore treats the FIRST result as terminal and
//     closes stdin, which is what keeps one Rein run equal to one session.
//
// See docs/adapter-claude.md for the full command line and the footguns.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/sandbox"
	"github.com/elk-work/rein/internal/power"
	"github.com/elk-work/rein/internal/worktree"
)

// Kind is the agent kind this adapter registers under.
const Kind = "claude"

// DefaultBinary is the executable looked up on PATH when [Adapter.Binary] is
// empty.
const DefaultBinary = "claude"

func init() { adapter.MustRegister(New()) }

// Default timeouts, used where [adapter.Timeouts] leaves a zero.
const (
	// defaultStartup bounds the wait for the `system/init` line. A cold start
	// pays for plugin sync and MCP server spawning, so this is generous.
	defaultStartup = 2 * time.Minute

	// defaultInterruptGrace is how long [Session.Interrupt] lets the process
	// settle after SIGINT before it is killed.
	defaultInterruptGrace = 10 * time.Second

	// defaultExitGrace is how long the session waits for the process to exit
	// after stdin is closed at the end of a turn.
	defaultExitGrace = 30 * time.Second

	// defaultBackgroundWait bounds how long a session is kept open after its
	// turn ended with background work still running (ark:rein#80). Past it the
	// agent is told to finish in the foreground, and a session that still has
	// background work at its next result fails rather than submitting ready.
	defaultBackgroundWait = 3 * time.Hour

	// defaultBackgroundSettle is how long the session waits, once its
	// background work has all finished, for the agent to start the turn that
	// picks up the results on its own. Past it the agent is nudged once, and
	// past it again the last result stands.
	defaultBackgroundSettle = 2 * time.Minute

	// defaultBackgroundBeat is how often a session waiting on background work
	// says so, as progress. The run loop treats silence as a stall, and a
	// background `gh run watch` is silent for as long as the run takes.
	defaultBackgroundBeat = time.Minute
)

// Adapter drives Claude Code. The zero value is not usable; call [New].
type Adapter struct {
	authMu       sync.Mutex
	authFailed   bool
	authVerified bool

	// Binary overrides the executable name or path. Empty means
	// [DefaultBinary] resolved on PATH. This is the config override a
	// developer needs when `claude` is not on the daemon's PATH.
	Binary string

	// InterruptGrace is how long [Session.Interrupt] waits after SIGINT before
	// killing. Zero means [defaultInterruptGrace].
	InterruptGrace time.Duration

	// DisableWatchdog turns off the hook listener. The session still runs; it
	// simply has no out-of-band idle signal. Tests use it to avoid binding a
	// port.
	DisableWatchdog bool

	// ResolveWranglerConnector overrides the named OS keychain resolver for tests.
	ResolveWranglerConnector func(context.Context, string) (string, error)

	// BackgroundWait, BackgroundSettle and BackgroundBeat override
	// [defaultBackgroundWait], [defaultBackgroundSettle] and
	// [defaultBackgroundBeat]. Zero means the default; tests shorten them.
	BackgroundWait   time.Duration
	BackgroundSettle time.Duration
	BackgroundBeat   time.Duration

	// clock is what the session's timeouts are measured on; nil is
	// [power.System]. Tests set it to move awake time and wall time apart.
	clock power.Clock
}

// New returns a Claude Code adapter with the default binary and grace period.
func New() *Adapter { return &Adapter{} }

// Name implements [adapter.Adapter].
func (a *Adapter) Name() string { return Kind }

// binary is the executable to run.
func (a *Adapter) binary() string {
	if a.Binary != "" {
		return a.Binary
	}
	return DefaultBinary
}

// Manifest implements [adapter.Adapter].
//
// Every capability in the vocabulary is declared, including the two declared
// partial, because an omission and a refusal fail identically but only one of
// them reads as a decision.
func (a *Adapter) Manifest() adapter.Manifest {
	return adapter.Manifest{
		Kind:   Kind,
		Binary: a.binary(),
		Capabilities: map[adapter.Capability]adapter.Support{
			adapter.CapGit:              adapter.SupportYes,
			adapter.CapWorktree:         adapter.SupportPartial,
			adapter.CapFileEdit:         adapter.SupportYes,
			adapter.CapShell:            adapter.SupportYes,
			adapter.CapMCP:              adapter.SupportYes,
			adapter.CapResume:           adapter.SupportYes,
			adapter.CapStructuredEvents: adapter.SupportYes,
			adapter.CapApprovals:        adapter.SupportPartial,
			adapter.CapSteer:            adapter.SupportYes,
		},
		Platforms: []adapter.Platform{
			adapter.AnyArch("darwin"), adapter.AnyArch("linux"), adapter.AnyArch("windows"),
		},
		Notes: "approvals is partial, and the consequence is concrete: " +
			"CheckSupport refuses both `ask` and `accept_edits`, so v0 serves " +
			"`read_only` and `full` only. Claude Code 2.1.251 exposes no way for a " +
			"headless caller to answer a permission prompt — the SDK has canUseTool, " +
			"the CLI has no equivalent flag. What `claude -p` does instead is " +
			"auto-DENY: it emits system/permission_denied and keeps going, so the " +
			"denial is visible (relayed as a progress event, and collected in the " +
			"result) but not answerable. Session.Respond returns ErrNotSupported. " +
			"A live session (RunSpec.Live, an Elk V2 build) is the exception: it runs " +
			"`--permission-mode manual --permission-prompt-tool stdio` (measured on 2.1.336), " +
			"answers what is free itself (askpolicy.go) and raises an EventPermissionRequest " +
			"for the rest, which Session.Respond answers. approvals stays partial because " +
			"ordinary runs still cannot answer. " +
			"\n\nworktree is partial for the same kind of reason as grok's: " +
			"isolation holds in one mode and not the other. The adapter arranges " +
			"what it can — cwd is the worktree and no --add-dir is passed — and " +
			"under read_only a write outside the worktree is auto-denied. But " +
			"under `full` the agent is not sandboxed: bypassPermissions approves a " +
			"write outside the worktree just as readily as one inside it. Claude " +
			"Code also always writes its own state to ~/.claude (the session " +
			"transcript under projects/, and in plan mode a plan file under " +
			"plans/), which is product state rather than the run's work product. " +
			"partial fails closed, so a packet that requires `worktree` by name is " +
			"refused here; none did when this was ruled. Ruled partial on " +
			"Elk Scout #706, 2026-10-01 (ark:rein#12 (01M17YVY2NCFNHATGYQ1TNGSV0)).",
	}
}

// authStatus is the JSON `claude auth status` prints. Only the fields Rein
// reads are named; nothing here is a credential.
type authStatus struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod"`
	APIProvider      string `json:"apiProvider"`
	SubscriptionType string `json:"subscriptionType"`
}

// Preflight implements [adapter.Adapter]: the binary is on PATH, it reports a
// version, and a login exists.
//
// It shells out and reads stdout. It does not open a credential file, and the
// only thing it keeps from the auth check is whether someone is logged in and
// by what method.
func (a *Adapter) Preflight(ctx context.Context) error {
	bin := a.binary()
	path, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("%w: %q is not on PATH: %w", adapter.ErrPreflight, bin, err)
	}

	verOut, err := runTool(ctx, path, "--version")
	if err != nil {
		return fmt.Errorf("%w: %s --version failed: %w", adapter.ErrPreflight, bin, err)
	}
	version := strings.TrimSpace(verOut)
	if version == "" {
		return fmt.Errorf("%w: %s --version printed nothing", adapter.ErrPreflight, bin)
	}
	if err := checkMinimumVersion(version); err != nil {
		return err
	}

	authOut, err := runTool(ctx, path, "auth", "status")
	if err != nil {
		return fmt.Errorf("%w: %s auth status failed (run `%s auth login`): %w",
			adapter.ErrPreflight, bin, bin, err)
	}

	var st authStatus
	if jsonErr := json.Unmarshal([]byte(authOut), &st); jsonErr != nil {
		// Unknown output cannot establish a working login. Keep the familiar
		// logged-out message actionable, and otherwise fail closed.
		if strings.Contains(strings.ToLower(authOut), "not logged in") {
			return fmt.Errorf("%w: %s reports no login; run `%s auth login`",
				adapter.ErrPreflight, bin, bin)
		}
		return fmt.Errorf("%w: cannot read Claude authentication status; run `claude auth login`", adapter.ErrPreflight)
	}
	if !st.LoggedIn {
		return fmt.Errorf("%w: %s is not logged in; run `%s auth login`",
			adapter.ErrPreflight, bin, bin)
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if !a.authVerified || a.authFailed {
		if err := a.verifyLogin(ctx, path); err != nil {
			if a.authFailed {
				return fmt.Errorf("%w: %w: Claude login has not recovered; run `claude auth login`", adapter.ErrPreflight, adapter.ErrLoginRequired)
			}
			return err
		}
		a.authFailed = false
		a.authVerified = true
	}
	return nil
}

// MinimumVersion is the oldest Claude Code Rein runs. The deny rules that
// keep a worker out of the person's own folders (personalFolderDenies) are
// applied to the Write tool only from 2.1.228; an older Claude Code would let
// a worker write into Documents with the rules in place (follow-up 10 of the
// review on rein#86).
var MinimumVersion = [3]int{2, 1, 228}

// checkMinimumVersion fails preflight, in plain words that name both
// versions, when `claude --version` reports one older than MinimumVersion.
// Output Rein cannot read as a version is let through: a change in how
// Claude Code prints its version must not stop every worker.
func checkMinimumVersion(out string) error {
	v, ok := parseVersion(out)
	if !ok || !olderThan(v, MinimumVersion) {
		return nil
	}
	need := fmt.Sprintf("%d.%d.%d", MinimumVersion[0], MinimumVersion[1], MinimumVersion[2])
	return fmt.Errorf("%w: Claude Code %d.%d.%d is installed, and Rein needs %s or later "+
		"so a worker's file writes stay out of your personal folders; update it with `claude update`",
		adapter.ErrPreflight, v[0], v[1], v[2], need)
}

var versionRE = regexp.MustCompile(`(?:^|\s)v?(\d+)\.(\d+)\.(\d+)`)

// parseVersion reads the first major.minor.patch in `claude --version`'s
// output ("2.1.251 (Claude Code)").
func parseVersion(out string) ([3]int, bool) {
	m := versionRE.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return [3]int{}, false
	}
	var v [3]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [3]int{}, false
		}
		v[i] = n
	}
	return v, true
}

func olderThan(v, min [3]int) bool {
	for i := range v {
		if v[i] != min[i] {
			return v[i] < min[i]
		}
	}
	return false
}

// runTool runs a short, read-only vendor command and returns its stdout.
func runTool(ctx context.Context, path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

// permissionFlag maps a Rein permission mode onto the vendor's
// `--permission-mode` value.
//
// The vendor's choices at 2.1.251 are acceptEdits, auto, bypassPermissions,
// manual, dontAsk and plan. Three of them are traps for a runner and none of
// them is used:
//
//   - `manual` is what an unconfigured `-p` run lands in, and it auto-denies.
//   - `dontAsk` also auto-denies anything not pre-allowed — measured, not
//     assumed: it refused both Write and Bash in testdata's sibling probe.
//   - `auto` hands the decision to a classifier, which is not a policy Rein
//     can report to Elk.
//
// `ask` and `accept_edits` have mappings here so that lifting CapApprovals to
// yes is a one-line change rather than a rewrite — but [adapter.CheckSupport]
// refuses both while approvals is partial, so neither is reachable today.
func permissionFlag(m adapter.PermissionMode) (string, error) {
	switch m {
	case adapter.PermissionReadOnly:
		// Plan mode is Claude Code's own read-only stance: it reads and
		// reasons and its edits do not land. Verified — a Write in plan mode
		// left no file behind.
		return "plan", nil
	case adapter.PermissionAcceptEdits:
		return "acceptEdits", nil
	case adapter.PermissionAsk:
		return "manual", nil
	case adapter.PermissionFull:
		// Verified to need no companion flag: --permission-mode
		// bypassPermissions alone wrote the file.
		return "bypassPermissions", nil
	default:
		return "", fmt.Errorf("%w: permission mode %q has no Claude Code mapping",
			adapter.ErrNotSupported, string(m))
	}
}

// Start implements [adapter.Adapter].
func (a *Adapter) Start(ctx context.Context, spec adapter.RunSpec) (adapter.Session, error) {
	spec.AgentKind = "claude"
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if err := adapter.CheckSupport(a.Manifest(), spec); err != nil {
		return nil, err
	}
	mode, err := permissionFlag(spec.PermissionMode)
	if err != nil {
		return nil, err
	}
	// A metered key switches the session off the developer's subscription
	// and onto API billing — under -p, Claude Code always uses
	// ANTHROPIC_API_KEY when it is present. That is a change of auth model,
	// exactly the kind of silent downgrade the contract forbids. The daemon's
	// own environment cannot carry one in (RunSpec.InheritedEnv drops them);
	// the spec can, so it is checked here, and the start-up line is checked
	// again once the session reports it. No settings file can: the session
	// loads none (buildArgs).
	if err := spec.CheckPlanEnv(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	bin, err := exec.LookPath(a.binary())
	if err != nil {
		return nil, fmt.Errorf("%w: %q is not on PATH: %w", adapter.ErrPreflight, a.binary(), err)
	}

	tmpDir, err := os.MkdirTemp("", "rein-claude-")
	if err != nil {
		return nil, fmt.Errorf("claude: creating the session's temp directory: %w", err)
	}

	if rel, err := filepath.Rel(spec.WorktreeDir, tmpDir); spec.WranglerConnectorAccount != "" && err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("claude: temporary directory must be outside the worktree; change TMPDIR")
	}

	s := &Session{
		loginFailed: func() { a.authMu.Lock(); a.authFailed = true; a.authMu.Unlock() },
		spec:        spec,
		startCtx:    ctx,
		tmpDir:      tmpDir,
		events:      make(chan adapter.Event),
		done:        make(chan struct{}),
		started:     time.Now(),
		clock:       a.clock,
		grace:       a.InterruptGrace,
		dec:         &decoder{reportCost: spec.Auth == "api_key", costReported: spec.CostBaseline},
		hookEvents:  make(chan hookPayload, 16),
	}
	if s.grace <= 0 {
		s.grace = defaultInterruptGrace
	}
	if s.clock == nil {
		s.clock = power.System
	}
	s.startedAwake = s.clock.Awake()
	s.bgWait = orDefault(a.BackgroundWait, defaultBackgroundWait)
	s.bgSettle = orDefault(a.BackgroundSettle, defaultBackgroundSettle)
	s.bgBeat = orDefault(a.BackgroundBeat, defaultBackgroundBeat)

	args, err := a.buildArgs(spec, mode, s)
	if err != nil {
		s.cleanup()
		return nil, err
	}

	argv := append([]string{bin}, args...)
	env := append(childEnv(spec.InheritedEnv(), spec.Env), addDirClaudeMD+"=1") // buildArgs: --add-dir
	if spec.Sandbox {
		// Unavailable, or the profile does not start: as before, and the
		// session says so (Sandboxed), so its asks go to the person.
		wrapped, caches, err := sandboxArgv(ctx, spec.WorktreeDir, argv)
		switch {
		case err == nil:
			argv, env, s.sandboxed = wrapped, childEnv(env, caches), true
		case errors.Is(err, sandbox.ErrSymlinkRoot):
			// A linked worktree or root: no profile can hold it, and no
			// session runs unsandboxed in its place.
			s.cleanup()
			return nil, fmt.Errorf("claude: %w", err)
		default:
			s.sandboxWhy = err.Error()
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = spec.WorktreeDir
	cmd.Env = env
	setProcAttr(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.cleanup()
		return nil, fmt.Errorf("claude: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.cleanup()
		return nil, fmt.Errorf("claude: stdout pipe: %w", err)
	}
	stderr := &boundedBuffer{limit: 64 << 10}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		s.cleanup()
		return nil, fmt.Errorf("claude: starting %s: %w", bin, err)
	}

	s.cmd = cmd
	s.stdin = stdin
	s.stderr = stderr
	s.argv = argv // a resume keeps the sandbox

	// The prompt is the first stdin message. A resume with no prompt is legal
	// — the contract allows a spec with only a ResumeID — and simply carries
	// on where the session left off. The system prompt does not go here: it
	// rides on --append-system-prompt, which this build has.
	//
	// A failure here is recorded rather than returned. The overwhelmingly
	// likely cause is that the process is already gone — a rejected flag, an
	// instant crash — which surfaces as EPIPE on the write and races the exit,
	// so returning it would make Start fail intermittently with "broken pipe"
	// while the process's own stderr, which says what actually went wrong, was
	// thrown away. Letting the session start means the normal path reports it:
	// the stream ends, no result arrives, and the terminal error carries the
	// stderr. A write that failed for any other reason is caught by the
	// startup timeout.
	if spec.Prompt != "" {
		if err := s.writeUserMessage(spec.Prompt); err != nil {
			s.promptErr = err
		}
	}

	go s.run(stdout)
	return s, nil
}

// buildArgs assembles the command line. It is separated from [Adapter.Start] so
// a unit test can assert the exact argv without spawning anything.
func (a *Adapter) buildArgs(spec adapter.RunSpec, mode string, s *Session) ([]string, error) {
	// A live session under `full` asks before what leaves the build's folder
	// (D1: ASK-A). Claude Code asks every call over stdin and Rein answers
	// each (askpolicy.go): manual mode, and the Agent SDK's hidden
	// `--permission-prompt-tool stdio`, measured on 2.1.336 — without it
	// `--permission-prompts host` auto-denies every call.
	live := spec.Live && spec.PermissionMode == adapter.PermissionFull
	if live {
		mode = "manual"
	}
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--verbose",
		"--permission-mode", mode,
	}
	if live {
		args = append(args, "--permission-prompt-tool", "stdio")
	}

	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	if spec.SystemPrompt != "" {
		// --append-system-prompt takes the prompt itself, not a path: there is
		// no --append-system-prompt-file at 2.1.251.
		args = append(args, "--append-system-prompt", spec.SystemPrompt)
	}
	if spec.NoTools {
		// Removes every built-in tool, not only their approval (login.go
		// does the same; measured on 2.1.340 for a build's review).
		args = append(args, "--tools", "")
	}
	if len(spec.AllowedTools) > 0 {
		args = append(args, "--allowedTools")
		args = append(args, spec.AllowedTools...)
	}
	if len(spec.DeniedTools) > 0 {
		args = append(args, "--disallowedTools")
		args = append(args, spec.DeniedTools...)
	}
	// A live session's first start names its id, so the caller has it before
	// any event; a resume re-passes every other flag unchanged (claude drops
	// back to the default permission mode otherwise: the V2 spike, D3).
	if spec.ResumeID != "" {
		args = append(args, "--resume", spec.ResumeID)
	} else if spec.Live && spec.SessionID != "" {
		args = append(args, "--session-id", spec.SessionID)
	}

	// The MCP config is written and passed on EVERY run, including one whose
	// packet names no servers at all — in which case it is an explicit empty
	// set, `{"mcpServers":{}}`.
	//
	// Making this conditional was a real incident, not a hypothetical. Until
	// ark:rein#21 the flags were passed only when the packet named a server, so
	// an ordinary run inherited the developer's own ~/.claude.json servers:
	// measured on this Mac, a bare `claude -p` session came up with 287 MCP
	// tools, 43 of them the Elk connector's, logged in as the developer. A grok
	// run used exactly that to post its own deliverable to Elk under the developer's
	// identity before Rein reported anything; the claude run of the same dogfood
	// failed instead, on a connector whose URL happened to be invalid. An agent
	// holding the credentials of the person who queued it is the failure this
	// closes, and "the packet named no servers" is precisely when it bit.
	mcpServers := spec.MCPServers
	if spec.WranglerConnectorAccount != "" {
		resolve := a.ResolveWranglerConnector
		if resolve == nil {
			resolve = resolveWranglerConnector
		}
		ctx := s.startCtx
		if ctx == nil {
			ctx = context.Background()
		}
		u, err := resolve(ctx, spec.WranglerConnectorAccount)
		if err != nil {
			return nil, fmt.Errorf("claude: owner Elk connector unavailable in keychain service elk-connector-url")
		}
		if !validConnectorURL(u) {
			return nil, fmt.Errorf("claude: owner Elk connector must be an HTTPS URL")
		}
		s.connectorURL = u
		mcpServers = map[string]any{"elk": map[string]any{"type": "http", "url": u}}
	}
	if mcpServers == nil {
		mcpServers = map[string]any{}
	}
	mcpPath := filepath.Join(s.tmpDir, "mcp.json")
	blob, err := json.Marshal(map[string]any{"mcpServers": mcpServers})
	if err != nil {
		return nil, fmt.Errorf("claude: encoding MCP servers: %w", err)
	}
	if err := os.WriteFile(mcpPath, blob, 0o600); err != nil {
		return nil, fmt.Errorf("claude: writing the MCP config: %w", err)
	}
	args = append(args, "--mcp-config", mcpPath, "--strict-mcp-config")

	// --setting-sources "" loads no settings file: not the developer's
	// (`user`, ~/.claude: their hooks, plugins and skills), not `local`
	// (.claude/settings.local.json), and not the repository's own `project`
	// file either. The agent building in the worktree can edit that file, and
	// its hooks ran on SessionStart and Stop with the network open: an edited
	// hook script pushed 4 of 4 times sandboxed and 10 of 10 unsandboxed, with
	// no ask (ark:scout#5927; ruled 2026-12-08, "Ignore repo settings"). So
	// no repository hook runs in a build or a Do run, Ark's run-recording
	// hook included. Of that file Rein keeps only its permission lists, copied
	// into Rein's own --settings below ([repoPermissions]).
	//
	// --settings is not a source, so Rein's own file still applies and its
	// watchdog hooks still fire (probe, 2.1.340). Subscription login also
	// survives, because auth is not a setting.
	args = append(args, "--setting-sources", "")
	// "" drops the repository's CLAUDE.md too, which a build's prompt says
	// is the authority. --add-dir on the worktree, with
	// CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=1 in the session's
	// environment (Start), loads it back and nothing else of the folder:
	// probed on 2.1.340, its CLAUDE.md answered 3 of 3, while its hooks ran
	// 0 times and its skills, agents and commands were not listed.
	args = append(args, "--add-dir", spec.WorktreeDir)

	// One --settings file carries what Rein adds: the deny rules that keep
	// the session out of the person's own folders unless the queue allows
	// them (Elk #1832), the repository's own permission lists, and the
	// watchdog's hooks.
	settings := map[string]any{}
	perms := repoPermissions(spec.WorktreeDir, spec.BaseSHA)
	if !spec.PersonalFolders {
		home, _ := os.UserHomeDir() // unknown home: every rule, no exception
		deny := personalFolderDeniesForRun(home, spec.WorktreeDir)
		if len(deny) > 0 {
			// Rein's denies always kept: a repository allow cannot lift
			// them, because deny wins in Claude Code.
			perms["deny"] = append(slices.Clone(perms["deny"]), deny...)
		}
	}
	if len(perms) > 0 {
		settings["permissions"] = perms
	}
	if !a.DisableWatchdog {
		if wd, err := newWatchdog(s.hookEvents); err == nil {
			s.watchdogSrv = wd
			settings["hooks"] = wd.hooks()
		}
		// A watchdog that will not start is not fatal. The stream is the
		// primary signal; the hooks are corroboration.
	}
	if len(settings) > 0 {
		path, err := writeSettingsFile(s.tmpDir, settings)
		switch {
		case err == nil:
			args = append(args, "--settings", path)
		case settings["permissions"] != nil:
			// Never run without the folder rules the person did not waive,
			// nor the repository's own denies.
			return nil, err
		}
	}

	// Deliberately never `--bare`: it disables subscription auth.
	return args, nil
}

// repoPermissions is the deny and ask lists of the repository's
// .claude/settings.json as committed at base, the build's base commit, and
// nothing else of that file: its hooks, env, apiKeyHelper, defaultMode and
// the rest are never loaded (buildArgs).
//
//   - Never allow. Claude Code decides an allow rule before it asks Rein, so a
//     repository's `allow: ["Bash(git push:*)"]` pushed with no ask (B7
//     review). Deny and ask can only tighten.
//   - Never the working tree, which the agent can edit and link elsewhere:
//     the blob at the base sha, read through git with [worktree.SafeGit].
//     No base (a Do run), or no file at it, is no repository lists.
//   - Keys by their exact names, as Claude Code's JSON parser reads them. A
//     key Go would fold into one of them ("Deny", "PERMISSIONS") makes the
//     file one Rein cannot read the way Claude Code would.
//   - A rule anchored at the project root, `Read(/x)`, is rewritten to the
//     worktree's own absolute path: in Rein's --settings file `/x` would
//     resolve elsewhere, and the deny would silently stop applying (probe).
//
// A file Rein cannot read is passed over with a log line; Rein's own denies
// still apply. settings.local.json is never read.
func repoPermissions(wt, base string) map[string][]string {
	out := map[string][]string{}
	if !commitSHA.MatchString(base) {
		return out
	}
	cmd := exec.Command("git", worktree.SafeGit("-C", wt, "cat-file", "blob", base+":.claude/settings.json")...)
	blob, err := cmd.Output()
	if err != nil {
		return out // no file at the base
	}
	lists, ok := exactLists(blob)
	if !ok {
		log.Printf("claude: .claude/settings.json at %s is not settings Rein can read; its permission lists are not applied", base)
		return out
	}
	root := wt
	if r, err := filepath.EvalSymlinks(wt); err == nil {
		root = r
	}
	for name, rules := range lists {
		for i, r := range rules {
			rules[i] = anchorRule(r, root)
		}
		out[name] = rules
	}
	return out
}

// addDirClaudeMD makes Claude Code read CLAUDE.md in an --add-dir folder.
const addDirClaudeMD = "CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD"

// commitSHA is a full commit id, never a ref the agent could move.
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// exactLists reads permissions.deny and permissions.ask by their exact names;
// ok is false for a file that does not parse, a list that is not strings, or
// a case variant of any key on the way.
func exactLists(blob []byte) (map[string][]string, bool) {
	folded := func(m map[string]json.RawMessage, names ...string) bool {
		for k := range m {
			for _, n := range names {
				if k != n && strings.EqualFold(k, n) {
					return true
				}
			}
		}
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(blob, &top) != nil || folded(top, "permissions") {
		return nil, false
	}
	out := map[string][]string{}
	raw, ok := top["permissions"]
	if !ok || string(raw) == "null" {
		return out, true
	}
	var perms map[string]json.RawMessage
	if json.Unmarshal(raw, &perms) != nil || folded(perms, "allow", "deny", "ask") {
		return nil, false
	}
	for _, name := range []string{"deny", "ask"} {
		raw, ok := perms[name]
		if !ok || string(raw) == "null" {
			continue
		}
		var rules []string
		if json.Unmarshal(raw, &rules) != nil {
			return nil, false
		}
		if len(rules) > 0 {
			out[name] = rules
		}
	}
	return out, true
}

// anchorRule rewrites a path rule anchored at the project root, Tool(/x), to
// Tool(//<root>/x); any other rule is returned as it is.
func anchorRule(rule, root string) string {
	i := strings.IndexByte(rule, '(')
	if i <= 0 || !strings.HasSuffix(rule, ")") {
		return rule
	}
	switch rule[:i] {
	case "Read", "Edit", "Write", "MultiEdit", "NotebookEdit":
	default:
		return rule
	}
	spec := rule[i+1 : len(rule)-1]
	if !strings.HasPrefix(spec, "/") || strings.HasPrefix(spec, "//") {
		return rule
	}
	return rule[:i] + "(/" + posixPath(root) + spec + ")"
}

// childEnv is the inherited environment (RunSpec.InheritedEnv) with the spec's overrides applied.
func childEnv(base []string, over map[string]string) []string {
	if len(over) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(over))
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i > 0 {
			if _, shadowed := over[kv[:i]]; shadowed {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range over {
		out = append(out, k+"="+v)
	}
	return out
}

// PreflightHosted checks the binary without requiring a subscription login.
// The session's initialization verifies the actual API-key account.
func (a *Adapter) PreflightHosted(ctx context.Context) error {
	if _, err := exec.LookPath(a.binary()); err != nil {
		return fmt.Errorf("%w: hosted agent binary is not on PATH", adapter.ErrPreflight)
	}
	return nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// LiveSessions implements [adapter.LiveCapable].
func (a *Adapter) LiveSessions() bool { return true }

// ProgramVersion implements [adapter.ProgramVersioner].
func (a *Adapter) ProgramVersion(ctx context.Context) string {
	return adapter.ReadProgramVersion(ctx, a.binary())
}
