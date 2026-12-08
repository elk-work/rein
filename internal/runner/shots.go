package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/worktree"
)

// Device screenshots (scout plan 2026-12-08-ao-borrow-list, Task B3): a
// build's agent saves a simulator's or phone's screen as a PNG under
// <worktree>/.elk/shots, and at each turn end Rein posts the new ones to the
// build as snapshots with source "device", then deletes them. They are files
// the agent wrote of a device, never a picture of the person's desktop.
//
// Rein reads and deletes them outside the sandbox, so every file operation
// goes through an os.Root at the worktree: a link the agent planted cannot
// make Rein read or delete anything outside it.

// shotsDir is where the agent saves them, relative to the worktree, and
// shotsPerTurn the most one turn end posts.
const (
	shotsDir     = ".elk/shots"
	shotsPerTurn = 10
)

// pngMagic opens every PNG.
var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// prepareShots makes .elk/shots in the build's worktree, through an os.Root
// (a resumed build's .elk may be a link the agent planted), and keeps .elk
// out of git: shots, and an Xcode build's -derivedDataPath .elk/dd, never
// reach the build's changes or commits.
func prepareShots(ctx context.Context, wt *worktree.Worktree) error {
	root, err := os.OpenRoot(wt.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(shotsDir, 0o755); err != nil {
		return err
	}
	return excludeElk(ctx, wt.Repo)
}

// excludeElk adds .elk/ to the source repository's info/exclude, which
// every linked worktree of it reads, once. Resolved through the source
// checkout as PinnedGit does, never through the worktree, whose .git the
// agent can rewrite; the build's sandbox cannot write the common dir.
func excludeElk(ctx context.Context, repo string) error {
	if repo == "" {
		// As PinnedGit: no source repository, no git. Run in "", git would
		// take the daemon's own directory.
		return errors.New("the build names no source repository")
	}
	out, err := exec.CommandContext(ctx, "git", worktree.SafeGit("-C", repo, "rev-parse", "--path-format=absolute", "--git-common-dir")...).Output()
	if err != nil {
		return err
	}
	p := filepath.Join(strings.TrimSpace(string(out)), "info", "exclude")
	blob, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if slices.Contains(strings.Split(string(blob), "\n"), ".elk/") {
		return nil
	}
	line := ".elk/\n"
	if len(blob) > 0 && !bytes.HasSuffix(blob, []byte("\n")) {
		line = "\n" + line
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// collectShots is the PNGs in <dir>/.elk/shots changed after since, the
// newest shotsPerTurn of them, oldest first, as paths relative to dir.
// Regular files only: a link is never followed.
func collectShots(dir string, since time.Time) []string {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), shotsDir)
	if err != nil {
		return nil
	}
	type shot struct {
		name string
		at   time.Time
	}
	var shots []shot
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.EqualFold(path.Ext(e.Name()), ".png") {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().After(since) {
			shots = append(shots, shot{path.Join(shotsDir, e.Name()), fi.ModTime()})
		}
	}
	slices.SortFunc(shots, func(a, b shot) int { return a.at.Compare(b.at) })
	// ponytail: past shotsPerTurn in one turn the older ones stay unposted
	// in the folder; a second batch if builds really save that many.
	shots = shots[max(0, len(shots)-shotsPerTurn):]
	out := make([]string, len(shots))
	for i, s := range shots {
		out[i] = s.name
	}
	return out
}

// postShots uploads each shot in worktree to the build and deletes it once
// recorded. It runs off the build's loop and touches none of its state. A
// shot that is not a PNG or is too big is skipped and kept. The first error
// from Elk or the upload stops the batch and is returned, with everything
// not posted left in place: the turn never fails over a picture.
func (qr *queueRunner) postShots(ctx context.Context, runID, worktree string, shots []string) error {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range shots {
		png, err := readShot(root, name)
		if err != nil {
			qr.logf("build %s: device shot %s not sent: %v", runID, name, err)
			continue
		}
		path, uploadURL, err := qr.elk.CreateSnapshotUpload(ctx, runID, "device")
		if err != nil {
			return err
		}
		if err := putSnapshot(ctx, uploadURL, png); err != nil {
			return err
		}
		if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, Snapshot: path}); err != nil {
			return err
		}
		if err := root.Remove(name); err != nil {
			qr.logf("build %s: device shot %s sent, but not removed: %v", runID, name, err)
		}
	}
	return nil
}

// readShot is the PNG at name, at most snapshotMaxBytes. Through root: a
// file swapped for a link since it was collected still cannot leave the
// worktree. Opened without blocking and taken only if a regular file, so a
// pipe swapped in cannot hold the batch forever.
func readShot(root *os.Root, name string) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, errors.New("not a file")
	}
	png, err := io.ReadAll(io.LimitReader(f, snapshotMaxBytes+1))
	switch {
	case err != nil:
		return nil, err
	case len(png) > snapshotMaxBytes:
		return nil, errors.New("over the 5 MB Elk takes")
	case !bytes.HasPrefix(png, pngMagic):
		return nil, errors.New("not a PNG")
	}
	return png, nil
}
