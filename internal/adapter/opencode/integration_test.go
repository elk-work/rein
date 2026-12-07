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
	models := map[string]bool{}
	ended := false
	for ev := range sess.Events() {
		if strings.Contains(ev.Text, key) {
			t.Fatal("an event carried the key")
		}
		switch ev.Kind {
		case adapter.EventUsage:
			models[ev.Usage.Model] = true
		case adapter.EventPermissionRequest:
			_ = sess.Respond(context.Background(), adapter.PermissionResponse{ID: ev.Permission.ID, Allow: true})
		case adapter.EventTurnEnd:
			t.Logf("turn end: %+v", *ev.TurnEnd)
			ended = true
		}
		if ended {
			break
		}
	}
	_ = sess.Interrupt(context.Background())
	if !ended {
		t.Fatal("no turn end")
	}
	body, err := os.ReadFile(filepath.Join(repo, "hello.txt"))
	if err != nil || !strings.Contains(string(body), "Hello from Elk") {
		t.Fatalf("hello.txt = %q, %v", body, err)
	}
	if !models["openrouter/google/gemini-4-neon"] || !models["openrouter/amazon/ergo-1.0"] {
		t.Errorf("usage models = %v, want both the plan and the do model", models)
	}
}
