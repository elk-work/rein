package claude

import (
	"context"
	"os"
	"path/filepath"

	"github.com/elk-work/rein/internal/adapter/sandbox"
)

// claudeState is what Claude Code writes in ~/.claude, found by running a
// session in the sandbox and listing what changed (2.1.337: projects,
// sessions, session-env, shell-snapshots), and the rest of its own
// bookkeeping. Never the person's settings, CLAUDE.md, hooks, commands,
// agents, skills or plugins: their own sessions read those outside any
// sandbox.
var claudeState = []string{"projects", "sessions", "session-env", "shell-snapshots", "todos", "file-history",
	"debug", "plans", "statsig", "telemetry", "cache", "paste-cache", "tasks", "ide", "backups", "stats-cache.json"}

// sandboxArgv is argv under the write sandbox, with Claude Code's own state
// writable: claudeState, and ~/.claude.json with the files it writes beside
// it. Verified with 2.1.337: a session starts, runs its Bash and Write
// tools, and commits.
func sandboxArgv(ctx context.Context, worktree string, argv []string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	allow := append(sandbox.Caches(home), filepath.Join(home, ".claude.json")+"*")
	for _, n := range claudeState {
		allow = append(allow, filepath.Join(home, ".claude", n))
	}
	profile, err := sandbox.Profile(ctx, worktree, allow, nil)
	if err != nil {
		return nil, err
	}
	return sandbox.Wrap(ctx, profile, argv)
}

// Sandboxed implements [adapter.Sandboxed].
func (s *Session) Sandboxed() bool { return s.sandboxed }
