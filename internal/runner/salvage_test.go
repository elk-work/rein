package runner_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/elk/elktest"
	"github.com/elk-work/rein/internal/runner"
	"github.com/elk-work/rein/internal/worktree"
)

type dirtyWorktrees struct {
	*worktree.Manager
	failSave bool
	clean    bool
}

func (m *dirtyWorktrees) Create(ctx context.Context, req worktree.Request) (*worktree.Worktree, error) {
	wt, err := m.Manager.Create(ctx, req)
	if err != nil {
		return nil, err
	}
	if m.clean {
		return wt, nil
	}
	for name, text := range map[string]string{"tracked": "changed\n", "new": "untracked\n"} {
		if err := os.WriteFile(filepath.Join(wt.Dir, name), []byte(text), 0o600); err != nil {
			return nil, err
		}
	}
	return wt, nil
}
func (m *dirtyWorktrees) Salvage(ctx context.Context, wt *worktree.Worktree, dest string) (string, error) {
	if m.failSave {
		return "", errors.New("disk full")
	}
	return m.Manager.Salvage(ctx, wt, dest)
}

func TestStuckCleanupSalvagesWorkAndReportsLocation(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		fail, clean, cancelled bool
	}{
		{name: "saved"}, {name: "save failure keeps worktree", fail: true}, {name: "clean", clean: true}, {name: "cancelled", cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fail := tc.fail
			h := newHarness(t)
			repo := h.cfg.Repos["scout"]
			if err := os.MkdirAll(repo, 0o700); err != nil {
				t.Fatal(err)
			}
			salvageGitIn(t, repo, "init", "-q", "-b", "main")
			salvageGitIn(t, repo, "config", "user.email", "rein@example.test")
			salvageGitIn(t, repo, "config", "user.name", "Rein Test")
			// Recovery asserts exact bytes, independent of the host Git line-ending defaults.
			salvageGitIn(t, repo, "config", "core.autocrlf", "false")
			if err := os.WriteFile(filepath.Join(repo, "tracked"), []byte("base\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			salvageGitIn(t, repo, "add", ".")
			salvageGitIn(t, repo, "commit", "-qm", "base")
			m := &dirtyWorktrees{Manager: &worktree.Manager{Root: h.cfg.WorkDir, LiveProcesses: func(string) ([]string, error) { return nil, nil }}, failSave: fail, clean: tc.clean}
			h.elk.Text("claim_run", order("run-1"))
			h.agent.StartErr = errors.New("agent failed")
			if tc.cancelled {
				h.agent.StartErr = nil
				h.agent.Script = []adapter.Event{{Kind: adapter.EventQuestion, Text: "question"}}
				n := 0
				var mu sync.Mutex
				h.elk.Handle("report_progress", func(map[string]any) elktest.Reply {
					mu.Lock()
					defer mu.Unlock()
					n++
					if n <= 2 {
						return elktest.Reply{Text: "Progress recorded on `run-1`. Lease refreshed."}
					}
					return elktest.Reply{Text: "Not recorded: The user cancelled this run — STOP work on it now."}
				})
			}
			logs := openRunLogs(t)
			if err := h.run(runner.Options{Logs: logs, Worktrees: m}); err != nil {
				t.Fatal(err)
			}
			meta, err := logs.ReadMeta("run-1")
			if err != nil {
				t.Fatal(err)
			}
			if fail {
				if _, err := os.Stat(filepath.Join(meta.Worktree, "new")); err != nil {
					t.Fatalf("lost work: %v", err)
				}
				if !meta.ReapPending {
					t.Fatal("no retry scheduled")
				}
				m.failSave = false
				emptyQueue(h)
				h.elk.Text("claim_run", `Queue "`+queue+`" is clear: no runs waiting in "`+space+`".`)
				met, err := h.runLoopUntil(runner.Options{Logs: logs, Worktrees: m, ReapRetryInterval: time.Millisecond}, 10*time.Second, func() bool {
					meta, err := logs.ReadMeta("run-1")
					return err == nil && !meta.ReapPending
				})
				if err != nil || !met {
					t.Fatalf("deferred reap did not recover: %v", err)
				}
			}
			dest := filepath.Join(logs.Dir, "run-1.salvage")
			if tc.clean {
				if _, err := os.Stat(dest); !os.IsNotExist(err) {
					t.Fatalf("clean worktree created salvage: %v", err)
				}
				if _, err := os.Stat(meta.Worktree); !os.IsNotExist(err) {
					t.Fatalf("clean worktree not removed: %v", err)
				}
				return
			}
			sentence := "Uncommitted work saved at " + dest + "."
			if !fail && !tc.cancelled && !strings.Contains(h.submitted().Arg("deliverable"), sentence) {
				t.Fatal("Elk report did not name salvage folder")
			}
			records, err := logs.Records("run-1")
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, rec := range records {
				if rec.Text == sentence {
					found = true
				}
			}
			if !found {
				t.Fatalf("run log did not contain same sentence: %#v\n%s", records, h.log)
			}
			if _, err := os.Stat(meta.Worktree); !os.IsNotExist(err) {
				t.Fatalf("worktree not reaped: %v", err)
			}
			salvageGitIn(t, repo, "apply", filepath.Join(dest, "changes.patch"))
			if data, err := os.ReadFile(filepath.Join(repo, "tracked")); err != nil || string(data) != "changed\n" {
				t.Fatalf("patch recovery: %q %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(dest, "untracked", "new")); err != nil || string(data) != "untracked\n" {
				t.Fatalf("untracked recovery: %q %v", data, err)
			}
		})
	}
}

func salvageGitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}
