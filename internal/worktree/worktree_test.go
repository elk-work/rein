package worktree_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/worktree"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes a one-commit git repository to cut worktrees from.
func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "rein@example.test")
	git(t, dir, "config", "user.name", "Rein Test")
	write(t, filepath.Join(dir, ".gitignore"), ".ark/\n")
	write(t, filepath.Join(dir, "README.md"), "# test\n")
	commit(t, dir, "initial")
	return dir
}

// newRepoWithOrigin makes a repository whose origin is another local
// repository, so the remote-default resolution has something real to find.
func newRepoWithOrigin(t *testing.T) (clone, origin string) {
	t.Helper()
	origin = newRepo(t)
	// A bare-ish origin: clone it, which also sets refs/remotes/origin/HEAD.
	clone = filepath.Join(t.TempDir(), "clone")
	out, err := exec.Command("git", "clone", "-q", origin, clone).CombinedOutput()
	if err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	git(t, clone, "config", "user.email", "rein@example.test")
	git(t, clone, "config", "user.name", "Rein Test")
	return clone, origin
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, repo, message string) {
	t.Helper()
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", message)
}

func TestCreateAndReap(t *testing.T) {
	repo := newRepo(t)
	root := t.TempDir()
	m := &worktree.Manager{Root: root}
	ctx := context.Background()

	wt, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-abc"})
	if err != nil {
		t.Fatal(err)
	}
	if wt.Branch != worktree.BranchPrefix+"run-abc" {
		t.Errorf("branch = %q", wt.Branch)
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, "README.md")); err != nil {
		t.Fatalf("the worktree has no checkout: %v", err)
	}
	if wt.BaseSHA == "" {
		t.Error("no base commit recorded; it is the first thing a reviewer asks about")
	}
	if wt.Ark.Wanted {
		t.Error("Ark.Wanted is true for a repository with no .ark")
	}

	if err := m.Reap(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Dir); !os.IsNotExist(err) {
		t.Errorf("the worktree directory survived the reap: %v", err)
	}
	// The branch goes with the worktree (ark:rein#97): a source clone must
	// not collect one rein/run-* branch per run for ever.
	if strings.Contains(git(t, repo, "branch", "--list", wt.Branch), wt.Branch) {
		t.Error("the run's branch survived the reap")
	}
}

func TestArkIsLinkedIntoTheWorktree(t *testing.T) {
	// The second dogfood failure: `.ark/` is gitignored, so a fresh worktree
	// has no work records, and a bare `ark init` would mint a NEW repository
	// id and orphan the project's history. A Codex run read that correctly and
	// refused to do anything at all.
	repo := newRepo(t)
	write(t, filepath.Join(repo, ".ark", "config.toml"), "repository = \"01KXEGZW83HC33D53VW58CWQRZ\"\n")
	write(t, filepath.Join(repo, ".ark", "ark.db"), "sentinel\n")

	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-ark"})
	if err != nil {
		t.Fatal(err)
	}
	if !wt.Ark.Wanted || !wt.Ark.OK {
		t.Fatalf("Ark state = %+v, want a successful link", wt.Ark)
	}

	link := filepath.Join(wt.Dir, ".ark")
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("no .ark in the worktree: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error(".ark is not a symlink, so the worktree does not share the repository's database")
	}
	// Shared, not copied: the run's records belong to the same history.
	body, err := os.ReadFile(filepath.Join(link, "config.toml"))
	if err != nil || !strings.Contains(string(body), "01KXEGZW83HC33D53VW58CWQRZ") {
		t.Errorf("the link does not resolve to the source's config: %v %q", err, body)
	}
	if !strings.Contains(wt.Ark.Note, "linked") {
		t.Errorf("Note does not say what happened: %q", wt.Ark.Note)
	}
}

