//go:build !windows

package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The sandbox's write roots never follow a linked worktree's commondir,
// which the agent can write: pointed at another repository's .git, the next
// profile allowed writes to that repository's objects, refs and packed-refs
// (B7 review, round 3). And the profile denies the file itself.
func TestARewrittenCommondirDoesNotMoveTheWriteRoots(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	main, work, victim := filepath.Join(root, "main"), filepath.Join(root, "linked"), filepath.Join(root, "victim")
	for _, r := range []string{main, victim} {
		git("init", "-q", r)
		git("-C", r, "commit", "-q", "--allow-empty", "-m", "x")
	}
	git("-C", main, "worktree", "add", "-q", "-b", "run", work)
	ctx := context.Background()
	before, err := GitWritePaths(ctx, work, main)
	if err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(main, ".git")
	want := []string{filepath.Join(common, "objects"), filepath.Join(common, "refs"), filepath.Join(common, "logs", "refs"), filepath.Join(common, "worktrees", "linked")}
	if !reflect.DeepEqual(before, want) {
		t.Fatalf("write roots = %q, want %q", before, want)
	}

	entry := filepath.Join(common, "worktrees", "linked")
	if err := os.WriteFile(filepath.Join(entry, "commondir"), []byte(filepath.Join(victim, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{main, ""} {
		after, err := GitWritePaths(ctx, work, repo)
		if err != nil || !reflect.DeepEqual(after, want) {
			t.Errorf("repo %q, after the rewrite: write roots = %q, %v; want %q", repo, after, err, want)
		}
	}

	// A worktree whose git folder is not the source repository's own entry
	// writes no profile.
	if _, err := GitWritePaths(ctx, work, victim); err == nil {
		t.Error("write roots for a worktree of another repository")
	}
}

// The profile denies writes to the worktree's .git and its entry's commondir
// and config.worktree.
func TestProfileDeniesGitsPointers(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, work := filepath.Join(root, "main"), filepath.Join(root, "linked")
	for _, args := range [][]string{{"init", "-q", main}, {"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", main, "worktree", "add", "-q", "-b", "run", work}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	profile, err := Profile(context.Background(), work, main, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(main, ".git", "worktrees", "linked")
	for _, p := range []string{filepath.Join(work, ".git"), filepath.Join(entry, "commondir"), filepath.Join(entry, "config.worktree")} {
		if deny := `(deny file-write* (subpath "` + p + `"))`; !strings.Contains(profile, deny) {
			t.Errorf("profile does not deny %s:\n%s", p, profile)
		}
	}
}
