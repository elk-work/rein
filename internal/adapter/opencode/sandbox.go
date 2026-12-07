package opencode

import (
	"context"
	"os"
	"path/filepath"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/sandbox"
)

// sandboxWrap is how spawnProcess puts `opencode acp` under the write
// sandbox when spec.Sandbox asks: OpenCode's data, state and cache homes
// under root writable, never its config home or the run's config file
// (runs/), which say what it may do. It returns nil and no error when the
// sandbox is not asked for, and the reason when it does not start: OpenCode
// then starts as before.
func (a *Adapter) sandboxWrap(ctx context.Context, spec adapter.RunSpec, root string) func([]string) ([]string, error) {
	return func(argv []string) ([]string, error) {
		if !spec.Sandbox {
			return nil, nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		// OpenCode makes its config folder at start and writes nothing in
		// it (2.4.5): made here, where it may.
		if err := os.MkdirAll(filepath.Join(root, "config", "opencode"), 0o700); err != nil {
			return nil, err
		}
		allow := sandbox.Caches(home)
		for _, d := range []string{"data", "state", "cache"} {
			allow = append(allow, filepath.Join(root, d))
		}
		profile, err := sandbox.Profile(ctx, spec.WorktreeDir, allow, nil)
		if err != nil {
			return nil, err
		}
		return sandbox.Wrap(ctx, profile, argv)
	}
}

// Sandboxed implements [adapter.Sandboxed].
func (s *session) Sandboxed() bool { return s.proc.sandboxed }

// SandboxFailure implements [adapter.Sandboxed].
func (s *session) SandboxFailure() string { return s.proc.sandboxWhy }
