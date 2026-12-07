package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Claude Code starts inside the profile, which keeps the person's own
// settings out of its reach.
func TestClaudeStartsInTheSandbox(t *testing.T) {
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	wt := policyWorktree(t)
	if out, err := exec.Command("git", "init", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	argv, err := sandboxArgv(t.Context(), wt, []string{bin, "--version"})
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
	home, _ := os.UserHomeDir()
	settings := filepath.Join(home, ".claude", "settings.json")
	sh, err := sandboxArgv(t.Context(), wt, []string{"/bin/sh", "-c", "echo >> " + settings})
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(sh[0], sh[1:]...).Run(); err == nil {
		t.Errorf("the sandbox let a session write %s", settings)
	}
}
