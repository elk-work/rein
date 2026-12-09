package claude

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/sandbox"
)

// policyWorktree is a real folder, so symlinks and case resolve as on disk.
func policyWorktree(t *testing.T) string {
	t.Helper()
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

// Claude Code starts inside the profile, which keeps the person's own
// settings out of its reach.
func TestClaudeStartsInTheSandbox(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir()) // Rein\'s cache, never the live one
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	wt := policyWorktree(t)
	if out, err := exec.Command("git", "init", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	argv, _, err := sandboxArgv(t.Context(), wt, "", []string{bin, "--version"})
	if err != nil {
		t.Fatal(err)
	}
	if argv[0] != "/usr/bin/sandbox-exec" || argv[3] != bin {
		t.Fatalf("argv = %q", argv[:4])
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = wt
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "Claude Code") {
		t.Fatalf("claude --version in the sandbox: %v %s", err, out)
	}
	// Opened for appending, nothing written: harmless if the sandbox fails.
	home, _ := os.UserHomeDir()
	for _, f := range []string{".claude.json", ".claude/settings.json", ".claude/shell-snapshots/x"} {
		sh, _, err := sandboxArgv(t.Context(), wt, "", []string{"/bin/sh", "-c", ": >> " + filepath.Join(home, f)})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.Command(sh[0], sh[1:]...).Run(); err == nil {
			t.Errorf("the sandbox let a session write ~/%s", f)
		}
	}
	projects := filepath.Join(home, ".claude", "projects", nonAlnum.ReplaceAllString(wt, "-"))
	t.Cleanup(func() { _ = os.RemoveAll(projects) })
	sh, _, _ := sandboxArgv(t.Context(), wt, "", []string{"/bin/sh", "-c", "mkdir -p " + projects + " && : > " + projects + "/x.jsonl"})
	if out, err := exec.Command(sh[0], sh[1:]...).CombinedOutput(); err != nil {
		t.Errorf("the sandbox kept a session from its own transcripts: %v %s", err, out)
	}
}

// A session started with Sandbox runs its CLI under sandbox-exec, keeps it for
// a resume, and marks its asks: anything but what sends work or data off this
// Mac is unattended, and the Bash description is the ask's plain sentence.
func TestSandboxedSessionMarksItsAsks(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir()) // Rein\'s cache, never the live one
	ask := func(id, command, description string) string {
		return `{"type":"control_request","request_id":"` + id + `","request":{"subtype":"can_use_tool","tool_name":"Bash",` +
			`"input":{"command":"` + command + `","description":"` + description + `"},"tool_use_id":"tu-` + id + `"}}`
	}
	for _, c := range []struct {
		command string
		want    bool
	}{
		{"(python3 -m http.server 8080 &) ; sleep 2", true},
		{"rm -rf build && (git push origin main)", false},
	} {
		s := startLive(t, liveStub(t, `echo '`+ask("r1", c.command, "Start the preview")+`'`), adapter.RunSpec{Sandbox: true})
		if !s.Sandboxed() || s.argv[0] != "/usr/bin/sandbox-exec" {
			t.Fatalf("sandboxed %v argv %q, want the CLI under sandbox-exec", s.Sandboxed(), s.argv[:2])
		}
		p := nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest).Permission
		if wantSends := map[bool]string{true: "", false: "push"}[c.want]; p.Sends != wantSends {
			t.Errorf("%s: Sends = %q, want %q", c.command, p.Sends, wantSends)
		}
		if !p.Sandboxed || p.Unattended != c.want || p.Plain != "Start the preview" {
			t.Errorf("%s: ask = %+v, want sandboxed, unattended %v, plain", c.command, *p, c.want)
		}
	}
}

// A profile sandbox-exec refuses: the session starts as before, says it is
// not sandboxed and why, and its asks are not marked for the sandbox.
func TestSandboxThatFailsFallsBack(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir()) // Rein\'s cache, never the live one
	defer func(w func(context.Context, string, []string) ([]string, error)) { wrapSandbox = w }(wrapSandbox)
	wrapSandbox = func(ctx context.Context, _ string, argv []string) ([]string, error) {
		return sandbox.Wrap(ctx, "(version 1)\n(not-a-rule)", argv)
	}
	s := startLive(t, liveStub(t, `echo '`+canUse("r1", "(python3 -m http.server &)")+`'`), adapter.RunSpec{Sandbox: true})
	if s.Sandboxed() || s.argv[0] == sandbox.Exe {
		t.Fatalf("sandboxed %v argv %q, want the CLI as before", s.Sandboxed(), s.argv[0])
	}
	if why := s.SandboxFailure(); !strings.Contains(why, "does not start with the profile") || !strings.Contains(why, "not-a-rule") {
		t.Errorf("SandboxFailure = %q, want sandbox-exec's own reason", why)
	}
	p := nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest).Permission
	if p.Sandboxed || p.Unattended {
		t.Errorf("ask = %+v, want neither sandboxed nor unattended", *p)
	}
}

// A linked worktree is refused outright when the sandbox is asked for: no
// profile can hold it, and the session does not run unsandboxed instead.
func TestSandboxRefusesALinkedWorktree(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	real := policyWorktree(t)
	link := filepath.Join(t.TempDir(), "wt")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	a := &Adapter{Binary: liveStub(t, ""), DisableWatchdog: true}
	_, err := a.Start(t.Context(), adapter.RunSpec{WorktreeDir: link, Live: true, Sandbox: true, Prompt: "go",
		PermissionMode: adapter.PermissionFull})
	if !errors.Is(err, sandbox.ErrSymlinkRoot) {
		t.Fatalf("Start = %v, want ErrSymlinkRoot", err)
	}
}

// Claude's profile is built with the run's source repository, and denies
// git's pointers in the worktree's entry (B7 review, round 4).
func TestClaudeProfileDeniesGitsPointers(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	root := policyWorktree(t)
	main, work := filepath.Join(root, "main"), filepath.Join(root, "linked")
	for _, args := range [][]string{{"init", "-q", main}, {"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "i"},
		{"-C", main, "worktree", "add", "-q", "-b", "b", work}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	defer func(w func(context.Context, string, []string) ([]string, error)) { wrapSandbox = w }(wrapSandbox)
	var profile string
	wrapSandbox = func(_ context.Context, p string, argv []string) ([]string, error) { profile = p; return argv, nil }
	if _, _, err := sandboxArgv(t.Context(), work, main, []string{"/usr/bin/true"}); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(main, ".git", "worktrees", "linked")
	for _, p := range []string{filepath.Join(entry, "commondir"), filepath.Join(entry, "config.worktree")} {
		if !strings.Contains(profile, `(deny file-write* (subpath "`+p+`"))`) {
			t.Errorf("the profile does not deny %s:\n%s", p, profile)
		}
	}
}
