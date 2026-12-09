package claude

import (
	"context"
	"os"
	"path/filepath"
	"regexp"

	"github.com/elk-work/rein/internal/adapter/sandbox"
)

// sandboxArgv is argv under the write sandbox. Of Claude Code's own state
// it may write only this worktree's transcripts, ~/.claude/projects/<the
// worktree's path with every other character a dash>, which a resume reads.
// Not ~/.claude.json (the person's MCP servers), and nothing else in
// ~/.claude (settings, hooks, shell snapshots their own sessions source).
// CLAUDE_CONFIG_DIR would move all of it, but logs Claude Code out: its
// login is in the keychain under the default folder. Verified with 2.1.337:
// a session starts, runs Bash, commits and resumes with only this.
// Package caches go to Rein's own (sandbox.CacheDir), through env, which
// the session's environment must take on.
func sandboxArgv(ctx context.Context, worktree, repo string, argv []string) ([]string, map[string]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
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
	dirs := []string{worktree}
	if r, err := filepath.EvalSymlinks(worktree); err == nil && r != worktree {
		dirs = append(dirs, r)
	}
	for _, d := range dirs {
		// Made here: the profile pins each root, so the session cannot.
		dir := filepath.Join(home, ".claude", "projects", nonAlnum.ReplaceAllString(d, "-"))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, nil, err
		}
		allow = append(allow, dir)
	}
	profile, err := sandbox.Profile(ctx, worktree, repo, allow, nil)
	if err != nil {
		return nil, nil, err
	}
	wrapped, err := wrapSandbox(ctx, profile, argv)
	return wrapped, sandbox.CacheEnv(cache), err
}

// nonAlnum is what Claude Code turns into dashes in a project's folder name.
var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

// wrapSandbox is sandbox.Wrap; a test swaps in a profile that fails.
var wrapSandbox = sandbox.Wrap

// Sandboxed implements [adapter.Sandboxed].
func (s *Session) Sandboxed() bool { return s.sandboxed }

// SandboxFailure implements [adapter.Sandboxed].
func (s *Session) SandboxFailure() string { return s.sandboxWhy }
