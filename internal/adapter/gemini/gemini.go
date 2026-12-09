// Package gemini drives Gemini CLI (`gemini`) for a gemini queue.
//
// # The person's own Gemini CLI, on their own key
//
// Casey's rulings, 2026-11-11 (Elk #1755): Rein starts the Gemini CLI already
// installed on the person's computer, set up as it already is, the way it
// starts Codex and Claude Code. Elk installs nothing and adds no key step. And
// Rein drives it only on the person's own Google AI Studio or Google Cloud
// key, which Google allows; it never drives a personal Google sign-in, in any
// form. Antigravity is never started: it is a place a person adds Elk's
// connector, not a worker.
//
// So a run uses the person's own key setup: their settings' choice of the key
// sign-in (`gemini-api-key`) or Vertex AI (`vertex-ai`), or their own
// `.env`, under a private home (home.go) that carries nothing else of theirs.
// A choice of a Google sign-in is never carried into a run, and the files that
// hold one are never linked.
//
// # A stored key, if there is one
//
// Someone whose program runs on a Google key keeps it in their own shell, which
// a Rein service never sees, and the daemon's environment never passes
// GEMINI_API_KEY down (internal/secretenv). So a key stored for Rein —
// `rein secret set GEMINI_API_KEY`, the keychain on a Mac — is handed to this
// adapter alone in [adapter.RunSpec.ProviderKey] and set on its own child
// process. It is optional and never asked for.
//
// # Not set up
//
// A Gemini CLI with no key setup is not run: Preflight and Start refuse it as
// [NotSetUpLine], which reaches Elk as agent_login, the way an expired Claude
// Code sign-in does. A session that nevertheless asks for a Google sign-in is
// stopped at once and fails the same way: nobody is there to finish it, and
// Rein never would.
package gemini

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/keyring"
	"github.com/elk-work/rein/internal/secretenv"
)

// Kind is the agent kind this adapter registers under.
const Kind = "gemini"

// Binary is the executable the adapter drives: Gemini CLI.
const Binary = "gemini"

// KeyName is the variable Gemini CLI reads a Google key from, and the
// optional stored secret's name in Rein's store.
const KeyName = "GEMINI_API_KEY"

// KeyService is the keychain service a stored key lives under — the Elk app's
// managed secrets, runner.ManagedSecretService, which this package cannot
// import. A runner test holds the two equal.
const KeyService = "elk-secret"

// GeminiCLIName is what a person reads for Gemini CLI.
const GeminiCLIName = "Gemini CLI"

// NotSetUpLine is the one line a person reads when Gemini CLI is not
// installed, or not set up on a key, on this computer.
const NotSetUpLine = "Set up Gemini CLI on this computer with your own Google AI Studio or Google Cloud key first."

func init() { adapter.MustRegister(New()) }

// Adapter drives Gemini CLI. Safe for concurrent use.
type Adapter struct {
	binary string

	// Items reads a stored key for Preflight. Nil opens this machine's store
	// the way the run loop does (keyring.OpenItems, REIN_KEYRING).
	Items keyring.ItemReader

	// RealHome is the person's own Gemini CLI home, the folder holding
	// `.gemini`. Empty is $GEMINI_CLI_HOME, else the user's home folder. Set
	// by tests.
	RealHome string

	// Root is where the adapter keeps each run's private Gemini CLI home.
	// Empty is <Rein's config dir>/gemini.
	Root string
}

// New returns the Gemini adapter.
func New() *Adapter { return &Adapter{binary: Binary} }

// Name implements [adapter.Adapter].
func (a *Adapter) Name() string { return Kind }

// Manifest implements [adapter.Adapter].
func (a *Adapter) Manifest() adapter.Manifest { return geminiCLIManifest() }

// geminiCLIManifest is Gemini CLI's manifest.
//
// Checked over ACP against Gemini CLI 0.30.0 on darwin/arm64, 2026-12-08,
// against a local stand-in for the Gemini API (docs/adapter-gemini.md).
func geminiCLIManifest() adapter.Manifest {
	return adapter.Manifest{
		Kind:   Kind,
		Binary: Binary,
		Capabilities: map[adapter.Capability]adapter.Support{
			adapter.CapGit:              adapter.SupportYes,
			adapter.CapWorktree:         adapter.SupportPartial,
			adapter.CapFileEdit:         adapter.SupportYes,
			adapter.CapShell:            adapter.SupportYes,
			adapter.CapMCP:              adapter.SupportYes,
			adapter.CapResume:           adapter.SupportNo,
			adapter.CapStructuredEvents: adapter.SupportYes,
			adapter.CapApprovals:        adapter.SupportYes,
			adapter.CapSteer:            adapter.SupportNo,
		},
		// Windows since ark:rein#151: the same program from npm (gemini.cmd),
		// the same settings and environment; a run is killed by process tree.
		Platforms: []adapter.Platform{adapter.AnyArch("darwin"), adapter.AnyArch("linux"), adapter.AnyArch("windows")},
		Notes: "Runs on the person's own Gemini CLI, on their own Google AI Studio or Google " +
			"Cloud key, never a personal Google sign-in (Casey, 2026-11-11). Driven over ACP " +
			"(`--experimental-acp`, docs/adapter-gemini.md). approvals is `yes`: " +
			"in `--approval-mode default`, with an ask rule in the private home, edits and shell " +
			"commands reach Rein as session/request_permission, so live builds run in that mode " +
			"and ask the person; a live build starts only on a Gemini CLI whose asks were probed " +
			"(0.30.0, 0.73.0) and in a repository whose .gemini/settings.json cannot turn asks off; " +
			"read_only is `--approval-mode plan` (measured: write_file denied by policy) and a " +
			"one-turn full run is `--approval-mode yolo`. resume is `no`: Gemini CLI 0.30.0 " +
			"replays history after session/load answers, into the next turn, and each run's " +
			"private home is removed at its end. Token usage comes from Gemini CLI's own record " +
			"of the session in the private home. mcp is `yes` for allow-listed servers, through the private home's settings; " +
			"the Elk run connector is not offered, as for Codex and Grok. worktree is `partial`: " +
			"in full mode the agent can reach outside the worktree.",
	}
}

