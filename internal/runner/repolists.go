package runner

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/elk-work/rein/internal/worktree"
)

// repoLists is the deny and ask lists of the repository's
// .claude/settings.json as committed at the run's base commit, and nothing
// else of that file (adapter.RunSpec.RepoLists). It is read once, before the
// run's first session, through the source repository's own git
// ([worktree.Worktree.FileAtBase]), never through the worktree the agent can
// rewrite (B7 review, round 2).
//
//   - Never allow. Claude Code decides an allow rule before it asks Rein, so a
//     repository's `allow: ["Bash(git push:*)"]` pushed with no ask (B7
//     review). Deny and ask can only tighten.
//   - Keys by their exact names, as Claude Code's JSON parser reads them. A
//     key Go would fold into one of them ("Deny", "PERMISSIONS") makes the
//     file one Rein cannot read the way Claude Code would.
//
// No file at the base is no lists. A file Rein cannot read, or a git read
// that fails, is no lists with a log line; Rein's own denies still apply.
// read is false only when git failed (a timeout, a cancelled start), so the
// caller can try again at the next session. settings.local.json is never
// read.
func repoLists(ctx context.Context, wt *worktree.Worktree, logf func(string, ...any)) (lists map[string][]string, read bool) {
	blob, found, err := wt.FileAtBase(ctx, ".claude/settings.json")
	if err != nil {
		logf("run %s: the repository's .claude/settings.json could not be read at its base commit, so its deny and ask lists are not applied: %v", wt.RunID, err)
		return map[string][]string{}, false
	}
	if !found {
		return map[string][]string{}, true
	}
	lists, ok := exactLists(blob)
	if !ok {
		logf("run %s: .claude/settings.json at %s is not settings Rein can read; its deny and ask lists are not applied", wt.RunID, wt.BaseSHA)
		return map[string][]string{}, true
	}
	return lists, true
}

// exactLists reads permissions.deny and permissions.ask by their exact names;
// ok is false for a file that does not parse, a list that is not strings, or
// a case variant of any key on the way.
func exactLists(blob []byte) (map[string][]string, bool) {
	folded := func(m map[string]json.RawMessage, names ...string) bool {
		for k := range m {
			for _, n := range names {
				if k != n && strings.EqualFold(k, n) {
					return true
				}
			}
		}
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(blob, &top) != nil || folded(top, "permissions") {
		return nil, false
	}
	out := map[string][]string{}
	raw, ok := top["permissions"]
	if !ok || string(raw) == "null" {
		return out, true
	}
	var perms map[string]json.RawMessage
	if json.Unmarshal(raw, &perms) != nil || folded(perms, "allow", "deny", "ask") {
		return nil, false
	}
	for _, name := range []string{"deny", "ask"} {
		raw, ok := perms[name]
		if !ok || string(raw) == "null" {
			continue
		}
		var rules []string
		if json.Unmarshal(raw, &rules) != nil {
			return nil, false
		}
		if len(rules) > 0 {
			out[name] = rules
		}
	}
	return out, true
}