func TestReapNeverDeletesTheSourceArk(t *testing.T) {
	// The link points at the repository's entire work-record database. Neither
	// git nor os.RemoveAll follows a symlink — that was checked before this
	// design was adopted — but "the recursive delete I am about to run does
	// not follow links" is not a thing to be merely fairly sure of, so the
	// link is removed first and this test says so.
	repo := newRepo(t)
	write(t, filepath.Join(repo, ".ark", "ark.db"), "must-survive\n")

	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	ctx := context.Background()
	wt, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-reap"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Reap(ctx, wt); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(repo, ".ark", "ark.db"))
	if err != nil || strings.TrimSpace(string(body)) != "must-survive" {
		t.Fatalf("the reap damaged the source repository's Ark database: %v %q", err, body)
	}
}

func TestSubmoduleArkIsLinkedToo(t *testing.T) {
	// The elk superrepo's components each carry their own Ark repository, so a
	// run in the superrepo that reaches into scout/ hits the same wall one
	// level down.
	repo := newRepo(t)
	write(t, filepath.Join(repo, ".ark", "ark.db"), "root\n")
	write(t, filepath.Join(repo, "scout", ".ark", "ark.db"), "scout\n")
	write(t, filepath.Join(repo, "scout", "README.md"), "# scout\n")
	commit(t, repo, "add a component")

	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-sub"})
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(wt.Dir, "scout", ".ark", "ark.db")); err != nil ||
		strings.TrimSpace(string(body)) != "scout" {
		t.Fatalf("the component's Ark was not linked: %v %q", err, body)
	}
	var linkedScout bool
	for _, l := range wt.Ark.Linked {
		if l == "scout" {
			linkedScout = true
		}
	}
	if !linkedScout {
		t.Errorf("Linked = %v, want it to name scout", wt.Ark.Linked)
	}
}

func TestArkIsNotWantedWhenTheSourceHasNone(t *testing.T) {
	repo := newRepo(t)
	m := &worktree.Manager{Root: t.TempDir()}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-noark"})
	if err != nil {
		t.Fatal(err)
	}
	if wt.Ark.Wanted || wt.Ark.OK {
		t.Errorf("Ark state = %+v, want nothing wanted", wt.Ark)
	}
	if _, err := os.Lstat(filepath.Join(wt.Dir, ".ark")); !os.IsNotExist(err) {
		t.Error("a .ark was invented for a repository that has none")
	}
}

func TestBaseIsTheRemoteDefaultNotTheSourceHEAD(t *testing.T) {
	// The bug: HEAD is whatever the developer last checked out. On the machine
	// this was found on it was a stale release branch several days behind
	// main, so every deliverable would have been a conflict.
	clone, origin := newRepoWithOrigin(t)

	// main moves on in the origin...
	write(t, filepath.Join(origin, "new.txt"), "landed on main\n")
	commit(t, origin, "a commit the stale checkout has never seen")
	wantSHA := git(t, origin, "rev-parse", "HEAD")

	// ...while the local checkout sits on an old release branch.
	git(t, clone, "checkout", "-q", "-b", "release/build-39")
	write(t, filepath.Join(clone, "stale.txt"), "old\n")
	commit(t, clone, "a stale release commit")
	staleSHA := git(t, clone, "rev-parse", "HEAD")

	m := &worktree.Manager{Root: t.TempDir()}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: clone, RunID: "run-base"})
	if err != nil {
		t.Fatal(err)
	}
	if wt.BaseSHA == staleSHA {
		t.Fatal("the run was based on the source checkout's stale HEAD")
	}
	if wt.BaseSHA != wantSHA {
		t.Errorf("base = %s, want the freshly fetched origin default %s", wt.BaseSHA, wantSHA)
	}
	if !strings.Contains(wt.BaseRef, "origin/") {
		t.Errorf("BaseRef = %q, want a remote ref", wt.BaseRef)
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, "new.txt")); err != nil {
		t.Errorf("the worktree does not have main's newest commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, "stale.txt")); err == nil {
		t.Error("the worktree carries the stale release branch's work")
	}
}

