package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/worktree"
)

// Ship: the builder taps Ship and confirms, and Rein pushes what the agent
// committed and opens one pull request that closes the build's task. Not the
// session: a model asked to ship can open a second pull request, forget
// `Closes elk:`, or put a secret in the body. This path is deterministic,
// idempotent (an open pull request is reused, a merged one reported) and
// redacted. Rein never commits and never force-pushes.

// shipResult is a ship's outcome: exactly one of PRURL or Problem, the
// sentence the builder reads.
type shipResult struct {
	PRURL, Problem string
	// HeadSHA is the commit the push sent, with a PRURL.
	HeadSHA string
}

// maxShipChanges is how many changed files the pull request's body lists.
const maxShipChanges = 20

// shipBuild ships wt's branch. title is the build's sentence as a pull
// request title, sentence the body's first line, actionID the task the pull
// request closes.
// alsoCloses are the build's finished tasks, each closed by the same pull
// request.
func shipBuild(ctx context.Context, g GitHubLanding, wt *worktree.Worktree, title, sentence, actionID string,
	alsoCloses []string, changes []elk.BuildChange, redact func(string) string) shipResult {
	if actionID == "" {
		return shipResult{Problem: "Elk couldn't tell which task this build belongs to, so it can't open a pull request for it."}
	}
	git, gh := orDefault(g.Git, "git"), orDefault(g.GH, "gh")

	// 1. Uncommitted work: Rein never commits it. Read in the worktree, as
	// a build's Changes are, with no config the agent can write.
	workEnv, done, err := wt.WorkGit(ctx, git)
	if err != nil {
		return shipResult{Problem: "The push failed: " + redact(err.Error()) + "."}
	}
	// A sparse index expands without the entry's own config, and says so on
	// stderr, which this output carries.
	out, err := g.runEnv(ctx, wt.Dir, workEnv, git, worktree.SafeGit("-c", "advice.sparseIndexExpanded=false", "--no-optional-locks", "status", "--porcelain")...)
	done()
	if err != nil {
		return shipResult{Problem: "The push failed: " + redact(errLine(err, out)) + "."}
	}
	for _, l := range strings.Split(out, "\n") {
		if p := strings.TrimSpace(l); p != "" && !strings.HasSuffix(p, " "+worktree.ArkDir) && !strings.HasSuffix(p, " "+worktree.ArkDir+"/") {
			return shipResult{Problem: "Elk has changes it hasn't committed. Ask it to commit, then ship again."}
		}
	}

	// 2. Push what was committed, through the source repository's own git
	// records, never forced.
	dir, pinned, ref, err := wt.PinnedGit(ctx, git)
	if err != nil {
		return shipResult{Problem: "The push failed: " + redact(err.Error()) + "."}
	}
	env := append(pinned, "GIT_TERMINAL_PROMPT=0")
	// The branch's commit, once: what is counted, pushed and reviewed is
	// that commit, whatever the branch moves to meanwhile.
	out, err = g.runEnv(ctx, dir, env, git, worktree.SafeGit("rev-parse", "--verify", ref+"^{commit}")...)
	if err != nil {
		return shipResult{Problem: "The push failed: " + redact(errLine(err, out)) + "."}
	}
	head := strings.TrimSpace(out)
	out, err = g.runEnv(ctx, dir, env, git, worktree.SafeGit("rev-list", "--count", wt.BaseSHA+".."+head)...)
	if err != nil {
		return shipResult{Problem: "The push failed: " + redact(errLine(err, out)) + "."}
	}
	if strings.TrimSpace(out) == "0" {
		return shipResult{Problem: "There is nothing to ship yet."}
	}
	if out, err = g.runEnv(ctx, dir, env, git, worktree.SafeGit("push", "origin", head+":refs/heads/"+wt.Branch)...); err != nil {
		return shipResult{Problem: pushProblem(wt.Branch, out, err, redact)}
	}

	// 3. A pull request already there: one per branch.
	if url, _ := branchPR(ctx, g, dir, env, gh, wt.Branch); url != "" {
		return shipResult{PRURL: url, HeadSHA: head}
	}

	// 4. Open one.
	args := []string{"pr", "create", "--head", wt.Branch, "--title", redact(title), "--body", redact(shipBody(sentence, changes, actionID, alsoCloses))}
	if base, ok := strings.CutPrefix(wt.BaseRef, "origin/"); ok && base != "" {
		args = append(args, "--base", base)
	}
	out, err = g.runEnv(ctx, dir, env, gh, args...)
	if err == nil {
		if url := strings.TrimSpace(lastLine(out)); strings.HasPrefix(url, "https://") {
			return shipResult{PRURL: url, HeadSHA: head}
		}
	}
	// Someone opened it meanwhile (the builder by hand, another device):
	// that one is the build's.
	url, listErr := branchPR(ctx, g, dir, env, gh, wt.Branch)
	switch {
	case url != "":
		return shipResult{PRURL: url, HeadSHA: head}
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) || errors.Is(listErr, exec.ErrNotFound) ||
		strings.Contains(out, "gh auth login") || strings.Contains(out, "not logged"):
		return shipResult{Problem: "Sign in to the GitHub CLI on this Mac to open pull requests."}
	}
	return shipResult{Problem: "GitHub couldn't open the pull request: " + redact(errLine(err, out)) + "."}
}

