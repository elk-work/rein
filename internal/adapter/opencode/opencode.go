// Package opencode drives OpenCode (`opencode acp`) for an Elk V2 build on
// the person's own provider keys: OpenRouter, OpenAI or Anthropic, read from
// this machine's keychain by the run loop and handed over in
// [adapter.RunSpec.ProviderKeys] (ark:rein#168). Live builds only.
//
// The wire, recorded against OpenCode 2.4.5 before this was written, is in
// docs/adapter-opencode.md and testdata/.
package opencode

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/sandbox"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/secretenv"
)

// Kind is the agent kind this adapter registers under.
const Kind = "opencode"

// Binary is the executable the adapter drives.
const Binary = "opencode"

// KeyService is the keychain service the person's provider keys live under:
// the Elk app's managed secrets, the same as Gemini's (gemini.KeyService).
const KeyService = "elk-secret"

// KeyNames is each provider's key, by the variable OpenCode reads it from and
// the secret's name in Rein's store (`rein secret set OPENROUTER_API_KEY`).
// The run loop reads the same table from internal/secretenv, which this
// package cannot be imported beside in its tests.
var KeyNames = secretenv.ProviderKeyNames

// providerNames is what a person reads for each provider.
var providerNames = map[string]string{"openrouter": "OpenRouter", "openai": "OpenAI", "anthropic": "Anthropic"}

// minVersion is the oldest OpenCode this adapter speaks to: 2.x answers
// session/new with configOptions and takes session/set_config_option, where
// 1.x answered with modes and models.
var minVersion = [3]int{2, 4, 5}

// defaultStartupTimeout bounds initialize, session/new or load, and the
// config options; MCP servers connect during session/new.
const defaultStartupTimeout = 90 * time.Second

func init() { adapter.MustRegister(New()) }

// Adapter drives OpenCode. Safe for concurrent use.
type Adapter struct {
	binary string

	// Root is where OpenCode keeps its state for Rein. Empty is
	// <Rein's config dir>/opencode. Set by tests.
	Root string

	// spawn starts `opencode acp`; a test swaps in a stand-in.
	spawn func(spec adapter.RunSpec, env []string, wrap func([]string) ([]string, map[string]string, error)) (*process, error)
}

// New returns the OpenCode adapter.
func New() *Adapter {
	a := &Adapter{binary: Binary}
	a.spawn = a.spawnProcess
	return a
}

// Name implements [adapter.Adapter].
func (a *Adapter) Name() string { return Kind }

// LiveSessions implements [adapter.LiveCapable].
func (a *Adapter) LiveSessions() bool { return true }

// Manifest implements [adapter.Adapter].
func (a *Adapter) Manifest() adapter.Manifest {
	return adapter.Manifest{
		Kind:   Kind,
		Binary: Binary,
		Capabilities: map[adapter.Capability]adapter.Support{
			adapter.CapGit:              adapter.SupportYes,
			adapter.CapWorktree:         adapter.SupportPartial,
			adapter.CapFileEdit:         adapter.SupportYes,
			adapter.CapShell:            adapter.SupportYes,
			adapter.CapMCP:              adapter.SupportYes,
			adapter.CapResume:           adapter.SupportYes,
			adapter.CapStructuredEvents: adapter.SupportYes,
			adapter.CapApprovals:        adapter.SupportPartial,
			adapter.CapSteer:            adapter.SupportNo,
		},
		Platforms: []adapter.Platform{adapter.AnyArch("darwin"), adapter.AnyArch("linux")},
		Notes: "Live builds only (RunSpec.Live, permission mode full), on the person's own " +
			"OpenRouter, OpenAI or Anthropic key. Every shell command and fetch asks over ACP; " +
			"the session answers what the live ask policy calls free and raises the rest as an " +
			"ask (install, network, push, delete, outside). approvals is partial because an " +
			"ordinary run is refused. An edit outside the worktree asks (external_directory, " +
			"recorded); worktree stays partial because OpenCode is not sandboxed and an edit " +
			"inside it, .git included, runs free. A build's first turn plans on the plan model " +
			"and then goes ahead on the do model, one turn to the run loop. steer is no: " +
			"a message sent mid-turn waits for the turn and runs as the next one. resume is " +
			"session/load, verified across a restart. Goals are OpenCode's own /goal, run under " +
			"a prompt; its checks are not reported, so only the time cap bounds a goal. A do " +
			"model changed mid-build runs from the next turn. Verified against OpenCode 2.4.5 " +
			"(docs/adapter-opencode.md).",
	}
}

