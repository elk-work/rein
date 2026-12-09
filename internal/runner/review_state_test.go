package runner

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/secretenv"
)

func TestReviewCheckpointExcludesRuntimeCredentials(t *testing.T) {
	dir := t.TempDir()
	qr := &queueRunner{sessionCosts: map[string]float64{"session-1": 0.5}, r: &Runner{opts: Options{StateDir: dir}}}
	qr.redact.Store(secretenv.NewRedactor(map[string]string{"TEST": "private-test-value"}))
	c := reviewCont{round: 2, wo: &elk.WorkOrder{RunID: "run-1"}, sessionID: "session-1", sentBack: "private-test-value",
		spec: adapter.RunSpec{Env: map[string]string{"KEY": "environment-value"}, ProviderKey: "provider-value",
			MCPServers: map[string]any{"server": "connector-value"}, Settings: map[string]string{"key": "setting-value"}}}
	if err := qr.saveReview(c); err != nil {
		t.Fatal(err)
	}
	path := reviewFile(dir, "run-1")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"private-test-value", "environment-value", "provider-value", "connector-value", "setting-value"} {
		if strings.Contains(string(b), s) {
			t.Fatal("checkpoint contains runtime credentials")
		}
	}
	var saved pendingReview
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.SessionCosts["session-1"] != 0.5 {
		t.Fatal("lost reported session cost in review checkpoint")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows does not expose Unix permission bits.
	if info.Mode().Perm()&0077 != 0 && os.PathSeparator != '\\' {
		t.Fatalf("checkpoint mode: %v", info.Mode())
	}
}

// A Do run's revision after a daemon restart keeps the repository's deny and
// ask lists its first session read at the base: they ride the saved review
// and are put back on the rebuilt spec, never read again.
func TestRevisionAfterRestartKeepsTheRepositorysLists(t *testing.T) {
	dir := t.TempDir()
	qr := &queueRunner{r: &Runner{opts: Options{StateDir: dir}}}
	qr.redact.Store(secretenv.NewRedactor(nil))
	lists := map[string][]string{"deny": {"Read(./secret.txt)"}, "ask": {"Bash(rm:*)"}}
	c := reviewCont{round: 1, wo: &elk.WorkOrder{RunID: "run-1"}, spec: adapter.RunSpec{WorktreeDir: dir, RepoLists: lists}}
	if err := qr.saveReview(c); err != nil {
		t.Fatal(err)
	}
	// The restart: a new runner reads the checkpoint back.
	b, err := os.ReadFile(reviewFile(dir, "run-1"))
	if err != nil {
		t.Fatal(err)
	}
	var saved pendingReview
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	after := &queueRunner{r: &Runner{opts: Options{StateDir: dir}}}
	if got := after.restoredSpec(saved).RepoLists; !reflect.DeepEqual(got, lists) {
		t.Errorf("restored RepoLists = %v, want %v", got, lists)
	}
}
