package runner

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/worktree"
)

// Of the repository's settings, deny and ask by their exact names; a file
// that does not parse, whose lists are not string lists, or that spells a key
// Claude Code reads in another case (Go would fold "Deny" into deny) is not
// read at all: Rein's own denies stay and the run starts.
func TestExactLists(t *testing.T) {
	got, ok := exactLists([]byte(`{"permissions": {"allow": ["Bash"], "deny": ["Read(./x)"], "ask": [], "defaultMode": "bypassPermissions"},
		"hooks": {}, "env": {"A": "b"}, "apiKeyHelper": "k"}`))
	if want := map[string][]string{"deny": {"Read(./x)"}}; !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("exactLists = %v, %v; want %v", got, ok, want)
	}
	for _, bad := range []string{
		`{not json`,
		`{"permissions": {"deny": "Read(x)"}}`,
		`{"permissions": [1]}`,
		`{"permissions": {"deny": ["Read(./x)"], "Deny": null}}`,
		`{"PERMISSIONS": {"ASK": ["Bash(rm:*)"]}}`,
		`{"permissions": {"deny": ["Read(./x)"]}, "Permissions": {"deny": []}}`,
	} {
		if got, ok := exactLists([]byte(bad)); ok {
			t.Errorf("%s: read as %v", bad, got)
		}
	}
}

// A git read that fails is not a read: the build tries again at its next
// session instead of keeping no lists for its whole life.
func TestAFailedListReadIsNotRead(t *testing.T) {
	wt := &worktree.Worktree{Dir: t.TempDir(), Repo: t.TempDir(), RunID: "r", BaseSHA: strings.Repeat("a", 40)}
	var logged []string
	lists, read := repoLists(context.Background(), wt, func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) })
	if read || len(lists) != 0 || len(logged) != 1 {
		t.Errorf("repoLists = %v, read %v, log %q; want no lists, not read, one log line", lists, read, logged)
	}
}