// Preflight implements [adapter.Adapter]: the program is installed and new
// enough. Keys are per build and checked at Start.
func (a *Adapter) Preflight(ctx context.Context) error {
	bin, err := a.resolveBinary()
	if err != nil {
		return err
	}
	v := adapter.ReadProgramVersion(ctx, bin)
	if !versionOK(v) {
		return fmt.Errorf("%w: OpenCode %s is installed; builds need %d.%d.%d or later",
			adapter.ErrPreflight, orString(v, "of an unknown version"), minVersion[0], minVersion[1], minVersion[2])
	}
	return nil
}

var versionRE = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// versionOK reports whether text names a version at or above minVersion.
func versionOK(text string) bool {
	m := versionRE.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	for i := 0; i < 3; i++ {
		n, _ := strconv.Atoi(m[i+1])
		if n != minVersion[i] {
			return n > minVersion[i]
		}
	}
	return true
}

// resolveBinary prefers the pinned copy the app installs beside the
// config home, <root>/bin/opencode, over whatever is on PATH: a person's own
// OpenCode can be a version this adapter does not speak.
func (a *Adapter) resolveBinary() (string, error) {
	if root, err := a.root(); err == nil {
		pinned := filepath.Join(root, "bin", a.binary)
		if fi, err := os.Stat(pinned); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return pinned, nil
		}
	}
	path, err := exec.LookPath(a.binary)
	if err != nil {
		return "", fmt.Errorf("%w: %s is not on PATH; install OpenCode %d.%d.%d or later",
			adapter.ErrPreflight, a.binary, minVersion[0], minVersion[1], minVersion[2])
	}
	return path, nil
}

// root is OpenCode's home for Rein: a.Root, else <rein config dir>/opencode.
func (a *Adapter) root() (string, error) {
	if a.Root != "" {
		return a.Root, nil
	}
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "opencode"), nil
}

// ProgramVersion implements [adapter.ProgramVersioner].
func (a *Adapter) ProgramVersion(ctx context.Context) string {
	bin, err := a.resolveBinary()
	if err != nil {
		return ""
	}
	return adapter.ReadProgramVersion(ctx, bin)
}

// Start implements [adapter.Adapter].
func (a *Adapter) Start(ctx context.Context, spec adapter.RunSpec) (adapter.Session, error) {
	spec.AgentKind = Kind
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if err := adapter.CheckSupport(a.Manifest(), spec); err != nil {
		return nil, err
	}
	if err := spec.CheckPlanEnv(); err != nil {
		return nil, err
	}
	if !spec.Live || spec.PermissionMode != adapter.PermissionFull {
		return nil, fmt.Errorf("%w: opencode runs live builds in permission mode full only", adapter.ErrNotSupported)
	}
	if spec.Model == "" {
		return nil, fmt.Errorf("opencode: this build has no model")
	}
	if len(spec.AllowedTools) > 0 || spec.WranglerConnectorAccount != "" || spec.Timeouts.Total > 0 {
		return nil, fmt.Errorf("%w: opencode takes no tool allow-list, Wrangler connector or total timeout", adapter.ErrNotSupported)
	}
	keys, err := providerKeys(spec)
	if err != nil {
		return nil, err
	}
	servers, err := mcpServers(spec.MCPServers)
	if err != nil {
		return nil, err
	}
	root, err := a.root()
	if err != nil {
		return nil, fmt.Errorf("opencode: %w", err)
	}
	h, err := newHome(root, spec)
	if err != nil {
		return nil, fmt.Errorf("opencode: writing its config: %w", err)
	}

	proc, err := a.spawn(spec, h.env(spec, keys), a.sandboxWrap(ctx, spec, root))
	if err != nil {
		h.remove()
		return nil, err
	}
	proc.home = h
	s := newSession(spec, proc, servers, keys)
	startupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orDuration(spec.Timeouts.Startup, defaultStartupTimeout))
	defer cancel()
	if err := s.handshake(startupCtx); err != nil {
		s.abort()
		return nil, err
	}
	s.run()
	return s, nil
}

