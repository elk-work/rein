package opencode

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
)

// OpenCode's profile is built with the run's source repository, and denies
// git's pointers in the worktree's entry (B7 review, round 4).
func TestOpenCodeProfileDeniesGitsPointers(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, work := filepath.Join(root, "main"), filepath.Join(root, "linked")
	for _, args := range [][]string{{"init", "-q", main}, {"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "i"},
		{"-C", main, "worktree", "add", "-q", "-b", "b", work}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	spec := adapter.RunSpec{Sandbox: true, WorktreeDir: work, SourceRepo: main}
	argv, _, err := (&Adapter{}).sandboxWrap(t.Context(), spec, t.TempDir())([]string{"/usr/bin/true"})
	if err != nil || len(argv) < 3 {
		t.Fatalf("sandboxWrap = %q, %v", argv, err)
	}
	entry := filepath.Join(main, ".git", "worktrees", "linked")
	for _, p := range []string{filepath.Join(entry, "commondir"), filepath.Join(entry, "config.worktree")} {
		if !strings.Contains(argv[2], `(deny file-write* (subpath "`+p+`"))`) {
			t.Errorf("the profile does not deny %s:\n%s", p, argv[2])
		}
	}
}