// branchPR is the branch's open pull request, or its merged one, "" for
// none.
func branchPR(ctx context.Context, g GitHubLanding, dir string, env []string, gh, branch string) (string, error) {
	out, err := g.runEnv(ctx, dir, env, gh, "pr", "list", "--head", branch, "--state", "all",
		"--json", "number,url,state,isDraft", "--limit", "50")
	if err != nil {
		return "", err
	}
	var prs []PullRequest
	if json.Unmarshal([]byte(out), &prs) != nil {
		return "", fmt.Errorf("could not read gh pr list")
	}
	for _, want := range []string{"OPEN", "MERGED"} {
		for _, pr := range prs {
			if pr.State == want {
				return pr.URL, nil
			}
		}
	}
	return "", nil
}

// pushProblem says why GitHub refused a push, in one sentence.
func pushProblem(branch, out string, err error, redact func(string) string) string {
	switch {
	case containsAny(out, "'origin' does not appear to be a git repository", "No such remote"):
		return "This repository has no remote named origin, so Elk can't push it. Add its GitHub remote, then ship again."
	case containsAny(out, "GH006", "protected branch", "Protected branch", "rule violations"):
		return "GitHub refused the push: " + branch + " is protected by a rule on the repository."
	case containsAny(out, "non-fast-forward", "fetch first"):
		return "The branch on GitHub has commits this build doesn't. Ask Elk to bring them in, then ship again."
	case containsAny(out, "Authentication failed", "Permission denied", "could not read Username"):
		return "This Mac couldn't sign in to GitHub to push."
	}
	return "The push failed: " + redact(errLine(err, out)) + "."
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// shipBody is the pull request's body, before redaction.
func shipBody(sentence string, changes []elk.BuildChange, actionID string, alsoCloses []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(sentence))
	if len(changes) > 0 {
		b.WriteString("\n\nChanged:\n")
		for i, c := range changes {
			if i == maxShipChanges {
				fmt.Fprintf(&b, "- and %d more\n", len(changes)-maxShipChanges)
				break
			}
			fmt.Fprintf(&b, "- %s (+%d −%d)\n", c.Path, c.Added, c.Removed)
		}
	} else {
		b.WriteString("\n")
	}
	b.WriteString("\nCloses elk:" + actionID + "\n")
	for _, id := range alsoCloses {
		if id != actionID {
			b.WriteString("Closes elk:" + id + "\n")
		}
	}
	b.WriteString("\nOpened from an Elk build.\n")
	return b.String()
}