// process is one `opencode acp`, or the stand-in a test uses.
type process struct {
	stdin  io.WriteCloser
	stdout io.Reader
	home   *home
	stderr *tail
	// sandboxed: it runs under the write sandbox (sandbox-exec); sandboxWhy
	// is why not, when it was asked for.
	sandboxed  bool
	sandboxWhy string
	wait       func() error
	kill       func()
}

func (a *Adapter) spawnProcess(spec adapter.RunSpec, env []string, wrap func([]string) ([]string, map[string]string, error)) (*process, error) {
	bin, err := a.resolveBinary()
	if err != nil {
		return nil, err
	}
	argv := []string{bin, "acp"}
	sandboxed, why := false, ""
	if w, caches, err := wrap(argv); errors.Is(err, sandbox.ErrSymlinkRoot) {
		// A linked worktree or root: no profile can hold it, and OpenCode
		// does not run unsandboxed in its place.
		return nil, fmt.Errorf("opencode: %w", err)
	} else if err != nil {
		why = err.Error()
	} else if w != nil {
		argv, env, sandboxed = w, mergeEnv(env, caches), true
	}
	// Not a CommandContext: cancelling Start's ctx must not stop the session.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = spec.WorktreeDir
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("opencode: starting `%s acp`: %w", bin, err)
	}
	t := &tail{n: 40}
	go t.drain(stderr)
	var once sync.Once
	var waitErr error
	done := make(chan struct{})
	return &process{
		stdin: stdin, stdout: stdout, stderr: t, sandboxed: sandboxed, sandboxWhy: why,
		wait: func() error {
			once.Do(func() { waitErr = cmd.Wait(); close(done) })
			<-done
			return waitErr
		},
		kill: func() { _ = cmd.Process.Kill() },
	}, nil
}

// MCPServerConfig implements [adapter.MCPConfigurer]: a remote server as the
// ACP `McpServer` entry session/new takes. OpenCode's initialize reports
// `mcpCapabilities: {http: true, sse: false}`. A local server, or one that
// needs a bearer token, is refused: ACP headers are literal values, and Rein
// does not read a credential to fill one.
func (a *Adapter) MCPServerConfig(s adapter.MCPServerSpec) (any, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if s.Command != "" || s.BearerTokenEnvVar != "" {
		return nil, fmt.Errorf("%w: MCP server %q: opencode takes a remote server with no token only",
			adapter.ErrNotSupported, s.Name)
	}
	return map[string]any{"type": "http", "url": s.URL, "headers": []any{}}, nil
}

// MCPToolName implements [adapter.MCPToolDenier]: OpenCode names an MCP
// server's tool `<server>_<tool>`, the key a permission rule takes.
func (a *Adapter) MCPToolName(server, tool string) (string, bool) {
	return server + "_" + tool, true
}

// mcpServers turns the name-keyed map into the array ACP takes.
func mcpServers(in map[string]any) ([]any, error) {
	out := make([]any, 0, len(in))
	for name, cfg := range in {
		m, ok := cfg.(map[string]any)
		if !ok || m["type"] != "http" {
			return nil, fmt.Errorf("%w: MCP server %q is not a remote server opencode can take", adapter.ErrNotSupported, name)
		}
		entry := map[string]any{"name": name}
		for k, v := range m {
			entry[k] = v
		}
		out = append(out, entry)
	}
	return out, nil
}

// tail keeps the last n lines a process wrote to stderr.
type tail struct {
	mu    sync.Mutex
	n     int
	lines []string
}

func (t *tail) drain(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		t.mu.Lock()
		t.lines = append(t.lines, sc.Text())
		if len(t.lines) > t.n {
			t.lines = t.lines[len(t.lines)-t.n:]
		}
		t.mu.Unlock()
	}
}

func (t *tail) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, "\n")
}

func orDuration(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

func orString(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
