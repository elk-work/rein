//go:build !windows

package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Merge against a fake `gh`: never GitHub. The worktree is Ship's rig's.

type mergeRig struct {
	*shipRig
	prsFile, repoFile, failFile, stateFile string
}

func newMergeRig(t *testing.T) *mergeRig {
	t.Helper()
	r := &mergeRig{shipRig: newShipRig(t)}
	bin := filepath.Join(r.dir, "mergebin")
	_ = os.MkdirAll(bin, 0o755)
	r.prsFile, r.repoFile = filepath.Join(r.dir, "m-prs.json"), filepath.Join(r.dir, "m-repo.json")
	r.failFile, r.stateFile = filepath.Join(r.dir, "m-fail"), filepath.Join(r.dir, "m-state")
	r.setPRs(`[{"number":7,"url":"` + shipPR + `","state":"OPEN","isDraft":false}]`)
	r.setRepo(`{"mergeCommitAllowed":true,"rebaseMergeAllowed":true,"squashMergeAllowed":true}`)
	writeMode(t, r.stateFile, "OPEN\n", 0o644)
	writeMode(t, filepath.Join(bin, "gh"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+r.ghLog+"'\n"+
		"case \"$1 $2\" in\n"+
		"'pr list') cat '"+r.prsFile+"' ;;\n"+
		"'repo view') cat '"+r.repoFile+"' ;;\n"+
		"'pr view') cat '"+r.stateFile+"' ;;\n"+
		"'pr merge') if [ -f '"+r.failFile+"' ]; then cat '"+r.failFile+"' >&2; exit 1; fi\n"+
		"  echo MERGED > '"+r.stateFile+"' ;;\n"+
		"*) echo \"unexpected gh $*\" >&2; exit 2 ;;\n"+
		"esac\n", 0o755)
	r.g.GH = filepath.Join(bin, "gh")
	return r
}

func (r *mergeRig) setPRs(j string)  { writeMode(r.t, r.prsFile, j, 0o644) }
func (r *mergeRig) setRepo(j string) { writeMode(r.t, r.repoFile, j, 0o644) }
func (r *mergeRig) refuse(stderr string) {
	writeMode(r.t, r.failFile, stderr, 0o644)
}

func (r *mergeRig) merge() mergeResult {
	r.t.Helper()
	redact := func(s string) string { return strings.ReplaceAll(s, "sekret-token", "[redacted]") }
	return mergeBuild(context.Background(), r.g, r.wt, redact)
}

func TestMergeSquashesWhenAllowed(t *testing.T) {
	r := newMergeRig(t)
	if got := r.merge(); !got.Merged || got.PRURL != shipPR || got.Problem != "" {
		t.Fatalf("merge = %+v", got)
	}
	calls := r.ghCalls("pr merge")
	if len(calls) != 1 || calls[0] != "pr merge "+shipPR+" --squash" {
		t.Errorf("gh pr merge calls = %q", calls)
	}
	if got := r.ghCalls("pr list"); len(got) != 1 || !strings.Contains(got[0], "--head "+r.wt.Branch) {
		t.Errorf("the pull request was not looked up on the build's branch: %q", got)
	}
	if got := r.ghCalls("repo view"); len(got) != 1 || !strings.HasPrefix(got[0], "repo view elk-work/elk-v2-dummy ") {
		t.Errorf("repo view = %q", got)
	}
}

func TestMergeUsesTheRepositorysAllowedMethod(t *testing.T) {
	for _, c := range []struct{ repo, flag string }{
		{`{"mergeCommitAllowed":true,"rebaseMergeAllowed":true,"squashMergeAllowed":false}`, "--merge"},
		{`{"mergeCommitAllowed":false,"rebaseMergeAllowed":true,"squashMergeAllowed":false}`, "--rebase"},
	} {
		r := newMergeRig(t)
		r.setRepo(c.repo)
		if got := r.merge(); !got.Merged {
			t.Fatalf("%s: merge = %+v", c.flag, got)
		}
		if calls := r.ghCalls("pr merge"); len(calls) != 1 || calls[0] != "pr merge "+shipPR+" "+c.flag {
			t.Errorf("%s: gh pr merge = %q", c.flag, calls)
		}
	}
}

func TestMergeNoMethodAllowedRefuses(t *testing.T) {
	r := newMergeRig(t)
	r.setRepo(`{"mergeCommitAllowed":false,"rebaseMergeAllowed":false,"squashMergeAllowed":false}`)
	if got := r.merge(); got.Merged || !strings.Contains(got.Problem, "allows no merge method") {
		t.Fatalf("merge = %+v", got)
	}
	if n := len(r.ghCalls("pr merge")); n != 0 {
		t.Errorf("gh pr merge ran %d times", n)
	}
}

// A restart mid-merge sees the standing request again: a merged pull
// request is the merge asked for, and gh pr merge does not run again.
func TestMergeAlreadyMergedIsSuccess(t *testing.T) {
	r := newMergeRig(t)
	if got := r.merge(); !got.Merged {
		t.Fatalf("first merge = %+v", got)
	}
	r.setPRs(`[{"number":7,"url":"` + shipPR + `","state":"MERGED","isDraft":false}]`)
	if got := r.merge(); !got.Merged || got.PRURL != shipPR || got.Problem != "" {
		t.Fatalf("second merge = %+v", got)
	}
	if n := len(r.ghCalls("pr merge")); n != 1 {
		t.Errorf("gh pr merge ran %d times, want 1", n)
	}
}

// Merged by someone else between the lookup and the merge: gh refuses, the
// pull request reads MERGED, and that is success.
func TestMergeRaceWithAHandMergeIsSuccess(t *testing.T) {
	r := newMergeRig(t)
	r.refuse("X Pull request elk-work/elk-v2-dummy#7 was already merged\n")
	writeMode(t, r.stateFile, "MERGED\n", 0o644)
	if got := r.merge(); !got.Merged || got.Problem != "" {
		t.Fatalf("merge = %+v", got)
	}
}

func TestMergeRefusalCarriesGitHubsReason(t *testing.T) {
	cases := map[string]string{
		"X Pull request elk-work/elk-v2-dummy#7 is not mergeable: the base branch policy prohibits the merge.\nTo have the pull request merged after all the requirements have been met, add the `--auto` flag.\n": "GitHub didn't merge the pull request: Pull request elk-work/elk-v2-dummy#7 is not mergeable: the base branch policy prohibits the merge.",
		"X Pull request elk-work/elk-v2-dummy#7 is not mergeable: the merge commit cannot be cleanly created.\n":                                                                                                   "GitHub didn't merge the pull request: Pull request elk-work/elk-v2-dummy#7 is not mergeable: the merge commit cannot be cleanly created.",
		"GraphQL: Required status check \"build\" is failing sekret-token (mergePullRequest)\n":                                                                                                                    "GitHub didn't merge the pull request: GraphQL: Required status check \"build\" is failing [redacted] (mergePullRequest).",
		"To get started with GitHub CLI, please run:  gh auth login\n":                                                                                                                                             "Sign in to the GitHub CLI on this Mac to merge pull requests.",
	}
	for stderr, want := range cases {
		r := newMergeRig(t)
		r.refuse(stderr)
		got := r.merge()
		if got.Merged || got.Problem != want {
			t.Errorf("for %q:\n got %+v\nwant %q", stderr, got, want)
		}
	}
}

func TestMergeWithoutAnOpenPullRequestRefuses(t *testing.T) {
	r := newMergeRig(t)
	r.setPRs(`[{"number":7,"url":"` + shipPR + `","state":"CLOSED","isDraft":false}]`)
	if got := r.merge(); got.Merged || got.Problem != "This build has no open pull request to merge." {
		t.Fatalf("merge = %+v", got)
	}
	if n := len(r.ghCalls("pr merge")); n != 0 {
		t.Errorf("gh pr merge ran %d times", n)
	}
}

func TestMergeWithoutGhSaysSo(t *testing.T) {
	r := newMergeRig(t)
	r.g.GH = filepath.Join(r.dir, "no-such-gh")
	if got := r.merge(); got.Merged || got.Problem != "Sign in to the GitHub CLI on this Mac to merge pull requests." {
		t.Fatalf("merge = %+v", got)
	}
}

func TestMergeNeverForcesPastGitHub(t *testing.T) {
	r := newMergeRig(t)
	r.refuse("X Pull request is not mergeable: the base branch policy prohibits the merge.\n")
	_ = r.merge()
	for _, c := range r.ghCalls("pr merge") {
		for _, banned := range []string{"--admin", "--auto", "--delete-branch", "-d"} {
			if strings.Contains(" "+c+" ", " "+banned+" ") {
				t.Errorf("gh %s passes %s", c, banned)
			}
		}
	}
}

func TestRepoOfPR(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/elk-work/rein/pull/12":   "elk-work/rein",
		"https://ghe.example.com/team/app/pull/3":    "ghe.example.com/team/app",
		"https://github.com/elk-work/rein/issues/12": "https://github.com/elk-work/rein/issues/12",
		"not a url": "not a url",
	} {
		if got := repoOfPR(in); got != want {
			t.Errorf("repoOfPR(%q) = %q, want %q", in, got, want)
		}
	}
}