// ---------------------------------------------------------------- errors ---

func notInstalled() error {
	return fmt.Errorf("%w: Gemini CLI (`gemini`) is not installed on this computer. %s (%w)",
		adapter.ErrPreflight, NotSetUpLine, exec.ErrNotFound)
}

// ------------------------------------------------------------- preflight ---

// Preflight implements [adapter.Adapter]: Gemini CLI is installed, answers,
// and is set up on a key (keyAuth). "Set up" is presence-only: Gemini CLI has
// no command that checks a key without sending a prompt, so a key Google
// refuses surfaces as the run's own error.
func (a *Adapter) Preflight(ctx context.Context) error {
	bin, err := a.resolveBinary()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Env = secretenv.Filter(os.Environ())
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("%w: `gemini --version` failed (%v): %s", adapter.ErrPreflight, err, firstLine(text))
	}
	if text == "" {
		return fmt.Errorf("%w: `gemini --version` printed nothing", adapter.ErrPreflight)
	}
	if _, err := keyAuth(a.realGeminiDir(), a.storedKey() != ""); err != nil {
		return err
	}
	return nil
}

// storedKey reads a key stored for Rein, for Preflight. None, or one that
// cannot be read, is "": a key is optional.
func (a *Adapter) storedKey() string {
	items := a.Items
	if items == nil {
		dir, err := config.Dir()
		if err != nil {
			return ""
		}
		if items, err = keyring.OpenItems(dir); err != nil {
			return ""
		}
	}
	v, err := items.ReadItem(KeyService, KeyName)
	if err != nil {
		return ""
	}
	if v = strings.TrimSpace(v); len(v) < secretenv.MinValueLen {
		return ""
	}
	return v
}

func (a *Adapter) resolveBinary() (string, error) {
	bin := a.binary
	if bin == "" {
		bin = Binary
	}
	if path, err := exec.LookPath(bin); err == nil {
		return path, nil
	}
	// Homebrew's prefix, or npm's on Windows, for a service started outside
	// a login shell.
	if bin == Binary {
		for _, p := range fallbackGeminiPaths() {
			if info, err := os.Stat(p); err == nil && !info.IsDir() && (runtime.GOOS == "windows" || info.Mode()&0o111 != 0) {
				return p, nil
			}
		}
	}
	return "", notInstalled()
}

func fallbackGeminiPaths() []string {
	if runtime.GOOS != "windows" {
		return []string{"/opt/homebrew/bin/gemini", "/usr/local/bin/gemini"}
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		// npm install -g puts its shims in %APPDATA%\npm.
		return []string{filepath.Join(appData, "npm", "gemini.cmd")}
	}
	return nil
}

func (a *Adapter) root() (string, error) {
	if a.Root != "" {
		return a.Root, nil
	}
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, Kind), nil
}

// ----------------------------------------------------------------- start ---

// approvalMode maps Rein's mode onto Gemini CLI's (docs/adapter-gemini.md,
// "Permissions"). A live build always runs in `default`, where every edit and
// shell command reaches Rein as an ask, so a push asks the person; never in
// `yolo`. A read_only build stays in `plan`, where nothing asks.
func approvalMode(m adapter.PermissionMode, live bool) (string, error) {
	switch {
	case m == adapter.PermissionReadOnly:
		// Measured over ACP: write_file "denied by policy", no ask, no file;
		// a shell command, no ask either.
		return "plan", nil
	case live || m == adapter.PermissionAsk:
		return "default", nil
	case m == adapter.PermissionFull:
		return "yolo", nil
	}
	return "", fmt.Errorf("%w: permission mode %q has no Gemini CLI mapping", adapter.ErrNotSupported, string(m))
}

