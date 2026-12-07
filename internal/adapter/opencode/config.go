package opencode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/elk-work/rein/internal/adapter"
)

// The generated OpenCode config and the child's environment
// (docs/adapter-opencode.md). Every fixed key below was used in the probe's
// recordings against OpenCode 2.4.5, because an unknown key is a config
// OpenCode may refuse to start on. Not probed: a permission rule per denied
// tool (DeniedTools, empty for builds).

// outputLimit caps each model's output tokens. Without it OpenCode asks for
// the model's whole allowance and OpenRouter reserves credit for it, refusing
// a low balance outright (the probe's provider-refusal case).
const outputLimit = 8192

// contextLimit goes beside outputLimit, as in the probe.
// ponytail: one context size for every model; read each model's own from the
// provider's catalogue if a small-context model compacts too late.
const contextLimit = 200000

// provider is the provider half of a "<provider>/<id>" model.
func provider(model string) string {
	p, _, _ := strings.Cut(model, "/")
	return p
}

// providerKeys is the key each provider of the build's models runs on, by
// variable name. A model whose provider has no key is ErrNoProviderKey.
func providerKeys(spec adapter.RunSpec) (map[string]string, error) {
	out := map[string]string{}
	for _, m := range []string{spec.PlanModel, spec.Model} {
		if m == "" {
			continue
		}
		p := provider(m)
		name, ok := KeyNames[p]
		if !ok {
			return nil, fmt.Errorf("%w: the model %q is not on a provider a build can use (openrouter, openai or anthropic)",
				adapter.ErrNotSupported, m)
		}
		key := strings.TrimSpace(spec.ProviderKeys[p])
		if key == "" {
			return nil, fmt.Errorf("%w: add your %s key to run this build", adapter.ErrNoProviderKey, providerNames[p])
		}
		out[name] = key
	}
	return out, nil
}

// buildConfig is the OpenCode config for one session. It holds no key: those
// are in the child's environment only.
func buildConfig(spec adapter.RunSpec) map[string]any {
	plan := spec.PlanModel
	if plan == "" {
		plan = spec.Model
	}
	providers := map[string]any{}
	for _, m := range []string{plan, spec.Model} {
		p := provider(m)
		entry, _ := providers[p].(map[string]any)
		if entry == nil {
			entry = map[string]any{"models": map[string]any{}}
			if p == "openrouter" {
				// Only hosts that honour every parameter, tools included: a
				// host without tool support is never chosen.
				entry["options"] = map[string]any{"provider": map[string]any{"require_parameters": true}}
			}
			providers[p] = entry
		}
		entry["models"].(map[string]any)[strings.TrimPrefix(m, p+"/")] = map[string]any{
			"limit": map[string]any{"context": contextLimit, "output": outputLimit},
		}
	}
	// Edits in the worktree run free; one outside it asks (external_directory,
	// testdata/outside-edit.jsonl); every shell command and fetch asks, and the
	// session answers what the ask policy calls free (session.go).
	permission := map[string]any{"edit": "allow", "bash": "ask", "webfetch": "ask", "external_directory": "ask"}
	for _, t := range spec.DeniedTools {
		permission[t] = "deny"
	}
	return map[string]any{
		"autoupdate": false,
		// OpenCode's own free models, otherwise the default with no key.
		"disabled_providers": []string{"opencode"},
		"model":              spec.Model,
		// Titles and other background calls: the do model, never one
		// OpenCode picks and bills on its own.
		"small_model": spec.Model,
		"agent": map[string]any{
			"plan":  map[string]any{"model": plan},
			"build": map[string]any{"model": spec.Model},
		},
		"provider":   providers,
		"permission": permission,
	}
}

// home is where OpenCode keeps its state for Rein: one data home for every
// build, so a session outlives the run that started it (a Continue is a new
// run on the same session), and one config file per run.
type home struct {
	root       string
	configPath string
}

func newHome(root string, spec adapter.RunSpec) (*home, error) {
	for _, d := range []string{"config", "data", "state", "cache", "runs"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	blob, err := json.MarshalIndent(buildConfig(spec), "", "  ")
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(filepath.Join(root, "runs"), "opencode-*.json")
	if err != nil {
		return nil, err
	}
	_, werr := f.Write(blob)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(f.Name())
		return nil, werr
	}
	return &home{root: root, configPath: f.Name()}, nil
}

// remove takes the run's config file away. The data home stays: it holds the
// sessions a later run resumes.
func (h *home) remove() {
	if h != nil {
		_ = os.Remove(h.configPath)
	}
}

// env is the child's environment: the run's own, the config home, the
// switches, and the build's keys, laid over last so nothing replaces them.
func (h *home) env(spec adapter.RunSpec, keys map[string]string) []string {
	extra := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(h.root, "config"),
		"XDG_DATA_HOME":   filepath.Join(h.root, "data"),
		"XDG_STATE_HOME":  filepath.Join(h.root, "state"),
		"XDG_CACHE_HOME":  filepath.Join(h.root, "cache"),
		"OPENCODE_CONFIG": h.configPath,
		// The repository's own opencode.jsonc is ignored (verified: without
		// it a repo config's "bash": "allow" ran unasked).
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
		// Seen in the binary, not verified: the person's Claude Code files
		// stay out of the session, and nothing updates mid-build. Unknown
		// variables are ignored, so these cost nothing if they do nothing.
		"OPENCODE_DISABLE_CLAUDE_CODE": "1",
		"OPENCODE_DISABLE_AUTOUPDATE":  "1",
	}
	for k, v := range keys {
		extra[k] = v
	}
	return mergeEnv(mergeEnv(spec.InheritedEnv(), spec.Env), extra)
}

func mergeEnv(base []string, extra map[string]string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, set := extra[k]; !set {
			out = append(out, kv)
		}
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}
