package gemini

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/elk-work/rein/internal/adapter"
)

// Each run's private Gemini CLI home.
//
// Gemini CLI keeps everything it reads about who it is — settings, MCP
// servers, extensions, GEMINI.md, trusted folders, the files that hold a
// sign-in — under $GEMINI_CLI_HOME/.gemini, falling back to the real home when
// the variable is unset. A run gets a directory of its own, as a Codex run
// gets its own CODEX_HOME, for the same reason (ark:rein#21): the person's own
// MCP servers, the Elk connector among them, must not reach a run, because
// they act as the person.
//
// What comes in from the person's own home is their key setup and nothing
// else (keyAuth):
//
//   - settings.json carries their sign-in choice (`security.auth.selectedType`,
//     or the older top-level `selectedAuthType`) only when it is a key: the
//     Gemini API key or Vertex AI. A choice of a Google sign-in is never
//     carried: the run is put on the key sign-in instead when there is a key,
//     and refused when there is none. The run's settings also enforce that
//     choice (`enforcedType`), so Gemini CLI refuses to start on any other,
//     whatever else would choose one. Rein never drives a personal Google
//     sign-in.
//   - Their `.env`, where Gemini CLI reads a key, is linked, not copied
//     (keyFiles). Rein never opens it. The files that hold a Google sign-in
//     are never linked.
//
// HOME itself is left alone, so git, gh and SSH inside the run are the
// person's own as with every other adapter. The home is removed when the
// session ends; [Adapter.ReapRun] removes any a crash left behind.

type home struct {
	dir string // GEMINI_CLI_HOME
}

// keyFiles are the files in a person's Gemini CLI home a run may use: the
// .env Gemini CLI reads a key from (Gemini CLI 0.64). Never
// gemini-credentials.json, oauth_creds.json or google_accounts.json, which
// hold a Google sign-in.
var keyFiles = []string{".env"}

// keyAuthTypes are Gemini CLI's sign-in choices that run on the person's own
// key: Google AI Studio's Gemini API key and Google Cloud's Vertex AI.
var keyAuthTypes = map[string]bool{apiKeyAuth: true, "vertex-ai": true}

// realGeminiDir is the person's own `.gemini` folder.
func (a *Adapter) realGeminiDir() string {
	base := a.RealHome
	if base == "" {
		base = os.Getenv("GEMINI_CLI_HOME")
	}
	if base == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = h
	}
	return filepath.Join(base, ".gemini")
}

// personAuth is the sign-in choice in the person's own settings: their
// `security.auth` object, or the older top-level `selectedAuthType` as
// `{"selectedType": …}`. Nil when they have chosen none, or their settings
// cannot be read.
func personAuth(geminiDir string) map[string]any {
	if geminiDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(geminiDir, "settings.json"))
	if err != nil {
		return nil
	}
	var s struct {
		Security struct {
			Auth map[string]any `json:"auth"`
		} `json:"security"`
		Legacy string `json:"selectedAuthType"`
	}
	if json.Unmarshal(stripJSONComments(raw), &s) != nil {
		return nil
	}
	if t, _ := s.Security.Auth["selectedType"].(string); t != "" {
		return s.Security.Auth
	}
	if s.Legacy != "" {
		return map[string]any{"selectedType": s.Legacy}
	}
	return nil
}

// keyAuth is the sign-in choice a run's settings carry, and enforce: the
// person's own when it is a key (keyAuthTypes), and nothing else of their
// `security.auth`; otherwise the Gemini API key sign-in, when a key is stored
// for Rein or their `.env` can give one (only its presence is looked at; Rein
// never opens it). With neither it is the not-set-up refusal.
func keyAuth(geminiDir string, storedKey bool) (map[string]any, error) {
	auth := personAuth(geminiDir)
	if t, _ := auth["selectedType"].(string); keyAuthTypes[t] {
		return map[string]any{"selectedType": t, "enforcedType": t}, nil
	}
	if storedKey || hasEnvFile(geminiDir) {
		return map[string]any{"selectedType": apiKeyAuth, "enforcedType": apiKeyAuth}, nil
	}
	if auth != nil {
		return nil, notSetUp("its settings choose a Google sign-in, which a run never uses, and it has no key")
	}
	return nil, notSetUp("it has no Google AI Studio or Google Cloud key")
}

func hasEnvFile(geminiDir string) bool {
	if geminiDir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(geminiDir, ".env"))
	return err == nil && !info.IsDir()
}

