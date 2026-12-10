package codex

import (
	"context"
	"os"
	"path/filepath"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/sandbox"
)

// sandboxArgv is argv under Rein's write sandbox, for a build on autonomy
// auto (RunSpec.Sandbox). Codex runs with danger-full-access there, so its
// own Seatbelt sandbox is off and never nests inside this one. Of Codex's
// own state it may write only the run's private home, less what Codex reads
// to decide what runs (config.toml, rules, hooks, instructions, skills),
// this build's own history (sessions/, which a resume reads) and the
// login it refreshes, never another build's history or the rest of the
// person's ~/.codex. Package caches go to Rein's own
// (sandbox.CacheDir), through the env it returns.
func sandboxArgv(ctx context.Context, spec adapter.RunSpec, home *privateHome, argv []string) ([]string, map[string]string, error) {
	cache, err := sandbox.CacheDir()
	if err == nil {
		err = os.MkdirAll(cache, 0o700)
	}
	if err != nil {
		return nil, nil, err
	}
	allow := []string{cache, home.dir}
	if home.history != "" {
		// A build's own history (codex.go): never another build's rollouts.
		allow = append(allow, filepath.Join(home.history, "sessions"))
	}
	if home.real != "" {
		// The login, refreshed in place through the private home's link.
		// The agent can already read it; writing it back is what keeps a
		// refreshed token from being lost. auth.json* covers a lock or
		// temporary file Codex writes beside it.
		if f, err := filepath.EvalSymlinks(filepath.Join(home.real, "auth.json")); err == nil {
			allow = append(allow, f+"*")
		}
	}
	// What Codex reads from its home to decide what runs: closed, so the
	// agent cannot rewrite its own rules mid-build.
	var deny []string
	for _, f := range []string{"config.toml", "rules", "hooks.json", "AGENTS.md", "AGENTS.override.md", "skills"} {
		deny = append(deny, filepath.Join(home.dir, f))
	}
	profile, err := sandbox.Profile(ctx, spec.WorktreeDir, spec.SourceRepo, allow, deny)
	if err != nil {
		return nil, nil, err
	}
	wrapped, err := sandbox.Wrap(ctx, profile, argv)
	return wrapped, sandbox.CacheEnv(cache), err
}

// Sandboxed implements [adapter.Sandboxed].
func (s *session) Sandboxed() bool { return s.proc.sandboxed }

// SandboxFailure implements [adapter.Sandboxed].
func (s *session) SandboxFailure() string { return s.proc.sandboxWhy }
