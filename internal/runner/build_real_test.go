//go:build !windows

package runner_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/runner"
	"github.com/elk-work/rein/internal/worktree"
)

// Builds on a real repository and a real worktree manager: what a build's
// folder and branch are is git's, not a fake's.

// realRepo makes the harness's "scout" a one-commit git repository and
// returns it, with a worktree manager that cuts real worktrees from it.
func (h *harness) realRepo() (repo string, m *worktree.Manager) {
	h.t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		h.t.Skip("git is not on PATH")
	}
	repo = h.cfg.Repos["scout"]
	if err := os.MkdirAll(repo, 0o755); err != nil {
		h.t.Fatal(err)
	}
	gitIn(h.t, repo, "init", "-q", "-b", "main")
	gitIn(h.t, repo, "config", "user.email", "rein@example.test")
	gitIn(h.t, repo, "config", "user.name", "Rein Test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# app\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
	gitIn(h.t, repo, "add", "-A")
	gitIn(h.t, repo, "commit", "-qm", "initial")
	return repo, &worktree.Manager{Root: h.cfg.WorkDir}
}

func eventually(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startServer runs python's http.server on a free port with its working
// directory in dir, as an agent's dev server would, and waits until it
// serves. done closes when it exits.
func startServer(t *testing.T, dir string) (cmd *exec.Cmd, done <-chan struct{}) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not on PATH")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	// Through a shell, so the server is a grandchild as an agent's is: a
	// child of Rein's own is the agent itself, never the Preview.
	cmd = exec.Command("sh", "-c", `"$@" & wait`, "sh",
		"python3", "-m", "http.server", strings.TrimPrefix(addr, "127.0.0.1:"), "--bind", "127.0.0.1")
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal, as an agent's server; kill the group
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { _ = cmd.Wait(); close(gone) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-gone })
	eventually(t, "the server serving", time.Minute, func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	return cmd, gone
}

// A dropped build's folder goes even with the app's dev server still running
// in it: the server is stopped first, and the branch stays.
func TestBuildEndFreesWorktreeWithServerRunning(t *testing.T) {
	h := newHarness(t)
	repo, m := h.realRepo()
	b := h.buildElk(nil)
	h.startLoop(runner.Options{Worktrees: m})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	dir := filepath.Join(h.cfg.WorkDir, "bld-1")
	_, serverGone := startServer(t, dir)

	b.push(map[string]any{"status": "cancelled"})
	eventually(t, "the folder removed", time.Minute, func() bool { _, err := os.Stat(dir); return os.IsNotExist(err) })
	select {
	case <-serverGone:
	case <-time.After(10 * time.Second):
		t.Fatal("the dev server outlived its build")
	}
	if !strings.Contains(gitIn(t, repo, "branch", "--list", buildBranch), buildBranch) {
		t.Error("the build's branch went with its folder")
	}
}

// A fresh session on a branch that already holds the build's commits (a
// Continue after Drop whose session is gone) is told to read them first.
func TestFreshStartOnAnExistingBranchSaysSo(t *testing.T) {
	h := newHarness(t)
	repo, m := h.realRepo()
	base := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-qb", buildBranch)
	if err := os.WriteFile(filepath.Join(repo, "dark.css"), []byte("body{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "dark mode")
	gitIn(t, repo, "checkout", "-q", "main")
	h.buildElk(nil)
	h.startLoop(runner.Options{Worktrees: m})
	s := h.session(0)
	want := "This build continues on its branch. Read `git log --oneline " + base + "..HEAD` and `git diff " + base +
		"` first to see what was done."
	if sp := s.Spec(); sp.ResumeID != "" || !strings.HasSuffix(sp.Prompt, "\n\n"+want) {
		t.Errorf("fresh start = resume %q prompt %q", sp.ResumeID, sp.Prompt)
	}
}

// previewPorts is every preview_port update_build sent: the port, or 0 for
// an explicit null.
func (h *harness) previewPorts() []int {
	var out []int
	for _, c := range h.elk.CallsTo("update_build") {
		v, ok := c.Args["preview_port"]
		if !ok {
			continue
		}
		f, _ := v.(float64)
		out = append(out, int(f))
	}
	return out
}

// previewURLs is every preview_url update_build sent, "" for null.
func (h *harness) previewURLs() []string {
	var out []string
	for _, c := range h.elk.CallsTo("update_build") {
		if v, ok := c.Args["preview_url"]; ok {
			s, _ := v.(string)
			out = append(out, s)
		}
	}
	return out
}

// Preview follows the app: the port once it serves, null once it stops, and
// nothing in between however often the Mac looks.
func TestPreviewReportsOnlyChanges(t *testing.T) {
	old := *runner.BuildTick
	*runner.BuildTick = 100 * time.Millisecond
	t.Cleanup(func() { *runner.BuildTick = old })
	h := newHarness(t)
	_, m := h.realRepo()
	h.buildElk(nil)
	h.startLoop(runner.Options{Worktrees: m})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	time.Sleep(500 * time.Millisecond)
	if got := h.previewPorts(); len(got) != 0 {
		t.Fatalf("preview before any server = %v", got)
	}
	cmd, gone := startServer(t, filepath.Join(h.cfg.WorkDir, "bld-1"))
	eventually(t, "the preview port", 90*time.Second, func() bool { return len(h.previewPorts()) == 1 })
	if h.previewPorts()[0] <= 0 {
		t.Fatalf("preview = %v", h.previewPorts())
	}
	if got, want := h.previewURLs()[0], "http://127.0.0.1:"+strconv.Itoa(h.previewPorts()[0])+"/"; got != want {
		t.Errorf("preview_url = %q, want %q", got, want)
	}
	time.Sleep(time.Second)
	if got := h.previewPorts(); len(got) != 1 {
		t.Fatalf("an unchanged preview was sent again: %v", got)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-gone
	eventually(t, "the preview cleared", 90*time.Second, func() bool { return len(h.previewPorts()) == 2 })
	if got := h.previewPorts(); got[1] != 0 {
		t.Errorf("preview after the server stopped = %v, want null", got)
	}
	if got := h.previewURLs(); got[1] != "" {
		t.Errorf("preview_url after the server stopped = %q, want null", got)
	}
}
