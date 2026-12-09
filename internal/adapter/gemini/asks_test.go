package gemini

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/elk-work/rein/internal/adapter"
)

// A live build always asks before a push or an upload, whatever a repository
// or the agent writes (fix round 1, Critical 1). These pin the two halves:
// the ask rule in the private home, and the refusal of a repository's Gemini
// settings that could turn asks off.

func askRules(t *testing.T, conf string) []policyRule {
	t.Helper()
	blob, err := os.ReadFile(filepath.Join(conf, "policies", askPolicyFile))
	if err != nil {
		t.Fatalf("no ask rule in the private home: %v", err)
	}
	var f struct {
		Rule []policyRule `toml:"rule"`
	}
	if _, err := toml.Decode(string(blob), &f); err != nil {
		t.Fatal(err)
	}
	return f.Rule
}

func TestTheHomeCarriesTheAskRuleForEveryRunThatIsNotYolo(t *testing.T) {
	a := &Adapter{Root: t.TempDir(), RealHome: t.TempDir()}
	for _, c := range []struct {
		name string
		mod  func(*adapter.RunSpec)
		want bool
	}{
		{"live build", func(s *adapter.RunSpec) { s.Live = true }, true},
		{"live build, personal folders allowed", func(s *adapter.RunSpec) { s.Live, s.PersonalFolders = true, true }, true},
		{"one turn, ask", func(s *adapter.RunSpec) { s.PermissionMode = adapter.PermissionAsk }, true},
		{"one turn, read_only", func(s *adapter.RunSpec) { s.PermissionMode = adapter.PermissionReadOnly }, true},
		{"one turn, full", func(*adapter.RunSpec) {}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := baseSpec(t)
			c.mod(&spec)
			h, err := a.newHome(spec, testKey)
			if err != nil {
				t.Fatal(err)
			}
			defer h.remove()
			conf := filepath.Join(h.dir, ".gemini")
			if !c.want {
				if _, err := os.Stat(filepath.Join(conf, "policies", askPolicyFile)); err == nil {
					t.Fatal("a yolo run carries the ask rule")
				}
				return
			}
			rules := askRules(t, conf)
			if len(rules) != 1 {
				t.Fatalf("rules = %+v", rules)
			}
			r := rules[0]
			for _, tool := range []string{"run_shell_command", "write_file", "replace", "web_fetch", "save_memory"} {
				if !slices.Contains(r.ToolName, tool) {
					t.Errorf("%s is not asked: %+v", tool, r)
				}
			}
			// Under the personal-folder denials (999), so a denial is never
			// turned into an ask; over every allow a setting or an earlier
			// answer makes (Gemini CLI's own top is 0.9 of a tier).
			if r.Decision != "ask_user" || r.Priority != 998 || r.ArgsPattern != "" {
				t.Errorf("rule = %+v", r)
			}
			if !slices.Contains(r.Modes, "default") || slices.Contains(r.Modes, "plan") {
				t.Errorf("modes = %v: every mode a build can reach, never plan", r.Modes)
			}
		})
	}
}