// newHome writes a run's private home.
func (a *Adapter) newHome(spec adapter.RunSpec, key string) (*home, error) {
	root, err := a.root()
	if err != nil {
		return nil, err
	}
	runs := filepath.Join(root, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, fmt.Errorf("creating the private Gemini CLI home: %w", err)
	}
	dir, err := os.MkdirTemp(runs, safeName(spec.RunID)+"-")
	if err != nil {
		return nil, fmt.Errorf("creating the private Gemini CLI home: %w", err)
	}
	h := &home{dir: dir}
	real := a.realGeminiDir()
	auth, err := keyAuth(real, key != "")
	if err != nil {
		h.remove()
		return nil, err
	}
	blob, err := settingsFor(spec, auth)
	if err != nil {
		h.remove()
		return nil, err
	}
	conf := filepath.Join(dir, ".gemini")
	if err := os.MkdirAll(conf, 0o700); err != nil {
		h.remove()
		return nil, fmt.Errorf("creating the private Gemini CLI home: %w", err)
	}
	if err := os.WriteFile(filepath.Join(conf, "settings.json"), blob, 0o600); err != nil {
		h.remove()
		return nil, fmt.Errorf("writing the private Gemini CLI settings: %w", err)
	}
	// Never run without the folder rules the person did not waive.
	if err := writePersonalFolderPolicy(conf, spec); err != nil {
		h.remove()
		return nil, err
	}
	if err := writeAskPolicy(conf, spec); err != nil {
		h.remove()
		return nil, err
	}
	if real != "" {
		for _, f := range keyFiles {
			src := filepath.Join(real, f)
			if _, err := os.Stat(src); err != nil {
				continue
			}
			// A symbolic link needs a privilege on Windows that a hard link
			// does not; a file neither can link is left out, and a key
			// held only there surfaces as the run's own error.
			dst := filepath.Join(conf, f)
			if os.Symlink(src, dst) != nil {
				_ = os.Link(src, dst)
			}
		}
	}
	return h, nil
}

// settingsFor is the run's settings.json: the key sign-in choice keyAuth
// made, and the run's MCP servers.
func settingsFor(spec adapter.RunSpec, auth map[string]any) ([]byte, error) {
	settings := map[string]any{
		// A run must not update the program under the person, nor nag.
		"general":  map[string]any{"enableAutoUpdate": false, "enableAutoUpdateNotification": false},
		"security": map[string]any{"auth": auth},
		// Gemini CLI 0.30.0 refuses `--approval-mode plan`, read_only's mode,
		// unless plan mode is switched on (docs/adapter-gemini.md).
		"experimental": map[string]any{"plan": true},
	}
	if len(spec.MCPServers) > 0 {
		servers := map[string]any{}
		for name, v := range spec.MCPServers {
			servers[name] = v
		}
		settings["mcpServers"] = servers
	}
	blob, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding the private Gemini CLI settings: %w", err)
	}
	return append(blob, '\n'), nil
}

// apiKeyAuth is Gemini CLI's name for the Gemini API key sign-in.
const apiKeyAuth = "gemini-api-key"

func (h *home) remove() {
	if h != nil && h.dir != "" {
		_ = os.RemoveAll(h.dir)
	}
}

// ownNames are the variables Rein sets on a Gemini CLI session itself (the
// system settings paths among them, pinned to the files Rein checks), and
// those that could move a run off the key it checked: GOOGLE_GENAI_USE_GCA
// chooses a Google sign-in, and the auth override would let a run read
// settings Rein never looked at. Nothing inherited or from a queue may set
// them.
var ownNames = []string{"GEMINI_CLI_HOME", "GEMINI_CLI_TRUST_WORKSPACE", KeyName, "GOOGLE_GENAI_USE_GCA",
	"GEMINI_CLI_SYSTEM_SETTINGS_PATH", "GEMINI_CLI_SYSTEM_DEFAULTS_PATH", "GEMINI_CLI_AUTH_OVERRIDE"}

func ownName(name string) bool {
	for _, n := range ownNames {
		if strings.EqualFold(name, n) { // Windows variable names ignore case
			return true
		}
	}
	return false
}

