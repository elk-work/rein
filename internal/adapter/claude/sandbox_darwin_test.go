package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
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

// A session started with Sandbox runs its CLI under sandbox-exec, keeps it for
// a resume, and marks its asks: anything but what sends work or data off this
// Mac is unattended, and the Bash description is the ask's plain sentence.
func TestSandboxedSessionMarksItsAsks(t *testing.T) {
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
		if !p.Sandboxed || p.Unattended != c.want || p.Plain != "Start the preview" {
			t.Errorf("%s: ask = %+v, want sandboxed, unattended %v, plain", c.command, *p, c.want)
		}
	}
}
