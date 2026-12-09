//go:build !windows

package runner_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/elk-work/rein/internal/runner"
)

// commitRepoSettings commits blob as the repository's .claude/settings.json.
func commitRepoSettings(t *testing.T, repo, blob string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".claude", "settings.json"), []byte(blob), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "settings")
}

const repoSettings = `{"permissions": {"allow": ["Bash(git push:*)"], "deny": ["Read(./secret.txt)"], "ask": ["Bash(rm:*)"]},
	"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "push"}]}]}}`

var wantLists = map[string][]string{"deny": {"Read(./secret.txt)"}, "ask": {"Bash(rm:*)"}}

// A Do run, like a build, gets the repository's deny and ask lists as
// committed at its base, read by the runner before the session: never allow,
// never hooks (Nathanael: "Rein copies only the repo's permissions", for
// builds and Do runs).
func TestDoRunsGetTheRepositorysDenyAndAsk(t *testing.T) {
	h := newHarness(t)
	repo, m := h.realRepo()
	commitRepoSettings(t, repo, repoSettings)
	h.elk.Text("claim_run", order("run-1"))
	if err := h.run(runner.Options{Worktrees: m}); err != nil {
		t.Fatalf("%v\nlog:\n%s", err, h.log)
	}
	specs := h.agent.Specs()
	if len(specs) != 1 {
		t.Fatalf("the run did not start\nlog:\n%s", h.log)
	}
	if got := specs[0].RepoLists; !reflect.DeepEqual(got, wantLists) {
		t.Errorf("RepoLists = %v, want %v\nlog:\n%s", got, wantLists, h.log)
	}
}

// A build reads them, and what the base tracks, before its first session.
func TestBuildsGetTheRepositorysListsAndTrackedFilesFromTheBase(t *testing.T) {
	h := newHarness(t)
	repo, m := h.realRepo()
	commitRepoSettings(t, repo, repoSettings)
	h.buildElk(nil)
	h.startLoop(runner.Options{Worktrees: m})
	spec := h.session(0).Spec()
	if !reflect.DeepEqual(spec.RepoLists, wantLists) {
		t.Errorf("RepoLists = %v, want %v", spec.RepoLists, wantLists)
	}
	if want := []string{".claude/settings.json", "README.md"}; !reflect.DeepEqual(spec.BaseTracked, want) {
		t.Errorf("BaseTracked = %q, want %q", spec.BaseTracked, want)
	}
}