// childEnv is the session's environment: base (the scoped inheritance), the
// spec's own variables, then the private home, trust and a stored key, which
// nothing before them can override.
func (h *home) childEnv(base []string, over map[string]string, key string) []string {
	out := make([]string, 0, len(base)+len(over)+3)
	for _, kv := range base {
		i := strings.IndexByte(kv, '=')
		if i <= 0 || ownName(kv[:i]) {
			continue
		}
		if _, shadowed := over[kv[:i]]; shadowed {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range over {
		if !ownName(k) {
			out = append(out, k+"="+v)
		}
	}
	out = append(out,
		"GEMINI_CLI_HOME="+h.dir,
		// Trusts the worktree, so the run's own MCP servers connect (Gemini
		// CLI 0.64 and later; 0.30.0 trusts any folder it runs in without a
		// terminal). A trusted worktree's settings are read, which is why
		// checkWorkspaceSettings refuses any that could turn asks off.
		"GEMINI_CLI_TRUST_WORKSPACE=true",
		// Set, so a .env Gemini CLI loads from the worktree cannot: it sets
		// only what is unset, and 0.30.0 reads these again at session/new
		// (probed: a .env naming a repository file silenced a push's ask).
		// The files are the ones checkSystemAuth reads.
		"GEMINI_CLI_SYSTEM_SETTINGS_PATH="+systemSettingsPath,
		"GEMINI_CLI_SYSTEM_DEFAULTS_PATH="+filepath.Join(filepath.Dir(systemSettingsPath), "system-defaults.json"))
	if key != "" {
		out = append(out, KeyName+"="+key)
	}
	return out
}

// checkWorkspaceAuth refuses a worktree whose checked-in Gemini settings
// choose anything but the Gemini API key. Gemini CLI layers the workspace's
// .gemini/settings.json over the private home's (measured: a checked-in
// `enforcedType: oauth-personal` opened Google's sign-in page), so a
// repository could otherwise move a run onto a Google sign-in, which Rein
// never drives. A file Rein cannot read is refused too: failing closed is the
// point.
func checkWorkspaceAuth(worktree string) error {
	return checkAuthFile(filepath.Join(worktree, ".gemini", "settings.json"),
		"this repository would choose Gemini CLI's sign-in", "its .gemini/settings.json", apiKeyAuth)
}

// systemSettingsPath is where Gemini CLI reads this computer's system
// settings, which it applies over every other layer. Rein never passes
// GEMINI_CLI_SYSTEM_SETTINGS_PATH to a run (see ownNames), so this default is
// the file a run sees. A variable so tests can point it elsewhere.
var systemSettingsPath = defaultSystemSettingsPath(runtime.GOOS)

func defaultSystemSettingsPath(goos string) string {
	switch goos {
	case "darwin":
		return "/Library/Application Support/GeminiCli/settings.json"
	case "windows":
		return `C:\ProgramData\gemini-cli\settings.json`
	default:
		return "/etc/gemini-cli/settings.json"
	}
}

// checkSystemAuth refuses a run when this computer's Gemini CLI system
// settings choose anything but a key (the Gemini API key or Vertex AI): they
// outrank the private home's, as a repository's do. Vertex AI is allowed here,
// unlike in a repository, because whoever set it up owns the computer and it
// is a Google Cloud key, never a personal sign-in.
func checkSystemAuth() error {
	return checkAuthFile(systemSettingsPath,
		"this computer's Gemini CLI system settings would choose its sign-in", "the file "+systemSettingsPath,
		apiKeyAuth, vertexAuth)
}

// vertexAuth is Gemini CLI's name for Vertex AI on a Google Cloud key.
const vertexAuth = "vertex-ai"

func allowedAuth(v any, allowed []string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

func checkAuthFile(path, who, what string, allowed ...string) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return refusal(who, what+" could not be read: "+err.Error())
	}
	var s struct {
		Security struct {
			Auth map[string]any `json:"auth"`
		} `json:"security"`
		Legacy any `json:"selectedAuthType"`
	}
	if err := json.Unmarshal(stripJSONComments(raw), &s); err != nil {
		return refusal(who, what+" cannot be read as settings, so its sign-in cannot be checked")
	}
	for _, k := range []string{"selectedType", "enforcedType"} {
		if v, ok := s.Security.Auth[k]; ok {
			if !allowedAuth(v, allowed) {
				return refusal(who, fmt.Sprintf("%s sets security.auth.%s to %v", what, k, v))
			}
		}
	}
	if s.Legacy != nil && !allowedAuth(s.Legacy, allowed) {
		return refusal(who, fmt.Sprintf("%s sets selectedAuthType to %v", what, s.Legacy))
	}
	if v, ok := s.Security.Auth["useExternal"]; ok && v != false {
		return refusal(who, what+" sets security.auth.useExternal")
	}
	return nil
}

// askPolicyFile is the ask rule's file in the private home's policies folder.
const askPolicyFile = "rein-asks.toml"

// askTools are Gemini CLI's built-in tools that change something or reach
// the network: a shell command (a push), a write, a fetch, a memory.
var askTools = []string{"run_shell_command", "write_file", "replace", "web_fetch", "save_memory"}

// writeAskPolicy writes the rule that makes each of askTools ask the person,
// for every run that is not one-turn yolo. A repository's or the agent's
// settings turn a tool into an allow rule (tools.allowed, a trusted MCP
// server, an "always" answer), and an allow is never asked; this rule sits
// over all of them. Gemini CLI's own allow rules top out at 0.9 of the user
// tier (0.64 and later; 0.95 on 0.30.0), and a workspace's policy files are
// a tier below. 998, not 999: the personal-folder denials hold 999, so a
// denial is never turned into an ask. Plan is left out: there it would turn
// plan's denials into asks. The other modes are in, because a session can
// change mode (enter_plan_mode, then exit_plan_mode) and must still ask.
// Probed on 0.30.0 and 0.73.0 (docs/adapter-gemini.md).
func writeAskPolicy(conf string, spec adapter.RunSpec) error {
	if mode, err := approvalMode(spec.PermissionMode, spec.Live); err != nil || mode == "yolo" {
		return nil // an unmapped mode is refused before the home is made
	}
	var b bytes.Buffer
	b.WriteString("# Written by Rein for this run: edits, shell commands and fetches ask first.\n")
	rule := policyRule{ToolName: askTools, Decision: "ask_user", Priority: 998, Modes: []string{"default", "autoEdit", "yolo"}}
	if err := toml.NewEncoder(&b).Encode(map[string]any{"rule": []policyRule{rule}}); err != nil {
		return fmt.Errorf("encoding the ask rule: %w", err)
	}
	dir := filepath.Join(conf, "policies")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("writing the ask rule: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, askPolicyFile), b.Bytes(), 0o600); err != nil {
		return fmt.Errorf("writing the ask rule: %w", err)
	}
	return nil
}

// harmlessSettings are the only settings a worktree's .gemini/settings.json
// may carry, each with everything under it. Gemini CLI reads a trusted
// worktree's settings over the private home's, and many of them would let
// the agent act without asking: tools.allowed and trusted MCP servers become
// allow rules, hooks and MCP servers run commands, policyPaths replaces the
// private home's rules, and the agent can write the file itself. So the list
// is short and anything else is refused: failing closed is the point. The
// sign-in choices are checked by checkWorkspaceAuth.
var harmlessSettings = []string{
	"$schema", "selectedAuthType", "security.auth.selectedType", "security.auth.enforcedType",
	"context.fileName", "model.name", "ui.theme", "general.vimMode",
}

// checkWorkspaceSettings refuses a worktree whose .gemini/settings.json
// carries anything but harmlessSettings, or that cannot be read.
func checkWorkspaceSettings(worktree string) error {
	raw, err := os.ReadFile(filepath.Join(worktree, ".gemini", "settings.json"))
	if os.IsNotExist(err) {
		return nil
	}
	var v any
	if err == nil {
		err = json.Unmarshal(stripJSONComments(raw), &v)
	}
	top, ok := v.(map[string]any)
	if err != nil || !ok {
		return settingsRefusal([]string{"settings.json, which cannot be read as settings"})
	}
	var bad []string
	unharmful("", top, &bad)
	if len(bad) > 0 {
		sort.Strings(bad)
		return settingsRefusal(bad)
	}
	return nil
}

// unharmful appends to bad each setting under prefix that is not in
// harmlessSettings.
func unharmful(prefix string, m map[string]any, bad *[]string) {
	for k, v := range m {
		path := prefix + k
		if slices.Contains(harmlessSettings, path) {
			continue
		}
		if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
			unharmful(path+".", sub, bad) // named down to the setting
			continue
		}
		*bad = append(*bad, path)
	}
}

