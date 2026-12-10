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
// own state it may write only the run's private home and Rein's Codex
// history (sessions/, which a resume reads), never another run's home or
// the person's ~/.codex. Package caches go to Rein's own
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
		allow = append(allow, filepath.Join(home.history, "sessions"))
	}
	profile, err := sandbox.Profile(ctx, spec.WorktreeDir, spec.SourceRepo, allow, nil)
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
