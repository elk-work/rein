package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/worktree"
)

// A build's Changes: every file that differs from the build's base commit,
// tracked or new, with its line counts and its patch, as the builder's app
// shows them. What git ignores is never relayed, and nothing outside the
// worktree is. Every patch passes redact whole, before it is cut, so no
// secret straddles a cut.

// Elk's limits for update_build (plan Task 3): at most 200 files, a patch at
// most 16 KB, all patches at most 256 KB. Past them the counts still go.
const (
	maxChangedFiles  = 200
	maxPatchBytes    = 16 << 10
	maxPatchesBytes  = 256 << 10
	gitDiffNoHelpers = "--no-ext-diff"
)

// buildChanges reads the worktree's changes against its base commit.
func buildChanges(ctx context.Context, wt *worktree.Worktree, redact func(string) string) ([]elk.BuildChange, error) {
	if redact == nil {
		redact = func(s string) string { return s }
	}
	// Outside any sandbox: no config, hook or file monitor the agent can
	// write ([worktree.Worktree.WorkGit], [worktree.SafeGit]).
	env, done, err := wt.WorkGit(ctx, "git")
	if err != nil {
		return nil, err
	}
	defer done()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", worktree.SafeGit(append([]string{"-C", wt.Dir, "-c", "core.quotepath=off"}, args...)...)...)
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.Output()
		// `git diff --no-index` exits 1 when the files differ, which is the
		// answer, not a failure.
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 && len(out) > 0 {
			err = nil
		}
		return out, err
	}

	var out []elk.BuildChange
	total := 0
	add := func(c elk.BuildChange, patch []byte) {
		c.Path = redact(c.Path)
		p := redact(string(patch))
		if len(p) <= maxPatchBytes && total+len(p) <= maxPatchesBytes {
			c.Patch = p
			total += len(p)
		}
		out = append(out, c)
	}

	stat, err := git("diff", gitDiffNoHelpers, "--no-textconv", "--no-renames", "--numstat", "-z", wt.BaseSHA)
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(strings.TrimRight(string(stat), "\x00"), "\x00") {
		if len(out) >= maxChangedFiles {
			break
		}
		f := strings.SplitN(rec, "\t", 3)
		if len(f) != 3 {
			continue
		}
		added, _ := strconv.Atoi(f[0]) // "-" for a binary file: no lines
		removed, _ := strconv.Atoi(f[1])
		patch, _ := git("diff", gitDiffNoHelpers, "--no-textconv", "--no-renames", "--no-color", wt.BaseSHA, "--", f[2])
		add(elk.BuildChange{Path: f[2], Added: added, Removed: removed}, patch)
	}

	untracked, err := git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	for _, path := range strings.Split(strings.TrimRight(string(untracked), "\x00"), "\x00") {
		if len(out) >= maxChangedFiles {
			break
		}
		if path == "" {
			continue
		}
		patch, _ := git("diff", gitDiffNoHelpers, "--no-textconv", "--no-color", "--no-index", "/dev/null", path)
		added := 0
		for _, line := range bytes.Split(patch, []byte("\n")) {
			if bytes.HasPrefix(line, []byte("+")) && !bytes.HasPrefix(line, []byte("+++")) {
				added++
			}
		}
		add(elk.BuildChange{Path: path, Added: added}, patch)
	}
	return out, nil
}