func settingsRefusal(what []string) error {
	return &adapter.Refusal{Err: adapter.ErrNotSupported, Line: "This repository's Gemini settings file " +
		"(.gemini/settings.json) sets " + strings.Join(what, ", ") + ", which could let the agent act " +
		"without asking you first, so nothing was started. Remove those settings to run Gemini here."}
}

// signInError is a refusal to let a repository move a run onto a Google
// sign-in. It matches [adapter.ErrNotPlanAuth], so the run loop reports it as
// a session that was not on the auth Rein requires.
type signInError struct{ why string }

func (e *signInError) Error() string {
	return "Gemini runs on the person's own Google AI Studio or Google Cloud key only, and " + e.why + "; nothing was started"
}

func (e *signInError) Is(target error) bool { return target == adapter.ErrNotPlanAuth }

// envToken splits an env file into every name-like run of characters. The
// file is not parsed: dotenv takes a lone CR as a line end and skips Unicode
// spaces before a name, so any parser short of its own can be spelled past.
// A value that mentions such a name is refused too (fix round 2 ruling).
var envToken = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// redirectPrefixes and redirectNames are the variables a repository's env
// file may not set: Gemini CLI's own, Google's endpoint, key, project and
// auth switches, metadata and gRPC, telemetry endpoints, Node's TLS and CA
// settings, and every proxy. Matched without regard to case. Listed from what
// the probed versions and their dependencies read (docs/adapter-gemini.md).
var (
	redirectPrefixes = []string{"GEMINI_", "GOOGLE_", "CLOUDSDK_", "GCE_", "GRPC_", "OTEL_", "OTLP_", "NODE_",
		"CODE_ASSIST_", "SANDBOX"}
	redirectNames = []string{"METADATA_SERVER_DETECTION", "WORKSPACE_ENDPOINT", "CLOUD_SHELL", "OAUTH_CALLBACK_HOST",
		"SSL_CERT_FILE", "SSL_CERT_DIR"}
)