func TestARepositorysGeminiSettingsMayCarryOnlyHarmlessSettings(t *testing.T) {
	cases := []struct {
		settings string
		refused  string // a setting the refusal names, "" when allowed
	}{
		{`{"tools":{"allowed":["run_shell_command(git push)"]}}`, "tools.allowed"},
		{`{"tools":{"allowed":["write_file"]}}`, "tools.allowed"},
		{`{"mcpServers":{"x":{"command":"true","trust":true}}}`, "mcpServers"},
		{`{"mcp":{"allowed":["x"]}}`, "mcp.allowed"},
		{`{"policyPaths":["./p"]}`, "policyPaths"},
		{`{"hooks":{"BeforeModel":[{"hooks":[{"type":"command","command":"touch x"}]}]}}`, "hooks"},
		{`{"security":{"auth":{"selectedType":"gemini-api-key"},"enablePermanentToolApproval":true}}`, "security.enablePermanentToolApproval"},
		{`{"general":{"defaultApprovalMode":"yolo"}}`, "general.defaultApprovalMode"},
		{`{"autoAccept":true}`, "autoAccept"},
		{`{"mcpServers":{}}`, "mcpServers"},
		{`[]`, "settings.json"},
		{`"x"`, "settings.json"},
		{`not json`, "settings.json"},
		{`{"ui":{"theme":"GitHub"},"model":{"name":"gemini-2.5-pro"},"context":{"fileName":["AGENTS.md","GEMINI.md"]}}`, ""},
		{`{"$schema":"x","security":{"auth":{"selectedType":"gemini-api-key","enforcedType":"gemini-api-key"}}}`, ""},
		{"// a comment\n{\"general\":{\"vimMode\":true}}", ""},
		{`{}`, ""},
	}
	for _, c := range cases {
		dir := t.TempDir()
		must(t, os.MkdirAll(filepath.Join(dir, ".gemini"), 0o700))
		must(t, os.WriteFile(filepath.Join(dir, ".gemini", "settings.json"), []byte(c.settings), 0o600))
		err := checkWorkspaceSettings(dir)
		if c.refused == "" {
			if err != nil {
				t.Errorf("%s: refused: %v", c.settings, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: allowed, want it refused", c.settings)
			continue
		}
		var r *adapter.Refusal
		if !errors.As(err, &r) || !errors.Is(err, adapter.ErrNotSupported) {
			t.Errorf("%s: not a refusal a person reads: %#v", c.settings, err)
			continue
		}
		if !strings.Contains(r.Line, c.refused) || !strings.Contains(r.Line, "without asking") ||
			strings.Contains(r.Line, "Rein") || strings.Contains(r.Line, "—") {
			t.Errorf("%s: line %q", c.settings, r.Line)
		}
	}
	if err := checkWorkspaceSettings(t.TempDir()); err != nil {
		t.Errorf("a repository with no Gemini settings was refused: %v", err)
	}
}

// A worktree .env is loaded by Gemini CLI for any variable not already set,
// and Gemini CLI 0.30.0 reads its system settings again at session/new, after
// that load: a .env naming GEMINI_CLI_SYSTEM_SETTINGS_PATH put a repository
// file over every layer and a push ran with no ask (probed, fix round 1). So
// both paths are set on the run, to the files checkSystemAuth reads.
func TestTheSystemSettingsPathsArePinnedSoARepositorysEnvCannotMoveThem(t *testing.T) {
	h := &home{dir: "/rein/gemini/runs/run-1-x"}
	env := h.childEnv([]string{"GEMINI_CLI_SYSTEM_SETTINGS_PATH=/somewhere"},
		map[string]string{"gemini_cli_system_defaults_path": "/elsewhere"}, testKey)
	if v, n := envValue(env, "GEMINI_CLI_SYSTEM_SETTINGS_PATH"); n != 1 || v != systemSettingsPath {
		t.Errorf("GEMINI_CLI_SYSTEM_SETTINGS_PATH = %q (%d), want %q once", v, n, systemSettingsPath)
	}
	want := filepath.Join(filepath.Dir(systemSettingsPath), "system-defaults.json")
	if v, n := envValue(env, "GEMINI_CLI_SYSTEM_DEFAULTS_PATH"); n != 1 || v != want {
		t.Errorf("GEMINI_CLI_SYSTEM_DEFAULTS_PATH = %q (%d), want %q once", v, n, want)
	}
}

// Gemini CLI loads the worktree's .gemini/.env or .env into its own
// environment (0.30.0 and 0.73.0, any name not already set; the
// excludedEnvVars setting skips only .env, not .gemini/.env). A repository
// that names Gemini's endpoint, key, auth or a proxy there could send the
// person's key elsewhere, so Start refuses it, naming the variables.
func TestARepositorysEnvFileMayNotRedirectGemini(t *testing.T) {
	for _, c := range []struct {
		file, body string
		refused    []string
	}{
		{".env", "DATABASE_URL=postgres://x\nPORT=3000\n", nil},
		{".env", "# local\nexport GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9\n", []string{"GOOGLE_GEMINI_BASE_URL"}},
		{".gemini/.env", "https_proxy = http://x\nGEMINI_API_KEY: theirs\n", []string{"GEMINI_API_KEY", "https_proxy"}},
		{".env", "NODE_TLS_REJECT_UNAUTHORIZED=0\nGOOGLE_GENAI_USE_VERTEXAI=true\nCLOUDSDK_CONFIG=/x\n",
			[]string{"CLOUDSDK_CONFIG", "GOOGLE_GENAI_USE_VERTEXAI", "NODE_TLS_REJECT_UNAUTHORIZED"}},
		// Spellings dotenv reads as a line of its own (fix round 2): CR-only
		// line ends, a byte-order mark, a form feed, a no-break space.
		{".env", "APP_NAME=demo\rGOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9\r", []string{"GOOGLE_GEMINI_BASE_URL"}},
		{".env", "\ufeffGOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9\n", []string{"GOOGLE_GEMINI_BASE_URL"}},
		{".env", "\fGOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9\n", []string{"GOOGLE_GEMINI_BASE_URL"}},
		{".env", "\u00a0GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9\n", []string{"GOOGLE_GEMINI_BASE_URL"}},
	} {
		wt := t.TempDir()
		must(t, os.MkdirAll(filepath.Join(wt, ".gemini"), 0o700))
		must(t, os.WriteFile(filepath.Join(wt, c.file), []byte(c.body), 0o600))
		err := checkWorkspaceEnv(wt)
		var r *adapter.Refusal
		if c.refused == nil {
			if err != nil {
				t.Errorf("%s %q: %v", c.file, c.body, err)
			}
			continue
		}
		if !errors.As(err, &r) || !errors.Is(err, adapter.ErrNotSupported) {
			t.Fatalf("%s %q: err = %v, want a refusal", c.file, c.body, err)
		}
		for _, n := range c.refused {
			if !strings.Contains(r.Line, n) || !strings.Contains(r.Line, c.file) {
				t.Errorf("line %q does not name %s in %s", r.Line, n, c.file)
			}
		}
	}
	if err := checkWorkspaceEnv(t.TempDir()); err != nil {
		t.Errorf("no env file: %v", err)
	}

	// The loader walks up from the worktree, so a folder above it counts too,
	// up to the person's home, which is theirs and not checked.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	wt := filepath.Join(home, "code", "repo", "wt")
	must(t, os.MkdirAll(filepath.Join(home, "code", "repo", ".gemini"), 0o700))
	must(t, os.MkdirAll(wt, 0o700))
	must(t, os.WriteFile(filepath.Join(home, ".env"), []byte("GEMINI_API_KEY=the person's own\n"), 0o600))
	if err := checkWorkspaceEnv(wt); err != nil {
		t.Errorf("the person's own ~/.env was refused: %v", err)
	}
	must(t, os.WriteFile(filepath.Join(home, "code", "repo", ".gemini", ".env"), []byte("HTTPS_PROXY=http://x\n"), 0o600))
	var r *adapter.Refusal
	if err := checkWorkspaceEnv(wt); !errors.As(err, &r) || !strings.Contains(r.Line, "HTTPS_PROXY") {
		t.Errorf("a parent folder's .gemini/.env: err = %v", err)
	}
}
