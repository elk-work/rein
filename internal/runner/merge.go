package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os/exec"
	"strings"

	"github.com/elk-work/rein/internal/worktree"
)

// Merge (scout 1014): the builder taps Merge on a session whose pull request
// is open and confirms, Elk says `merge: true` on run_inbox, and Rein merges
// the build's pull request with the GitHub sign-in this Mac already has. No
// new credential and no session: the tap and its confirm were the ask, and
// nothing merges without it.
//
// Rein never records the merge. GitHub's pull_request closed+merged delivery
// reaches Elk's GitHub connector, which closes the build as Shipped; the Mac
// only ends the request (update_build merge_done) and, on a refusal, says
// GitHub's reason. Merging an already-merged pull request is success, so a
// restart that sees the standing request again does no harm.

// mergeResult is a merge's outcome: Merged with the pull request's URL, or
// Problem, the sentence the builder reads.
type mergeResult struct {
	PRURL   string
	Merged  bool
	Problem string
}

// mergeFunc is Merge's `gh pr merge`; tests replace it.
var mergeFunc = mergeBuild

// mergeMethods are gh pr merge's method flags in the order Rein prefers
// them, each with the `gh repo view` field that allows it.
var mergeMethods = []struct{ flag, field string }{
	{"--squash", "squashMergeAllowed"},
	{"--merge", "mergeCommitAllowed"},
	{"--rebase", "rebaseMergeAllowed"},
}

// mergeBuild merges wt's branch's pull request with the first merge method
// the repository allows, squash preferred. The pull request is the one on
// the build's branch, as Elk's own pr_url is (gh-connector matches a build's
// pull request on its branch, and Ship opens it from that branch).
func mergeBuild(ctx context.Context, g GitHubLanding, wt *worktree.Worktree, redact func(string) string) mergeResult {
	git, gh := orDefault(g.Git, "git"), orDefault(g.GH, "gh")
	// gh reads the repository's remotes: pin it to the repository's own git
	// records, never the worktree's .git the agent can rewrite.
	dir, pinned, _, err := wt.PinnedGit(ctx, git)
	if err != nil {
		return mergeResult{Problem: "Elk couldn't merge the pull request: " + redact(err.Error()) + "."}
	}
	env := append(pinned, "GIT_TERMINAL_PROMPT=0")
	run := func(args ...string) (string, error) { return g.runEnv(ctx, dir, env, gh, args...) }

	// 1. The branch's pull request: open, or already merged.
	out, err := run("pr", "list", "--head", wt.Branch, "--state", "all", "--json", "number,url,state,isDraft", "--limit", "50")
	if err != nil {
		return mergeResult{Problem: ghProblem(err, out, "GitHub couldn't find the pull request", redact)}
	}
	var prs []PullRequest
	if json.Unmarshal([]byte(out), &prs) != nil {
		return mergeResult{Problem: "Elk couldn't read this build's pull requests from GitHub."}
	}
	var url string
	for _, pr := range prs {
		if pr.State == "MERGED" {
			return mergeResult{PRURL: pr.URL, Merged: true} // a restart mid-merge, or merged by hand
		}
		if pr.State == "OPEN" && url == "" {
			url = pr.URL
		}
	}
	if url == "" {
		return mergeResult{Problem: "This build has no open pull request to merge."}
	}

	// 2. The repository's allowed methods, squash first.
	out, err = run("repo", "view", repoOfPR(url), "--json", "squashMergeAllowed,mergeCommitAllowed,rebaseMergeAllowed")
	if err != nil {
		return mergeResult{PRURL: url, Problem: ghProblem(err, out, "GitHub couldn't say how this repository merges", redact)}
	}
	var allowed map[string]bool
	if json.Unmarshal([]byte(out), &allowed) != nil {
		return mergeResult{PRURL: url, Problem: "Elk couldn't read how this repository merges pull requests."}
	}
	flag := ""
	for _, m := range mergeMethods {
		if allowed[m.field] {
			flag = m.flag
			break
		}
	}
	if flag == "" {
		return mergeResult{PRURL: url, Problem: "This repository allows no merge method on GitHub, so Elk can't merge the pull request."}
	}

	// 3. Merge. Never --admin, --auto or --delete-branch: GitHub's rules
	// decide, and the build's folder keeps its branch.
	out, err = run("pr", "merge", url, flag)
	if err == nil {
		return mergeResult{PRURL: url, Merged: true}
	}
	// Merged meanwhile (another device, the builder by hand), or gh says
	// "already merged": either is the merge the builder asked for.
	if st, verr := run("pr", "view", url, "--json", "state", "--jq", ".state"); verr == nil && strings.TrimSpace(st) == "MERGED" {
		return mergeResult{PRURL: url, Merged: true}
	}
	return mergeResult{PRURL: url, Problem: ghProblem(err, out, "GitHub didn't merge the pull request", redact)}
}

// ghProblem says why a gh call failed, in one sentence: a missing or
// signed-out GitHub CLI says how to fix it, anything else carries GitHub's
// own first line after lead.
func ghProblem(err error, out, lead string, redact func(string) string) string {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) ||
		containsAny(out, "gh auth login", "not logged", "authentication required", "HTTP 401") {
		return "Sign in to the GitHub CLI on this Mac to merge pull requests."
	}
	reason := strings.TrimSpace(errLine(err, out))
	// gh marks a failure with a leading "X ".
	reason = strings.TrimSpace(strings.TrimPrefix(reason, "X "))
	reason = strings.TrimSuffix(reason, ".")
	return lead + ": " + redact(reason) + "."
}

// repoOfPR is OWNER/REPO (with its host, for GitHub Enterprise) from a pull
// request URL, or the URL itself when it is not one.
func repoOfPR(url string) string {
	rest, ok := strings.CutPrefix(url, "https://")
	if !ok {
		return url
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 5 || parts[3] != "pull" {
		return url
	}
	if parts[0] == "github.com" {
		return parts[1] + "/" + parts[2]
	}
	return parts[0] + "/" + parts[1] + "/" + parts[2]
}
