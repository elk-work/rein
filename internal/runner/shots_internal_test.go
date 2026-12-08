package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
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