// buildArgs is the command line. Neither the prompt nor the key is on it: the
// prompt goes over ACP.
func buildArgs(spec adapter.RunSpec) ([]string, error) {
	mode, err := approvalMode(spec.PermissionMode, spec.Live)
	if err != nil {
		return nil, err
	}
	// No --skip-trust: Gemini CLI 0.30.0 refuses it as an unknown argument.
	// GEMINI_CLI_TRUST_WORKSPACE trusts the worktree instead (home.go).
	args := []string{"--experimental-acp", "--approval-mode", mode}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	return args, nil
}

// probedVersions are the Gemini CLI versions whose asks were probed over ACP
// for a live build (docs/adapter-gemini.md, "Probed versions"), oldest first.
var probedVersions = []string{"0.30.0", "0.73.0"}

// checkProbed refuses a live build on a Gemini CLI whose asks were not
// probed: a version that names no probed one, or none read, fails closed.
func checkProbed(version string) error {
	if slices.Contains(probedVersions, version) {
		return nil
	}
	have := "an unknown version of Gemini CLI"
	if version != "" {
		have = "Gemini CLI " + version
	}
	return &adapter.Refusal{Err: adapter.ErrNotSupported, Line: "This computer has " + have +
		", which has not been checked to ask you before it pushes or uploads, so the build did not start. " +
		"Install Gemini CLI " + probedVersions[len(probedVersions)-1] + " to build with it."}
}

// LiveSessions implements [adapter.LiveCapable]: asks reach Rein in the mode a
// live build runs in (approvalMode).
func (a *Adapter) LiveSessions() bool { return true }

// Start implements [adapter.Adapter].
func (a *Adapter) Start(ctx context.Context, spec adapter.RunSpec) (adapter.Session, error) {
	spec.AgentKind = Kind
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	// Not found, so a build that rested starts afresh: each run's private home
	// is removed with its session, and Gemini CLI 0.30.0's session/load replays
	// the history into the next turn (docs/adapter-gemini.md).
	if spec.ResumeID != "" {
		return nil, fmt.Errorf("%w: Gemini CLI keeps no session between runs, so %s cannot be resumed",
			adapter.ErrSessionNotFound, spec.ResumeID)
	}
	if err := adapter.CheckSupport(geminiCLIManifest(), spec); err != nil {
		return nil, err
	}
	// Hosted runs are Claude Code or Codex only, and no queue's environment
	// may carry a key of any vendor's, this one's included. A stored key
	// arrives in ProviderKey, which is not Env.
	if err := spec.CheckPlanEnv(); err != nil {
		return nil, err
	}
	if len(spec.AllowedTools) > 0 || len(spec.DeniedTools) > 0 {
		return nil, fmt.Errorf("%w: a Gemini CLI run takes no list of tools, so a run that narrows its tools cannot be honoured",
			adapter.ErrNotSupported)
	}
	// Optional: with none, Gemini CLI runs on its own key setup.
	key := strings.TrimSpace(spec.ProviderKey)
	if len(key) < secretenv.MinValueLen {
		key = ""
	}
	if err := checkArgs(spec); err != nil {
		return nil, err
	}
	// A repository's own Gemini settings outrank the private home's: they
	// may choose only a key, and carry nothing that could turn asks off.
	if err := checkWorkspaceAuth(spec.WorktreeDir); err != nil {
		return nil, err
	}
	if err := checkWorkspaceSettings(spec.WorktreeDir); err != nil {
		return nil, err
	}
	if err := checkWorkspaceEnv(spec.WorktreeDir); err != nil {
		return nil, err
	}
	// So do this computer's system settings.
	if err := checkSystemAuth(); err != nil {
		return nil, err
	}
	args, err := buildArgs(spec)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bin, err := a.resolveBinary()
	if err != nil {
		return nil, err
	}
	if spec.Live {
		if err := checkProbed(adapter.ReadProgramVersion(ctx, bin)); err != nil {
			return nil, err
		}
	}
	h, err := a.newHome(spec, key)
	if err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}
	s, err := a.startACP(ctx, spec, bin, args, h, key)
	if err != nil {
		h.remove()
		return nil, err
	}
	return s, nil
}

// argPattern is what a model or effort may look like on a command line. On
// Windows, Gemini CLI is an npm shim run through cmd.exe, which does not
// escape special characters, and the model comes from Elk's settings.
var argPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)

func checkArgs(spec adapter.RunSpec) error {
	for name, v := range map[string]string{"model": spec.Model, "effort": spec.Effort} {
		if v != "" && (len(v) > 128 || !argPattern.MatchString(v)) {
			return fmt.Errorf("%w: the %s %q is not a name Gemini CLI takes", adapter.ErrNotSupported, name, v)
		}
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// ProgramVersion implements [adapter.ProgramVersioner]: Gemini CLI's version
// with its name, "0.64.0 (Gemini CLI)".
func (a *Adapter) ProgramVersion(ctx context.Context) string {
	v := adapter.ReadProgramVersion(ctx, mustPath(a.resolveBinary()))
	if v == "" {
		return ""
	}
	return v + " (" + GeminiCLIName + ")"
}

func mustPath(p string, err error) string {
	if err != nil {
		return ""
	}
	return p
}
