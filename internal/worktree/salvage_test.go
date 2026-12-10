package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func salvageGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSalvage(t *testing.T) {
	repo := t.TempDir()
	put := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	salvageGit(t, repo, "init", "-q")
	salvageGit(t, repo, "config", "user.email", "rein@example.test")
	salvageGit(t, repo, "config", "user.name", "Rein Test")
	// Recovery asserts exact bytes, independent of the host Git line-ending defaults.
	salvageGit(t, repo, "config", "core.autocrlf", "false")
	put("tracked", "original\n")
	put("binary", "\x00original")
	put(".gitignore", "ignored\n")
	salvageGit(t, repo, "add", ".")
	salvageGit(t, repo, "commit", "-qm", "base")
	m := &Manager{}
	wt := &Worktree{Dir: repo}
	dest := filepath.Join(t.TempDir(), "run.salvage")
	if got, err := m.Salvage(context.Background(), wt, dest); err != nil || got != "" {
		t.Fatalf("clean: %q, %v", got, err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("clean created a folder: %v", err)
	}
	put("tracked", "changed\n")
	put("binary", "\x00changed")
	salvageGit(t, repo, "add", "binary")
	put("new", "keep me")
	put("ignored", "do not copy")
	got, err := m.Salvage(context.Background(), wt, dest)
	if err != nil || got != dest {
		t.Fatalf("save: %q, %v", got, err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "untracked", "new")); err != nil || string(data) != "keep me" {
		t.Fatalf("untracked: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "untracked", "ignored")); !os.IsNotExist(err) {
		t.Fatal("copied ignored file")
	}
	salvageGit(t, repo, "reset", "--hard", "HEAD")
	salvageGit(t, repo, "apply", filepath.Join(dest, "changes.patch"))
	for name, want := range map[string]string{"tracked": "changed\n", "binary": "\x00changed"} {
		if data, err := os.ReadFile(filepath.Join(repo, name)); err != nil || string(data) != want {
			t.Fatalf("recovered %s: %q %v", name, data, err)
		}
	}
	second, err := m.Salvage(context.Background(), wt, dest)
	if err != nil || second == dest {
		t.Fatalf("second snapshot: %q %v", second, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "changes.patch")); err != nil {
		t.Fatal(err)
	}
	capped := filepath.Join(t.TempDir(), "capped")
	if _, err := m.salvage(context.Background(), wt, capped, 1); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(capped, "skipped.txt")); err != nil || !strings.Contains(string(data), `"new"`) {
		t.Fatalf("skipped: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(capped, "untracked", "new")); !os.IsNotExist(err) {
		t.Fatal("copied over cap")
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Salvage(context.Background(), wt, filepath.Join(blocked, "save")); err == nil {
		t.Fatal("save failure was ignored")
	}
}
