package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/worktree"
)

// Device screenshots the agent saves under .elk/shots: only the PNGs saved
// since the last look, and never a link, which could name any file on the
// Mac to Rein, which runs outside the sandbox.
func TestCollectShotsTakesOnlyNewPNGs(t *testing.T) {
	wt := t.TempDir()
	shots := filepath.Join(wt, ".elk", "shots")
	if err := os.MkdirAll(filepath.Join(shots, "dir.png"), 0o700); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Minute)
	write := func(name string, at time.Time) {
		p := filepath.Join(shots, name)
		if err := os.WriteFile(p, []byte("\x89PNG\r\n\x1a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write("old.png", since.Add(-time.Minute))
	write("home.png", since.Add(10*time.Second))
	write("Settings.PNG", since.Add(20*time.Second))
	write("notes.txt", since.Add(20*time.Second))
	outside := filepath.Join(t.TempDir(), "private.png")
	_ = os.WriteFile(outside, []byte("\x89PNG\r\n\x1a\n"), 0o600)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(shots, "link.png")); err != nil {
			t.Fatal(err)
		}
	}

	got := collectShots(wt, since)
	want := []string{".elk/shots/home.png", ".elk/shots/Settings.PNG"} // oldest first
	if !slices.Equal(got, want) {
		t.Errorf("collectShots = %q, want %q", got, want)
	}
	if got := collectShots(wt, time.Now().Add(time.Minute)); len(got) != 0 {
		t.Errorf("nothing is newer than now, got %q", got)
	}
	if got := collectShots(t.TempDir(), since); len(got) != 0 {
		t.Errorf("no shots folder, got %q", got)
	}

	// At most shotsPerTurn, the newest.
	for i := range shotsPerTurn + 2 {
		write("many-"+string(rune('a'+i))+".png", since.Add(time.Duration(30+i)*time.Second))
	}
	if got := collectShots(wt, since); len(got) != shotsPerTurn || got[len(got)-1] != ".elk/shots/many-"+string(rune('a'+shotsPerTurn+1))+".png" {
		t.Errorf("collectShots = %q, want the newest %d", got, shotsPerTurn)
	}

	// A shots folder that is a link to elsewhere is read as nothing.
	if runtime.GOOS != "windows" {
		linked := t.TempDir()
		elsewhere := t.TempDir()
		_ = os.WriteFile(filepath.Join(elsewhere, "yours.png"), []byte("\x89PNG\r\n\x1a\n"), 0o600)
		_ = os.MkdirAll(filepath.Join(linked, ".elk"), 0o700)
		if err := os.Symlink(elsewhere, filepath.Join(linked, ".elk", "shots")); err != nil {
			t.Fatal(err)
		}
		if got := collectShots(linked, since); len(got) != 0 {
			t.Errorf("a linked shots folder was read: %q", got)
		}
	}
}

// .elk is kept out of a build's changes through the source repository's
// info/exclude, which its linked worktrees read: once, however often a
// build starts.
func TestPrepareShotsKeepsElkOutOfGit(t *testing.T) {
	base := t.TempDir()
	repo, dir := filepath.Join(base, "repo"), filepath.Join(base, "wt")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@x"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	_ = os.MkdirAll(repo, 0o700)
	git(repo, "init", "-q")
	git(repo, "commit", "-q", "--allow-empty", "-m", "x")
	git(repo, "worktree", "add", "-q", "-b", "elk/x", dir)
	wt := &worktree.Worktree{Dir: dir, Repo: repo, Branch: "elk/x"}
	for range 2 {
		if err := prepareShots(context.Background(), wt); err != nil {
			t.Fatal(err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, ".elk", "shots")); err != nil || !fi.IsDir() {
		t.Fatalf("no shots folder: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(dir, ".elk", "dd"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, ".elk", "dd", "build.log"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, ".elk", "shots", "a.png"), []byte("x"), 0o600)
	if got := git(dir, "ls-files", "--others", "--exclude-standard"); got != "" {
		t.Errorf("untracked in the worktree = %q, want nothing from .elk", got)
	}
	blob, _ := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if n := strings.Count(string(blob), ".elk/"); n != 1 {
		t.Errorf("info/exclude names .elk/ %d times:\n%s", n, blob)
	}
}

// A shot goes up only as a PNG of at most 5 MB.
func TestReadShotTakesOnlyAPNGUpTo5MB(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ok.png", append(append([]byte{}, pngMagic...), "shot"...))
	write("text.png", []byte("not a picture"))
	write("big.png", append(append([]byte{}, pngMagic...), make([]byte, snapshotMaxBytes)...))
	write("edge.png", append(append([]byte{}, pngMagic...), make([]byte, snapshotMaxBytes-len(pngMagic))...))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if b, err := readShot(root, "ok.png"); err != nil || string(b) != string(pngMagic)+"shot" {
		t.Errorf("ok.png = %q %v", b, err)
	}
	if _, err := readShot(root, "edge.png"); err != nil {
		t.Errorf("a PNG of exactly 5 MB was refused: %v", err)
	}
	for _, name := range []string{"text.png", "big.png", "gone.png"} {
		if _, err := readShot(root, name); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}
