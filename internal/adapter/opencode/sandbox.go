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
// (runs/), which say what it may do, and the package caches pointed at
// Rein's own (sandbox.CacheDir) through the env it returns. It returns nil
// and no error when the sandbox is not asked for, and the reason when it
// does not start: OpenCode then starts as before.
func (a *Adapter) sandboxWrap(ctx context.Context, spec adapter.RunSpec, root string) func([]string) ([]string, map[string]string, error) {
	return func(argv []string) ([]string, map[string]string, error) {
		if !spec.Sandbox {
			return nil, nil, nil
		}
		// OpenCode makes its config folder at start and writes nothing in
		// it (2.4.5): made here, where it may.
		if err := os.MkdirAll(filepath.Join(root, "config", "opencode"), 0o700); err != nil {
			return nil, nil, err
		}
		cache, err := sandbox.CacheDir()
		if err == nil {
			err = os.MkdirAll(cache, 0o700)
		}
		if err != nil {
			return nil, nil, err
		}
		allow := []string{cache}
		for _, d := range []string{"data", "state", "cache"} {
			// Made here: the profile pins each root, so OpenCode cannot.
			if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
				return nil, nil, err
			}
			allow = append(allow, filepath.Join(root, d))
		}
		profile, err := sandbox.Profile(ctx, spec.WorktreeDir, spec.SourceRepo, allow, nil)
		if err != nil {
			return nil, nil, err
		}
		w, err := sandbox.Wrap(ctx, profile, argv)
		// Package caches go to Rein's own; OpenCode keeps its own cache home.
		env := sandbox.CacheEnv(cache)
		delete(env, "XDG_CACHE_HOME")
		return w, env, err
	}
}

// Sandboxed implements [adapter.Sandboxed].
func (s *session) Sandboxed() bool { return s.proc.sandboxed }

// SandboxFailure implements [adapter.Sandboxed].
func (s *session) SandboxFailure() string { return s.proc.sandboxWhy }
