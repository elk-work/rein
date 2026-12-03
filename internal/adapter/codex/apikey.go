package codex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/elk-work/rein/internal/adapter"
)

// A local Codex queue can pay with the person's own OpenAI API key instead of
// their ChatGPT plan (`auth = "api_key"`, docs/auth.md). The key comes from
// the queue's secrets map, which reads it from the OS keychain for each run.
//
// It reaches Codex one way only: the app server's own `account/login/start`
// call, over stdin, into a run-private CODEX_HOME that has no auth.json and an
// in-memory credential store (`cli_auth_credentials_store="ephemeral"`). It is
// not put in the app server's environment, so the shell commands, scripts and
// MCP servers the agent starts do not inherit it either. And CODEX_HOME is
// always the run's own: a queue cannot map it back to the real home.

// processEnv is the Env the app server process is started with. It never
// carries CODEX_HOME, in any case: the run's private home is the only one
// (on Windows a lowercase name is the same variable, and would otherwise
// race the private home's). On a local key queue the key itself is left out
// too: Codex gets it through the login call, and nothing the agent runs
// should be able to read it from its environment. Hosted mode keeps its key.
func processEnv(spec adapter.RunSpec) map[string]string {
	out := make(map[string]string, len(spec.Env))
	for k, v := range spec.Env {
		if strings.EqualFold(k, "CODEX_HOME") {
			continue
		}
		if spec.LocalKey() && (strings.EqualFold(k, "OPENAI_API_KEY") || strings.EqualFold(k, "CODEX_API_KEY")) {
			continue
		}
		out[k] = v
	}
	return out
}

// checkRepoConfig refuses a run whose repository carries a Codex project
// config that names where model requests go: a base URL or a model provider.
// On a key run (local or hosted) those requests carry the person's API key;
// on a login run, their ChatGPT plan login.
//
// Codex 0.170 does not load a project's .codex/config.toml in a directory it
// does not trust, and a run's private CODEX_HOME trusts none. This is the
// second lock, so that a later Codex that changed that cannot be pointed by a
// repository at a host that would receive the credential. So it fails
// closed: a file that is there but cannot be read or parsed is refused, since
// Codex's own TOML parser may still accept it.
//
// It reads names only. No value from the file is put in the error.
func checkRepoConfig(worktree string, apiAuth bool) error {
	if worktree == "" {
		return nil
	}
	rel := filepath.ToSlash(filepath.Join(".codex", "config.toml"))
	refuse := func(why string) error {
		if apiAuth {
			return &adapter.APIAuthError{Because: rel + " in the repository " + why}
		}
		return &adapter.PlanAuthError{Because: rel + " in the repository " + why}
	}
	blob, err := os.ReadFile(filepath.Join(worktree, ".codex", "config.toml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return refuse("cannot be read, so Rein cannot check where it sends requests; nothing was run")
	}
	var cfg map[string]any
	if _, err := toml.Decode(string(blob), &cfg); err != nil {
		return refuse("is not TOML Rein can check; fix the file")
	}
	bad := map[string]bool{}
	scan := func(table map[string]any, prefix string) {
		for name := range table {
			if redirectsKey(name) {
				bad[prefix+name] = true
			}
		}
	}
	scan(cfg, "")
	if profiles, ok := cfg["profiles"].(map[string]any); ok {
		for pname, p := range profiles {
			if t, ok := p.(map[string]any); ok {
				scan(t, "profiles."+pname+".")
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	names := make([]string, 0, len(bad))
	for n := range bad {
		names = append(names, n)
	}
	sort.Strings(names)
	credential := "the ChatGPT plan login"
	if apiAuth {
		credential = "this queue's API key"
	}
	return refuse("sets " + strings.Join(names, ", ") + ", which could send " + credential +
		" somewhere other than OpenAI; remove it from that file")
}

// redirectsKey reports whether a Codex config key decides which host model
// requests, and the key with them, are sent to.
func redirectsKey(name string) bool {
	switch strings.ToLower(name) {
	case "openai_base_url", "chatgpt_base_url", "model_provider", "model_providers":
		return true
	}
	return false
}
