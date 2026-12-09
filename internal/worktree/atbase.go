package worktree

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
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
//
// --no-lazy-fetch is git 2.44+, and an older git refuses it outright (Debian
// bookworm, the hosted image, has 2.39), so it is passed only where git
// takes it. Without it the read is still safe: the pin, not the flag, keeps
// it off the agent's config, so a lazy fetch could only reach the person's
// own remote; a hosted clone is read before its first session.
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
	top := []string{"--no-replace-objects"}
	if lazyFetchFlag() {
		top = append(top, "--no-lazy-fetch")
	}
	cmd := exec.CommandContext(ctx, "git", SafeGit(append(top, args...)...)...)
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

// lazyFetchFlag says whether this machine's git takes --no-lazy-fetch, asked
// once.
var lazyFetchFlag = sync.OnceValue(func() bool {
	out, err := exec.Command("git", "version").Output()
	v := strings.TrimSpace(string(out))
	if err != nil || !gitAtLeast(v, 2, 44) {
		log.Printf("worktree: %q is older than git 2.44 or unreadable; base-commit reads run without --no-lazy-fetch", v)
		return false
	}
	return true
})

// gitAtLeast reads `git version` output ("git version 2.39.5 (Apple
// Git-154)", "git version 2.47.1.windows.1").
func gitAtLeast(version string, major, minor int) bool {
	f := strings.Fields(version)
	if len(f) < 3 {
		return false
	}
	parts := strings.SplitN(f[2], ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, err1 := strconv.Atoi(parts[0])
	mi, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return ma > major || ma == major && mi >= minor
}