func TestAnExplicitBaseRefWins(t *testing.T) {
	clone, _ := newRepoWithOrigin(t)
	git(t, clone, "checkout", "-q", "-b", "release/build-39")
	write(t, filepath.Join(clone, "release.txt"), "release\n")
	commit(t, clone, "release work")
	releaseSHA := git(t, clone, "rev-parse", "HEAD")

	m := &worktree.Manager{Root: t.TempDir()}
	wt, err := m.Create(context.Background(), worktree.Request{
		Repo: clone, RunID: "run-explicit", BaseRef: "release/build-39",
	})
	if err != nil {
		t.Fatal(err)
	}
	if wt.BaseSHA != releaseSHA {
		t.Errorf("base = %s, want the configured ref %s", wt.BaseSHA, releaseSHA)
	}
	if wt.BaseRef != "release/build-39" {
		t.Errorf("BaseRef = %q", wt.BaseRef)
	}
}

func TestAnUnresolvableBaseRefFallsBackRatherThanFailing(t *testing.T) {
	repo := newRepo(t) // no origin at all
	m := &worktree.Manager{Root: t.TempDir()}
	wt, err := m.Create(context.Background(), worktree.Request{
		Repo: repo, RunID: "run-nobase", BaseRef: "origin/nope",
	})
	if err != nil {
		t.Fatalf("a run refused to start over an unresolvable base: %v", err)
	}
	if wt.BaseRef != "HEAD" {
		t.Errorf("BaseRef = %q, want the HEAD fallback", wt.BaseRef)
	}
	// The fallback has to be loud: a run based on HEAD may be diffing against
	// the wrong world.
	if !strings.Contains(wt.BaseNote, "source checkout's HEAD") {
		t.Errorf("BaseNote does not warn about the fallback: %q", wt.BaseNote)
	}
}

