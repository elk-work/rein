package worktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// atBaseTimeout bounds one read of the base commit.
const atBaseTimeout = 30 * time.Second

// gitAtBase runs a read-only git command on the run's base commit as
// [Worktree.PinnedGit] does, in the source repository with its own git
// directory and never through the worktree, whose `.git`, `commondir` and
// `config.worktree` the agent can rewrite. It needs no branch, so a detached
// check run reads the same way. The two top-level options shut the last
// doors the agent holds in the shared git directory: a `refs/replace/` ref
// that swaps the base for another commit, and a promisor remote that would
// run an upload-pack to fetch a missing object (B7 review, round 2).
func (wt *Worktree) gitAtBase(ctx context.Context, args ...string) ([]byte, error) {
	if wt == nil || wt.Dir == "" {
		return nil, fmt.Errorf("worktree: no worktree")
	}
	if !commitRE.MatchString(wt.BaseSHA) {
		return nil, fmt.Errorf("worktree: base %q is not a full commit id", wt.BaseSHA)
	}
	ctx, cancel := context.WithTimeout(ctx, atBaseTimeout)
	defer cancel()
	dir, env := wt.Dir, []string(nil)
	if !wt.Hosted {
		if wt.Repo == "" {
			return nil, fmt.Errorf("worktree: %s names no source repository", wt.Dir)
		}
		out, err := exec.CommandContext(ctx, "git", SafeGit("-C", wt.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir")...).Output()
		if err != nil {
			return nil, fmt.Errorf("worktree: resolve %s's git directory: %w", wt.Repo, err)
		}
		dir, env = wt.Repo, []string{"GIT_DIR=" + strings.TrimSpace(string(out))}
	}
	cmd := exec.CommandContext(ctx, "git", SafeGit(append([]string{"--no-lazy-fetch", "--no-replace-objects"}, args...)...)...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// TrackedAtBase is every path tracked at the base commit, read once through
// [Worktree.gitAtBase]: what the ask policy treats as existing before the run.
func (wt *Worktree) TrackedAtBase(ctx context.Context) ([]string, error) {
	out, err := wt.gitAtBase(ctx, "ls-tree", "-r", "-z", "--name-only", wt.BaseSHA)
	if err != nil {
		return nil, err
	}
	paths := []string{} // an empty tree is known and empty, never "unknown"
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// FileAtBase is the file at path as committed at the base commit, read
// through [Worktree.gitAtBase]; found is false when the base holds no file
// there, which is not an error.
func (wt *Worktree) FileAtBase(ctx context.Context, path string) (blob []byte, found bool, err error) {
	out, err := wt.gitAtBase(ctx, "ls-tree", "-z", wt.BaseSHA, "--", path)
	if err != nil {
		return nil, false, err
	}
	// "<mode> blob <oid>\t<path>\x00", or nothing at all.
	meta, _, _ := strings.Cut(string(out), "\t")
	f := strings.Fields(meta)
	if len(f) != 3 || f[1] != "blob" {
		return nil, false, nil
	}
	blob, err = wt.gitAtBase(ctx, "cat-file", "blob", f[2])
	return blob, err == nil, err
}
