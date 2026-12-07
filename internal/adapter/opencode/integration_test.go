//go:build integration

// Against the real binary, on the developer's own OpenRouter key:
//
//	OPENROUTER_API_KEY=... go test -tags integration ./internal/adapter/opencode/
//
// Not in the PR gate: it needs OpenCode 2.4.5 or later and spends real
// credit (a few cents). Run it after an OpenCode upgrade, to find out whether
// the recordings in testdata/ are still true.
package opencode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

func TestIntegrationPlanThenBuild(t *testing.T) {
	key := os.Getenv("OPENROUTER_API_KEY")
	if key == "" {
		t.Skip("OPENROUTER_API_KEY is not set")
	}
	a := New()
	a.Root = t.TempDir()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("opencode is not ready on this machine: %v", err)
	}
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=p@x", "-c", "user.name=p", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	sess, err := a.Start(context.Background(), adapter.RunSpec{
		RunID:          "integration-plan-build",
		WorktreeDir:    repo,
		Live:           true,
		Prompt:         "Create hello.txt containing exactly the line: Hello from Elk",
		PermissionMode: adapter.PermissionFull,
		PlanModel:      "openrouter/google/gemini-4-neon",
		Model:          "openrouter/amazon/ergo-1.0",
		ProviderKeys:   map[string]string{"openrouter": key},
		Timeouts:       adapter.Timeouts{Startup: 2 * time.Minute, Idle: 3 * time.Minute},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	models, texts, te := driveTurn(t, sess, key)
	_ = sess.Interrupt(context.Background())
	if te == nil {
		t.Fatal("no turn end")
	}
	// The plan step neither asks nor talks about modes: the go-ahead is
	// automatic (planNote).
	for _, said := range texts {
		low := strings.ToLower(said)
		if strings.Contains(low, "plan mode") || strings.Contains(low, "switch") || strings.Contains(low, "build agent") {
			t.Errorf("the agent talked about modes: %q", said)
		}
	}
	body, err := os.ReadFile(filepath.Join(repo, "hello.txt"))
	if err != nil || !strings.Contains(string(body), "Hello from Elk") {
		t.Fatalf("hello.txt = %q, %v", body, err)
	}
	if !models["openrouter/google/gemini-4-neon"] || !models["openrouter/amazon/ergo-1.0"] {
		t.Errorf("usage models = %v, want both the plan and the do model", models)
	}
}

// driveTurn reads one turn, allowing every ask: the models its usage was put
// on, what the agent said, and its end (nil for none).
func driveTurn(t *testing.T, sess adapter.Session, key string) (map[string]bool, []string, *adapter.TurnEnd) {
	t.Helper()
	models := map[string]bool{}
	var texts []string
	for ev := range sess.Events() {
		if strings.Contains(ev.Text, key) {
			t.Fatal("an event carried the key")
		}
		switch ev.Kind {
		case adapter.EventText:
			texts = append(texts, ev.Text)
			t.Logf("said: %s", ev.Text)
		case adapter.EventUsage:
			models[ev.Usage.Model] = true
		case adapter.EventPermissionRequest:
			t.Logf("ask: %s (%s)", ev.Permission.Summary, ev.Permission.Kind)
			_ = sess.Respond(context.Background(), adapter.PermissionResponse{ID: ev.Permission.ID, Allow: true})
		case adapter.EventTurnEnd:
			t.Logf("turn end: %+v", *ev.TurnEnd)
			return models, texts, ev.TurnEnd
		}
	}
	return models, texts, nil
}

// integrationStart is a's session on a fresh repository, on the developer's
// key, or a skip.
func integrationStart(t *testing.T, spec adapter.RunSpec) (*Adapter, adapter.Session, string) {
	t.Helper()
	key := os.Getenv("OPENROUTER_API_KEY")
	if key == "" {
		t.Skip("OPENROUTER_API_KEY is not set")
	}
	a := New()
	a.Root = t.TempDir()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("opencode is not ready on this machine: %v", err)
	}
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=p@x", "-c", "user.name=p", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	spec.WorktreeDir, spec.Live, spec.PermissionMode = repo, true, adapter.PermissionFull
	spec.ProviderKeys = map[string]string{"openrouter": key}
	spec.Timeouts = adapter.Timeouts{Startup: 2 * time.Minute, Idle: 3 * time.Minute}
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return a, sess, key
}

// A goal runs to met under its prompt, in one turn.
func TestIntegrationGoal(t *testing.T) {
	_, sess, key := integrationStart(t, adapter.RunSpec{RunID: "integration-goal",
		Prompt: "Reply with just the word ready.", Model: "openrouter/amazon/ergo-1.0"})
	defer sess.Interrupt(context.Background())
	if _, _, te := driveTurn(t, sess, key); te == nil {
		t.Fatal("no first turn end")
	}
	if err := sess.(adapter.GoalSetter).SetGoal(context.Background(),
		"goal.txt exists in this folder and contains exactly the word done"); err != nil {
		t.Fatal(err)
	}
	_, _, te := driveTurn(t, sess, key)
	if te == nil || te.Goal != "met" {
		t.Fatalf("turn end = %+v, want the goal met", te)
	}
}

// A do model changed between turns: the session restarts on a config naming
// it, and the next turn runs on it, by OpenCode's own session store.
func TestIntegrationModelSwitch(t *testing.T) {
	spec := adapter.RunSpec{RunID: "integration-model", Prompt: "Reply with just the word one.",
		Model: "openrouter/amazon/ergo-1.0"}
	a, sess, key := integrationStart(t, spec)
	if _, _, te := driveTurn(t, sess, key); te == nil {
		t.Fatal("no first turn end")
	}
	_ = sess.Interrupt(context.Background())
	_, _ = sess.Wait()

	spec = sess.(*session).spec
	spec.Prompt, spec.ResumeID, spec.Model = "", sess.ID(), "openrouter/google/gemini-4-neon"
	resumed, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Interrupt(context.Background())
	if err := resumed.Send(context.Background(), "Reply with just the word two."); err != nil {
		t.Fatal(err)
	}
	models, _, te := driveTurn(t, resumed, key)
	if te == nil || !models[spec.Model] || len(models) != 1 {
		t.Fatalf("usage models = %v, turn end %+v", models, te)
	}
	out, err := exec.Command("sqlite3", filepath.Join(a.Root, "data", "opencode", "opencode.db"),
		"select data from session_message where type='assistant' order by seq desc limit 1").Output()
	if err != nil {
		t.Skipf("sqlite3: %v", err)
	}
	if !strings.Contains(string(out), `"id":"google/gemini-4-neon"`) {
		t.Errorf("the last step ran on %s, want gemini-4-neon", out)
	}
}
