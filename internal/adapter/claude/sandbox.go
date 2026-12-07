package claude

import (
	"context"
	"os"
	"path/filepath"

	"github.com/elk-work/rein/internal/adapter/sandbox"
)

// guardedState are the person's own Claude Code files a sandboxed session
// may not change: their own sessions read them, outside any sandbox.
var guardedState = []string{"settings.json", "settings.local.json", "CLAUDE.md", "hooks", "commands", "agents",
	"skills", "plugins", "output-styles", "keybindings.json"}

// sandboxArgv is argv under the write sandbox, with Claude Code's own state
// writable (~/.claude, ~/.claude.json and the files it writes beside it)
// but for guardedState. Verified with 2.1.337: a session starts, runs its
// Bash tool and commits.
func sandboxArgv(ctx context.Context, worktree string, argv []string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	state := filepath.Join(home, ".claude")
	allow := append(sandbox.Caches(home), state, filepath.Join(home, ".claude.json")+"*")
	var deny []string
	for _, n := range guardedState {
		deny = append(deny, filepath.Join(state, n))
	}
	profile, err := sandbox.Profile(ctx, worktree, allow, deny)
	if err != nil {
		return nil, err
	}
	return sandbox.Wrap(ctx, profile, argv)
}

// Sandboxed implements [adapter.Sandboxed].
func (s *Session) Sandboxed() bool { return s.sandboxed }
