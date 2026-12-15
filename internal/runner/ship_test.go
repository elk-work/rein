//go:build !windows

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/worktree"
)

// Ship against a local bare origin and a fake `gh`: never GitHub.

const shipPR = "https://github.com/elk-work/elk-v2-dummy/pull/7"

type shipRig struct {
	t                   *testing.T
	dir, origin, repo   string
	wt                  *worktree.Worktree
	g                   GitHubLanding
	ghLog, gitLog, prs  string
	createFail, afterPR string
}

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeMode(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func newShipRig(t *testing.T) *shipRig {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	dir := t.TempDir()
	r := &shipRig{t: t, dir: dir, origin: filepath.Join(dir, "origin.git"), repo: filepath.Join(dir, "src")}
	sh(t, dir, "init", "-q", "--bare", "-b", "main", r.origin)
	sh(t, dir, "clone", "-q", r.origin, r.repo)
	sh(t, r.repo, "config", "user.email", "rein@example.test")
	sh(t, r.repo, "config", "user.name", "Rein Test")
	writeMode(t, filepath.Join(r.repo, "README.md"), "# app\n", 0o644)
	sh(t, r.repo, "add", "-A")
	sh(t, r.repo, "commit", "-qm", "initial")
	sh(t, r.repo, "push", "-q", "origin", "main")
	m := &worktree.Manager{Root: filepath.Join(dir, "work")}
	wt, err := m.Create(context.Background(), worktree.Request{Repo: r.repo, RunID: "run-1", BuildID: "bld-1",
		Branch: "elk/add-dark-mode-1a2b", BaseRef: "origin/main"})
	if err != nil {
		t.Fatal(err)
	}
	r.wt = wt
	writeMode(t, filepath.Join(wt.Dir, "dark.css"), "body{}\n", 0o644)
	sh(t, wt.Dir, "add", "-A")
	sh(t, wt.Dir, "commit", "-qm", "dark mode")

	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	r.ghLog, r.gitLog = filepath.Join(dir, "gh.log"), filepath.Join(dir, "git.log")
	r.prs, r.createFail, r.afterPR = filepath.Join(dir, "prs.json"), filepath.Join(dir, "create-fail"), filepath.Join(dir, "after.json")
	open := `[{"number":7,"url":"` + shipPR + `","state":"OPEN","isDraft":false}]`
	writeMode(t, filepath.Join(bin, "gh"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+r.ghLog+"'\n"+
		"case \"$1 $2\" in\n"+
		"'pr list') cat '"+r.prs+"' 2>/dev/null || echo '[]' ;;\n"+
		"'pr create') if [ -f '"+r.createFail+"' ]; then cat '"+r.createFail+"' >&2; [ -f '"+r.afterPR+"' ] && cp '"+r.afterPR+"' '"+r.prs+"'; exit 1; fi\n"+
		"  echo '"+open+"' > '"+r.prs+"'; echo '"+shipPR+"' ;;\n"+
		"esac\n", 0o755)
	git, _ := exec.LookPath("git")
	writeMode(t, filepath.Join(bin, "git"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+r.gitLog+"'\nexec '"+git+"' \"$@\"\n", 0o755)
	r.g = GitHubLanding{Git: filepath.Join(bin, "git"), GH: filepath.Join(bin, "gh")}
	return r
}

func (r *shipRig) ship() shipResult {
	r.t.Helper()
	redact := func(s string) string { return strings.ReplaceAll(s, "sekret-token", "[redacted]") }
	return shipBuild(context.Background(), r.g, r.wt, "Add a dark mode toggle", "Add a dark mode toggle to settings.",
		"act-1", []string{"act-7"}, []elk.BuildChange{{Path: "dark.css", Added: 1}}, redact)
}

func (r *shipRig) ghCalls(prefix string) []string {
	blob, _ := os.ReadFile(r.ghLog)
	var out []string
	for _, l := range strings.Split(string(blob), "\n") {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func (r *shipRig) onOrigin() bool {
	return strings.Contains(sh(r.t, r.origin, "branch", "--list", r.wt.Branch), r.wt.Branch)
}

func TestShipPushesAndOpensPR(t *testing.T) {
	r := newShipRig(t)
	if got := r.ship(); got.PRURL != shipPR || got.Problem != "" {
		t.Fatalf("ship = %+v", got)
	}
	if !r.onOrigin() {
		t.Error("the branch is not on origin")
	}
	if got, want := r.ship().HeadSHA, sh(t, r.origin, "rev-parse", r.wt.Branch); got != want {
		t.Errorf("HeadSHA = %q, want the pushed %q", got, want)
	}
	creates := r.ghCalls("pr create")
	if len(creates) != 1 {
		t.Fatalf("pr create calls = %q", creates)
	}
	log, _ := os.ReadFile(r.ghLog)
	c := string(log)
	for _, want := range []string{"--head elk/add-dark-mode-1a2b", "--base main", "--title Add a dark mode toggle", "Closes elk:act-1"} {
		if !strings.Contains(c, want) {
			t.Errorf("pr create lacks %q: %q", want, c)
		}
	}
	body, _ := os.ReadFile(r.ghLog)
	if !strings.Contains(string(body), "Changed:\n- dark.css (+1 −0)") || !strings.Contains(string(body), "Opened from an Elk build.") {
		t.Errorf("body = %s", body)
	}
}

// Review Focus 4: an open pull request is reused, never doubled.
func TestShipReusesOpenPR(t *testing.T) {
	r := newShipRig(t)
	writeMode(t, r.prs, `[{"number":7,"url":"`+shipPR+`","state":"OPEN"}]`, 0o644)
	if got := r.ship(); got.PRURL != shipPR {
		t.Fatalf("ship = %+v", got)
	}
	if n := len(r.ghCalls("pr create")); n != 0 {
		t.Errorf("pr create called %d times beside an open PR", n)
	}
}

// Review Focus 4: the builder opened one by hand between the look and the
// create.
func TestShipHandOpenedPRRace(t *testing.T) {
	r := newShipRig(t)
	writeMode(t, r.createFail, "a pull request for branch \"elk/add-dark-mode-1a2b\" into branch \"main\" already exists\n", 0o644)
	writeMode(t, r.afterPR, `[{"number":7,"url":"`+shipPR+`","state":"OPEN"}]`, 0o644)
	if got := r.ship(); got.PRURL != shipPR || got.Problem != "" {
		t.Fatalf("ship = %+v", got)
	}
}

func TestShipRetryAfterRestartIsIdempotent(t *testing.T) {
	r := newShipRig(t)
	first, second := r.ship(), r.ship()
	if first.PRURL != shipPR || second.PRURL != shipPR {
		t.Fatalf("ships = %+v, %+v", first, second)
	}
	if n := len(r.ghCalls("pr create")); n != 1 {
		t.Errorf("pr create called %d times, want one PR", n)
	}
}

// Review Focus 5: Rein never commits; uncommitted work refuses the ship.
func TestShipDirtyTreeRefuses(t *testing.T) {
	r := newShipRig(t)
	head := sh(t, r.wt.Dir, "rev-parse", "HEAD")
	writeMode(t, filepath.Join(r.wt.Dir, "wip.css"), "x\n", 0o644)
	got := r.ship()
	if got.Problem != "Elk has changes it hasn't committed. Ask it to commit, then ship again." || got.PRURL != "" {
		t.Fatalf("ship = %+v", got)
	}
	if r.onOrigin() || sh(t, r.wt.Dir, "rev-parse", "HEAD") != head {
		t.Error("a dirty tree was pushed or committed")
	}
}

// Review Focus 5: GitHub's refusals in one sentence each.
func TestShipPushRefusalSentences(t *testing.T) {
	r := newShipRig(t)
	hook := filepath.Join(r.origin, "hooks", "pre-receive")
	writeMode(t, hook, "#!/bin/sh\necho 'remote: error: GH006: Protected branch update failed for refs/heads/elk/add-dark-mode-1a2b.' >&2\nexit 1\n", 0o755)
	if got := r.ship(); got.Problem != "GitHub refused the push: elk/add-dark-mode-1a2b is protected by a rule on the repository." {
		t.Errorf("protected = %+v", got)
	}
	_ = os.Remove(hook)

	// Someone else's commit on the remote branch.
	other := filepath.Join(r.dir, "other")
	sh(t, r.dir, "clone", "-q", r.origin, other)
	sh(t, other, "checkout", "-qb", r.wt.Branch)
	writeMode(t, filepath.Join(other, "theirs.txt"), "x\n", 0o644)
	sh(t, other, "add", "-A")
	sh(t, other, "-c", "user.email=s@example.test", "-c", "user.name=S", "commit", "-qm", "theirs")
	sh(t, other, "push", "-q", "origin", r.wt.Branch)
	if got := r.ship(); got.Problem != "The branch on GitHub has commits this build doesn't. Ask Elk to bring them in, then ship again." {
		t.Errorf("diverged = %+v", got)
	}
}

// A repository with no origin (a local test repo) says so, in plain words.
func TestShipWithoutOriginSaysSo(t *testing.T) {
	r := newShipRig(t)
	sh(t, r.repo, "remote", "remove", "origin")
	if got := r.ship(); got.Problem != "This repository has no remote named origin, so Elk can't push it. Add its GitHub remote, then ship again." {
		t.Errorf("no origin = %+v", got)
	}
}

func TestShipNeverForcePushes(t *testing.T) {
	r := newShipRig(t)
	r.ship()
	blob, _ := os.ReadFile(r.gitLog)
	for _, l := range strings.Split(string(blob), "\n") {
		if !strings.Contains(l, "push") {
			continue
		}
		for _, f := range strings.Fields(l) {
			if f == "--force" || f == "-f" || strings.HasPrefix(f, "--force-") || strings.HasPrefix(f, "+") {
				t.Errorf("a forced push: %q", l)
			}
		}
	}
	if !strings.Contains(string(blob), "push") {
		t.Error("nothing was pushed")
	}
}

func TestShipWithoutGhSaysSo(t *testing.T) {
	r := newShipRig(t)
	r.g.GH = filepath.Join(r.dir, "no-gh-here")
	if got := r.ship(); got.Problem != "Sign in to the GitHub CLI on this Mac to open pull requests." {
		t.Errorf("ship = %+v", got)
	}
}

func TestShipNothingToShip(t *testing.T) {
	r := newShipRig(t)
	sh(t, r.wt.Dir, "reset", "-q", "--hard", r.wt.BaseSHA)
	if got := r.ship(); got.Problem != "There is nothing to ship yet." {
		t.Errorf("ship = %+v", got)
	}
}

func TestShipBodyIsRedacted(t *testing.T) {
	r := newShipRig(t)
	redact := func(s string) string { return strings.ReplaceAll(s, "sekret-token", "[redacted]") }
	shipBuild(context.Background(), r.g, r.wt, "Add a toggle", "Use sekret-token for the API.", "act-1", nil, nil, redact)
	blob, _ := os.ReadFile(r.ghLog)
	if strings.Contains(string(blob), "sekret-token") || !strings.Contains(string(blob), "[redacted]") {
		t.Errorf("gh saw: %s", blob)
	}
}

// Without the task's id the pull request could never close the build.
func TestShipWithoutAnActionIDRefuses(t *testing.T) {
	r := newShipRig(t)
	got := shipBuild(context.Background(), r.g, r.wt, "t", "s", "", nil, nil, func(s string) string { return s })
	if got.Problem == "" || len(r.ghCalls("pr create")) != 0 {
		t.Errorf("ship = %+v", got)
	}
}

// Each task the build finished is closed by the same pull request.
func TestShipBodyClosesFinishedTasks(t *testing.T) {
	r := newShipRig(t)
	r.ship()
	log, _ := os.ReadFile(r.ghLog)
	if !strings.Contains(string(log), "Closes elk:act-1\nCloses elk:act-7\n") {
		t.Errorf("body = %s", log)
	}
}

// The reviewer reads exactly the pushed range, through the source
// repository's git records.
func TestReviewDiffReadsThePushedRange(t *testing.T) {
	r := newShipRig(t)
	got := r.ship()
	writeMode(t, filepath.Join(r.wt.Dir, "later.css"), "p{}\n", 0o644)
	sh(t, r.wt.Dir, "add", "-A")
	sh(t, r.wt.Dir, "commit", "-qm", "after the push")
	diff, err := reviewDiff(context.Background(), r.wt, "origin/main", got.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "+++ b/dark.css") || strings.Contains(diff, "later.css") {
		t.Errorf("diff = %q", diff)
	}
}