func TestCreateRunsWorktreeInitScript(t *testing.T) {
	repo := newRepo(t)
	write(t, filepath.Join(repo, "scripts", "worktree-init.sh"),
		"#!/usr/bin/env bash\nset -e\necho populated > populated.txt\n")
	if err := os.Chmod(filepath.Join(repo, "scripts", "worktree-init.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit(t, repo, "add worktree-init.sh")

	m := &worktree.Manager{Root: t.TempDir()}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-init"})
	if err != nil {
		t.Fatal(err)
	}
	if !wt.Initialised {
		t.Error("Initialised is false although the script exists")
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, "populated.txt")); err != nil {
		// A superrepo worktree with empty submodule directories reads to an
		// agent as "the code is missing", which is the bug this script exists
		// to prevent.
		t.Fatalf("worktree-init.sh did not run: %v", err)
	}
}

func TestCreateRemovesTheWorktreeWhenInitFails(t *testing.T) {
	repo := newRepo(t)
	write(t, filepath.Join(repo, ".ark", "ark.db"), "must-survive\n")
	write(t, filepath.Join(repo, "scripts", "worktree-init.sh"), "#!/usr/bin/env bash\nexit 3\n")
	if err := os.Chmod(filepath.Join(repo, "scripts", "worktree-init.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit(t, repo, "add a failing worktree-init.sh")

	root := t.TempDir()
	m := &worktree.Manager{Root: root, Ark: "definitely-not-installed"}
	if _, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-bad"}); err == nil {
		t.Fatal("Create succeeded although the bootstrap failed")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("an unusable worktree was left behind: %v", entries)
	}
	// The unwind runs the same reap, so it owes the same guarantee.
	if body, err := os.ReadFile(filepath.Join(repo, ".ark", "ark.db")); err != nil ||
		strings.TrimSpace(string(body)) != "must-survive" {
		t.Fatalf("the unwind damaged the source repository's Ark: %v %q", err, body)
	}
}

func TestCreateIsRepeatableAfterALapsedLease(t *testing.T) {
	// A run reclaimed after its lease lapsed starts again, and the first
	// attempt's branch and directory must not be something to trip over.
	repo := newRepo(t)
	write(t, filepath.Join(repo, ".ark", "ark.db"), "must-survive\n")
	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	ctx := context.Background()

	first, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-twice"})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(first.Dir, "scratch.txt"), "half-done")

	second, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-twice"})
	if err != nil {
		t.Fatalf("a second Create for the same run failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(second.Dir, "scratch.txt")); !os.IsNotExist(err) {
		t.Error("the second worktree inherited the first attempt's leftovers")
	}
	if body, err := os.ReadFile(filepath.Join(repo, ".ark", "ark.db")); err != nil ||
		strings.TrimSpace(string(body)) != "must-survive" {
		t.Fatalf("clearing the leftover damaged the source repository's Ark: %v %q", err, body)
	}
}

func TestCreateRejectsSomethingThatIsNotARepository(t *testing.T) {
	m := &worktree.Manager{Root: t.TempDir()}
	_, err := m.Create(context.Background(), worktree.Request{Repo: t.TempDir(), RunID: "run-1"})
	if err == nil {
		t.Fatal("a directory that is not a git repository was accepted")
	}
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("error does not say what is wrong: %v", err)
	}
}

func TestSafeID(t *testing.T) {
	for in, want := range map[string]string{
		"9f1c-4a2b":        "9f1c-4a2b",
		"../../etc/passwd": "etc-passwd",
		"a b/c":            "a-b-c",
	} {
		if got := worktree.SafeID(in); got != want {
			t.Errorf("SafeID(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestReapLeavesAWorktreeInUse is ark:rein#80's second half: a process still
// working in the worktree — on Oct 14, a background lane that outlived its
// session — means the worktree is not removed under it. Measured with a real
// process and the real probe, not a stub.
func TestReapLeavesAWorktreeInUse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no live-process probe on Windows")
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("lsof is not installed")
	}
	repo := newRepo(t)
	m := &worktree.Manager{Root: t.TempDir()}
	ctx := context.Background()
	wt, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-live"})
	if err != nil {
		t.Fatal(err)
	}

	lane := exec.Command("sleep", "60")
	lane.Dir = wt.Dir
	if err := lane.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lane.Process.Kill(); _ = lane.Wait() })

	err = m.Reap(ctx, wt)
	if !errors.Is(err, worktree.ErrInUse) {
		t.Fatalf("Reap = %v, want ErrInUse while a process works in the worktree", err)
	}
	if !strings.Contains(err.Error(), "sleep") {
		t.Errorf("the refusal does not name the process: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wt.Dir, "README.md")); statErr != nil {
		t.Fatalf("the worktree was damaged although the reap was refused: %v", statErr)
	}

	// A refused reap keeps the branch too: the run is not over.
	if !strings.Contains(git(t, repo, "branch", "--list", wt.Branch), wt.Branch) {
		t.Error("the branch was deleted although the reap was refused")
	}

	// Once the work has ended, the reap goes ahead.
	_ = lane.Process.Kill()
	_ = lane.Wait()
	if err := m.Reap(ctx, wt); err != nil {
		t.Fatalf("Reap after the process ended: %v", err)
	}
	if _, err := os.Stat(wt.Dir); !os.IsNotExist(err) {
		t.Errorf("the worktree survived the second reap: %v", err)
	}
	if strings.Contains(git(t, repo, "branch", "--list", wt.Branch), wt.Branch) {
		t.Error("the branch survived the second reap")
	}
}

func TestCreateReadsTheInitStopMarkerPastTheTrim(t *testing.T) {
	repo := newRepo(t)
	write(t, filepath.Join(repo, "scripts", "worktree-init.sh"), "#!/usr/bin/env bash\n"+
		"printf 'x%.0s' $(seq 1 3000); echo\n"+
		"echo \"elk-init-stop: repo_access GitHub can't be reached for scout\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(repo, "scripts", "worktree-init.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit(t, repo, "add a worktree-init.sh that stops with a marker")

	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	_, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-stop"})
	var stop worktree.InitStop
	if !errors.As(err, &stop) {
		t.Fatalf("err = %v, want an InitStop", err)
	}
	if stop.Code != "repo_access" || stop.Line != "GitHub can't be reached for scout" {
		t.Errorf("stop = %+v", stop)
	}
}

// An Elk V2 build names its own branch, and dropping it removes the worktree
// and keeps the branch (answer 2: "end the session, remove the worktree,
// keep the branch").
func TestBuildBranchAndRemoveKeepsIt(t *testing.T) {
	repo := newRepo(t)
	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	ctx := context.Background()
	wt, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-b", BuildID: "bld-1", Branch: "elk/add-dark-mode-1a2b"})
	if err != nil {
		t.Fatal(err)
	}
	if wt.Branch != "elk/add-dark-mode-1a2b" {
		t.Fatalf("branch = %q", wt.Branch)
	}
	write(t, filepath.Join(wt.Dir, "new.txt"), "x\n")
	if err := m.Remove(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Dir); !os.IsNotExist(err) {
		t.Errorf("the worktree directory is still there: %v", err)
	}
	if got := strings.TrimSpace(git(t, repo, "branch", "--list", "elk/add-dark-mode-1a2b")); got == "" {
		t.Error("Remove deleted the build's branch")
	}
}

// A build's worktree is keyed by the build, never wiped and never reset: a
// re-claim of the build (a new run id) finds its folder, uncommitted work
// and branch as they were.
func TestBuildWorktreeIsReusedNotWiped(t *testing.T) {
	repo := newRepo(t)
	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	ctx := context.Background()
	req := worktree.Request{Repo: repo, RunID: "run-1", BuildID: "bld-9", Branch: "elk/x-1a2b"}
	wt, err := m.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(wt.Dir) != "bld-9" {
		t.Errorf("dir = %s, want one named for the build", wt.Dir)
	}
	base := wt.BaseSHA
	write(t, filepath.Join(wt.Dir, "done.txt"), "committed\n")
	commit(t, wt.Dir, "work")
	write(t, filepath.Join(wt.Dir, "wip.txt"), "uncommitted\n")

	req.RunID = "run-2"
	again, err := m.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if again.Dir != wt.Dir || again.BaseSHA != base {
		t.Errorf("re-claim = %s base %s, want %s base %s", again.Dir, again.BaseSHA, wt.Dir, base)
	}
	for _, f := range []string{"done.txt", "wip.txt"} {
		if _, err := os.Stat(filepath.Join(wt.Dir, f)); err != nil {
			t.Errorf("the re-claim lost %s: %v", f, err)
		}
	}
}

// A build branch that exists with no worktree (its folder was removed) is
// checked out as it is, never reset to the base.
func TestBuildWorktreeTakesAnExistingBranch(t *testing.T) {
	repo := newRepo(t)
	base := git(t, repo, "rev-parse", "HEAD")
	git(t, repo, "checkout", "-q", "-b", "elk/kept-1a2b")
	write(t, filepath.Join(repo, "kept.txt"), "x\n")
	commit(t, repo, "kept")
	tip := git(t, repo, "rev-parse", "HEAD")
	git(t, repo, "checkout", "-q", "main")

	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: repo, RunID: "run-1", BuildID: "bld-2", Branch: "elk/kept-1a2b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, wt.Dir, "rev-parse", "HEAD"); got != tip {
		t.Errorf("HEAD = %s, want the branch's own tip %s", got, tip)
	}
	if wt.BaseSHA != base {
		t.Errorf("base = %s, want where the branch left main, %s", wt.BaseSHA, base)
	}
}

func TestBuildWorktreeRefusesWhatIsNotItsOwn(t *testing.T) {
	repo := newRepo(t)
	m := &worktree.Manager{Root: t.TempDir(), Ark: "definitely-not-installed"}
	ctx := context.Background()
	if _, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-1", BuildID: "bld-3", Branch: "main"}); err == nil {
		t.Error("a build was given a branch outside elk/")
	}
	// A folder already there that is not this build's worktree is left alone.
	stray := filepath.Join(m.Root, "bld-4")
	write(t, filepath.Join(stray, "precious.txt"), "x\n")
	if _, err := m.Create(ctx, worktree.Request{Repo: repo, RunID: "run-1", BuildID: "bld-4", Branch: "elk/y-1a2b"}); err == nil {
		t.Error("a build took over a folder that is not its worktree")
	}
	if _, err := os.Stat(filepath.Join(stray, "precious.txt")); err != nil {
		t.Errorf("the stray folder was touched: %v", err)
	}
}