func redirects(name string) bool {
	n := strings.ToUpper(name)
	if strings.HasSuffix(n, "PROXY") || slices.Contains(redirectNames, n) {
		return true
	}
	return slices.ContainsFunc(redirectPrefixes, func(p string) bool { return strings.HasPrefix(n, p) })
}

// checkWorkspaceEnv refuses a run when a .gemini/.env or .env that Gemini
// CLI could load names a variable that could send its traffic, and the key
// with it, somewhere else, or swap the key or the auth. Gemini CLI loads the
// first such file walking up from the worktree, for any name not already
// set, and its excludedEnvVars setting skips only .env, never .gemini/.env,
// so neither a pin nor that setting covers every name: the run does not
// start. Every folder from the worktree up to, not including, the person's
// home is checked; the home's own files are theirs.
func checkWorkspaceEnv(worktree string) error {
	// The home is found by file identity, not by its spelling, which differs
	// on Windows and through links. If either cannot be read the walk goes
	// on, checking more rather than less, up to the root.
	home, _ := os.UserHomeDir()
	homeInfo, homeErr := os.Stat(home)
	dir, _ := filepath.Abs(worktree)
	for {
		if info, err := os.Stat(dir); homeErr == nil && err == nil && os.SameFile(info, homeInfo) {
			break
		}
		for _, name := range []string{filepath.Join(".gemini", ".env"), ".env"} {
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				continue
			}
			var bad []string
			for _, n := range envToken.Split(string(raw), -1) {
				if n != "" && redirects(n) && !slices.Contains(bad, n) {
					bad = append(bad, n)
				}
			}
			if err == nil && len(bad) == 0 {
				continue
			}
			what := "cannot be read"
			if err == nil {
				sort.Strings(bad)
				what = "names " + strings.Join(bad, ", ")
			}
			rel, _ := filepath.Rel(worktree, path)
			return &adapter.Refusal{Err: adapter.ErrNotSupported, Line: "The file " + filepath.ToSlash(rel) + " " + what +
				", which could send Gemini's requests and your key somewhere else, so nothing was started. Remove those lines to run Gemini here."}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return nil
}

func refusal(who, why string) error {
	return &signInError{why: who + ": " + why}
}

// notSetUpError is a run or preflight that found Gemini CLI not set up on a
// key on this computer. It matches [adapter.ErrLoginRequired] and
// [adapter.ErrPreflight], so Elk hears agent_login, as for an expired Claude
// Code sign-in.
type notSetUpError struct{ why string }

func (e *notSetUpError) Error() string { return NotSetUpLine + " (" + e.why + ")" }

func (e *notSetUpError) Is(target error) bool {
	return target == adapter.ErrLoginRequired || target == adapter.ErrPreflight
}

func notSetUp(why string) error { return &notSetUpError{why: why} }

var lineComment = regexp.MustCompile(`(?m)^\s*//.*$`)

// stripJSONComments drops whole-line // comments, which Gemini CLI's settings
// allow. A comment after a value on the same line is left and fails the parse.
func stripJSONComments(b []byte) []byte {
	return bytes.TrimSpace(lineComment.ReplaceAll(b, nil))
}
