package worktree_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/elk-work/rein/internal/worktree"
)

// atBaseRig is a worktree cut from a clone whose base commits a
// .claude/settings.json, and a second commit holding another one.
func atBaseRig(t *testing.T, name string) (wt *worktree.Worktree, clone, other string) {
	t.Helper()
	clone, origin := newRepoWithOrigin(t)
	write(t, filepath.Join(origin, ".claude", "settings.json"), "base\n")
	commit(t, origin, "settings")
	git(t, clone, "fetch", "-q", "origin")
	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: clone, RunID: name})
	if err != nil {
		t.Fatal(err)
	}
	git(t, clone, "checkout", "-q", "origin/HEAD")
	write(t, filepath.Join(clone, ".claude", "settings.json"), "other\n")
	commit(t, clone, "other")
	return wt, clone, git(t, clone, "rev-parse", "HEAD")
}

// The base read (the repository's deny and ask lists, what the base
// tracks) runs outside any sandbox, so it never reads through the worktree's
// own git entry, which the agent can write. The agent points its commondir
// at a partial clone of its own making whose promisor's upload-pack runs as
// the person: git run through the worktree executes it (the control proves
// the fixture), the base read does not, and still returns the true file
// (B7 review, round 2).
func TestBaseReadsRunNothingTheAgentWrote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in upload-pack is a shell script")
	}
	wt, clone, _ := atBaseRig(t, "atbase-commondir")
	script, ranAt := marker(t, "uploadpack")
	fake := filepath.Join(wt.Dir, "x")
	fakeGitDir(t, fake, filepath.Join(wt.Dir, "nowhere"), script)
	write(t, filepath.Join(fake, "config"), "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tpartialClone = origin\n"+
		"[remote \"origin\"]\n\turl = "+filepath.Join(wt.Dir, "nowhere")+"\n\tpromisor = true\n\tuploadpack = "+script+"\n")
	common := git(t, clone, "rev-parse", "--path-format=absolute", "--git-common-dir")
	write(t, filepath.Join(common, "worktrees", filepath.Base(wt.Dir), "commondir"), fake+"\n")

	_ = exec.Command("git", worktree.SafeGit("-C", wt.Dir, "cat-file", "blob", wt.BaseSHA+":.claude/settings.json")...).Run()
	if !ran(ranAt) {
		t.Fatal("the fixture did not fire: git through the worktree did not run the agent's upload-pack")
	}
	if err := exec.Command("rm", ranAt).Run(); err != nil {
		t.Fatal(err)
	}

	blob, found, err := wt.FileAtBase(context.Background(), ".claude/settings.json")
	if err != nil || !found || string(blob) != "base\n" {
		t.Errorf("FileAtBase = %q, %v, %v; want the base's file", blob, found, err)
	}
	tracked, err := wt.TrackedAtBase(context.Background())
	if err != nil || !slices.Contains(tracked, ".claude/settings.json") {
		t.Errorf("TrackedAtBase = %q, %v", tracked, err)
	}
	if ran(ranAt) {
		t.Fatal("the base read ran the agent's upload-pack")
	}
}

// `git replace <base> <other>` from the worktree writes refs/replace/ in the
// shared git directory, which the sandbox lets the agent write. The base
// read ignores it: the base's own file, never the other commit's.
func TestBaseReadsIgnoreReplacedObjects(t *testing.T) {
	wt, _, other := atBaseRig(t, "atbase-replace")
	git(t, wt.Dir, "replace", wt.BaseSHA, other)
	if got := git(t, wt.Dir, "cat-file", "blob", wt.BaseSHA+":.claude/settings.json"); got != "other" {
		t.Fatalf("the fixture did not swap the base: %q", got)
	}
	blob, found, err := wt.FileAtBase(context.Background(), ".claude/settings.json")
	if err != nil || !found || string(blob) != "base\n" {
		t.Errorf("FileAtBase = %q, %v, %v; want the base's file", blob, found, err)
	}
}

// No file at the base is not an error; a base that is not a full commit id
// is never read.
func TestFileAtBaseMissingAndBadBase(t *testing.T) {
	wt, _, _ := atBaseRig(t, "atbase-missing")
	if _, found, err := wt.FileAtBase(context.Background(), "no/such/file"); found || err != nil {
		t.Errorf("missing file: found %v, err %v", found, err)
	}
	wt.BaseSHA = "HEAD"
	if _, _, err := wt.FileAtBase(context.Background(), ".claude/settings.json"); err == nil {
		t.Error("a ref was read as the base")
	}
}
