//go:build !windows

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/secretenv"
	"github.com/elk-work/rein/internal/worktree"
)

// changesRepo is a worktree whose base commit holds tracked.txt and a
// .gitignore that hides .env.
func changesRepo(t *testing.T) *worktree.Worktree {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "src")
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=a@b", "-c", "user.name=a"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	writeFile(t, filepath.Join(dir, "tracked.txt"), "one\ntwo\nthree\n")
	writeFile(t, filepath.Join(dir, ".gitignore"), ".env\n")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	// A linked worktree, as a build's is.
	wt := filepath.Join(root, "wt")
	git("worktree", "add", "-q", "-b", "run", wt)
	return &worktree.Worktree{Dir: wt, Repo: dir, Branch: "run", BaseSHA: git("rev-parse", "HEAD")}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func changeFor(changes []elk.BuildChange, path string) *elk.BuildChange {
	for i := range changes {
		if changes[i].Path == path {
			return &changes[i]
		}
	}
	return nil
}

func TestChangesCountsTrackedAndNewFiles(t *testing.T) {
	wt := changesRepo(t)
	writeFile(t, filepath.Join(wt.Dir, "tracked.txt"), "one\nTWO\nthree\nfour\n")
	writeFile(t, filepath.Join(wt.Dir, "src", "new.ts"), "a\nb\n")
	got, err := buildChanges(context.Background(), wt, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := changeFor(got, "tracked.txt")
	if tr == nil || tr.Added != 2 || tr.Removed != 1 || !strings.Contains(tr.Patch, "+TWO") {
		t.Errorf("tracked.txt = %+v", tr)
	}
	nw := changeFor(got, "src/new.ts")
	if nw == nil || nw.Added != 2 || nw.Removed != 0 || !strings.Contains(nw.Patch, "+b") {
		t.Errorf("src/new.ts = %+v", nw)
	}
	if len(got) != 2 {
		t.Errorf("changes = %+v, want two files", got)
	}
}

func TestChangesNeverIncludeIgnoredFiles(t *testing.T) {
	wt := changesRepo(t)
	writeFile(t, filepath.Join(wt.Dir, ".env"), "STRIPE_KEY=sk_live_real\n")
	got, _ := buildChanges(context.Background(), wt, nil)
	if c := changeFor(got, ".env"); c != nil {
		t.Errorf("an ignored file was relayed: %+v", c)
	}
}

func TestChangesAreRedacted(t *testing.T) {
	wt := changesRepo(t)
	writeFile(t, filepath.Join(wt.Dir, "conf.txt"), "token: queue-secret-value-123\n")
	red := secretenv.NewRedactor(map[string]string{"QUEUE_TOKEN": "queue-secret-value-123"})
	got, _ := buildChanges(context.Background(), wt, red.String)
	c := changeFor(got, "conf.txt")
	if c == nil || strings.Contains(c.Patch, "queue-secret-value-123") || !strings.Contains(c.Patch, "[redacted:QUEUE_TOKEN]") {
		t.Errorf("conf.txt = %+v", c)
	}
}

func TestChangesMaskKeyPatterns(t *testing.T) {
	wt := changesRepo(t)
	writeFile(t, filepath.Join(wt.Dir, "keys.txt"), "aws = AKIAIOSFODNN7EXAMPLE\nAPI_KEY=\nwe pass the token along\n")
	got, _ := buildChanges(context.Background(), wt, (*secretenv.Redactor)(nil).WithKeyScan().String)
	c := changeFor(got, "keys.txt")
	if c == nil || strings.Contains(c.Patch, "AKIAIOSFODNN7EXAMPLE") || !strings.Contains(c.Patch, "+API_KEY=\n") ||
		!strings.Contains(c.Patch, "the token along") {
		t.Errorf("keys.txt = %+v", c)
	}
}

func TestChangesCapPatches(t *testing.T) {
	wt := changesRepo(t)
	writeFile(t, filepath.Join(wt.Dir, "big.txt"), strings.Repeat("0123456789abcdef0123456789abcdef0123456789\n", 1000))
	got, _ := buildChanges(context.Background(), wt, nil)
	c := changeFor(got, "big.txt")
	if c == nil {
		t.Fatal("big.txt is missing")
	}
	if c.Added != 1000 || c.Patch != "" {
		t.Errorf("big.txt = counts %+v, patch %d bytes", c, len(c.Patch))
	}
}

func TestChangesStopAtTheFileCap(t *testing.T) {
	wt := changesRepo(t)
	for i := 0; i < maxChangedFiles+20; i++ {
		writeFile(t, filepath.Join(wt.Dir, "gen", strconv.Itoa(i)+".txt"), "x\n")
	}
	got, _ := buildChanges(context.Background(), wt, nil)
	if len(got) != maxChangedFiles {
		t.Errorf("changes = %d, want the cap of %d", len(got), maxChangedFiles)
	}
}

func TestChangesRedactPaths(t *testing.T) {
	wt := changesRepo(t)
	writeFile(t, filepath.Join(wt.Dir, "AKIAIOSFODNN7EXAMPLE.txt"), "x\n")
	got, _ := buildChanges(context.Background(), wt, (*secretenv.Redactor)(nil).WithKeyScan().String)
	for _, c := range got {
		if strings.Contains(c.Path, "AKIA") {
			t.Errorf("a path carried a key: %q", c.Path)
		}
	}
	if len(got) != 1 {
		t.Errorf("changes = %+v", got)
	}
}
