package codex

import (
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
// MCP servers the agent starts do not inherit it either.

// processEnv is the Env the app server process is started with. On a local
// key queue the key itself is left out: Codex gets it through the login call,
// and nothing the agent runs should be able to read it from its environment.
// Hosted mode is left as it was.
func processEnv(spec adapter.RunSpec) map[string]string {
	if !spec.LocalKey() {
		return spec.Env
	}
	out := make(map[string]string, len(spec.Env))
	for k, v := range spec.Env {
		if strings.EqualFold(k, "OPENAI_API_KEY") || strings.EqualFold(k, "CODEX_API_KEY") {
			continue
		}
		out[k] = v
	}
	return out
}

// checkRepoConfig refuses a key run whose repository carries a Codex project
// config that names where model requests go: a base URL or a model provider.
//
// Codex 0.170 does not load a project's .codex/config.toml in a directory it
// does not trust, and a run's private CODEX_HOME trusts none. This is the
// second lock, so that a later Codex that changed that cannot be pointed by a
// repository at a host that would receive the person's key. A config that
// does not parse is passed over; Codex would not load it either.
//
// It reads names only. No value from the file is put in the error.
func checkRepoConfig(worktree string) error {
	if worktree == "" {
		return nil
	}
	rel := filepath.Join(".codex", "config.toml")
	blob, err := os.ReadFile(filepath.Join(worktree, rel))
	if err != nil {
		return nil
	}
	var cfg map[string]any
	if _, err := toml.Decode(string(blob), &cfg); err != nil {
		return nil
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
	return &adapter.APIAuthError{Because: filepath.ToSlash(rel) + " in the repository sets " +
		strings.Join(names, ", ") + ", which could send this queue's API key somewhere other than OpenAI; remove it from that file"}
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
