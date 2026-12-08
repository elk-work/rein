//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A pipe planted where a shot was is refused at once, never read forever:
// the batch would hold every later shot of the build.
func TestReadShotRefusesAPipe(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.png"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	done := make(chan error, 1)
	go func() { _, err := readShot(root, "pipe.png"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe was taken as a shot")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a pipe blocked")
	}
}
