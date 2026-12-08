//go:build !windows

package runner_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/browser"
	"github.com/elk-work/rein/internal/capture"
	"github.com/elk-work/rein/internal/elk/elktest"
	"github.com/elk-work/rein/internal/runner"
)

// Task B3 (scout plan 2026-12-08-ao-borrow-list): a build gets the Mac's
// Chrome as ordinary runs do, and the device screenshots its agent saves
// under .elk/shots are posted to the build at turn end.

const pngBytes = "\x89PNG\r\n\x1a\nshot"

// saveShot is the agent saving a PNG into the shots folder Rein made. Its
// time is set from Go's clock, which the turn end reads too: a file system
// stamping from a coarser clock could put it before the last turn end.
func saveShot(t *testing.T, shot string) {
	t.Helper()
	if err := os.WriteFile(shot, []byte(pngBytes), 0o600); err != nil {
		t.Fatalf("the shots folder was not made: %v", err)
	}
	now := time.Now()
	if err := os.Chtimes(shot, now, now); err != nil {
		t.Fatal(err)
	}
}

func TestBuildGetsChromeEnv(t *testing.T) {
	h := newHarness(t)
	h.buildElk(nil)
	c := &browser.Chrome{Path: "/opt/chrome/chrome", Source: browser.SourceRein}
	stop := h.startLoop(runner.Options{HostCapabilities: machineHolds("browser"), Chrome: c})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	spec := h.session(0).Spec()
	if spec.Env[browser.EnvChrome] != c.Path {
		t.Errorf("REIN_CHROME = %q, want %q", spec.Env[browser.EnvChrome], c.Path)
	}
	dir := spec.Env[browser.EnvChromeDir]
	// Not rein-*: the write sandbox denies the agent those, and Chrome's
	// profiles are made there.
	if !strings.HasPrefix(filepath.Base(dir), "elk-chrome-") {
		t.Errorf("the wrapper directory %q is not an elk-chrome- one", dir)
	}
	if !strings.HasPrefix(spec.Env["PATH"], dir+string(os.PathListSeparator)) {
		t.Errorf("PATH %q does not start with the wrapper directory %q", spec.Env["PATH"], dir)
	}
	if runtime.GOOS == "darwin" {
		if gate := spec.Env[capture.EnvBin]; gate == "" || !strings.Contains(spec.Env["PATH"], gate) {
			t.Errorf("PATH %q lost the screencapture gate %q", spec.Env["PATH"], gate)
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the build's Chrome directory outlived it: %v", err)
	}
}

func TestBuildPostsDeviceShots(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil) // snapshots off: device shots go up all the same
	u := h.snapshotElk(false)
	_ = os.MkdirAll(filepath.Join(h.wts.root, "bld-1"), 0o700) // the fake makes no folder
	h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	wt := h.session(0).Spec().WorktreeDir
	shot := filepath.Join(wt, ".elk", "shots", "home.png")
	saveShot(t, shot)
	b.push(comment("check it on the phone"))
	waitFor(t, "the shot recorded", func() bool { return len(h.snapshotsRecorded()) == 1 })
	waitFor(t, "the shot removed", func() bool { _, err := os.Stat(shot); return os.IsNotExist(err) })
	calls := h.elk.CallsTo("create_image_upload")
	if len(calls) != 1 || calls[0].Arg("source") != "device" || calls[0].Args["snapshot"] != true ||
		calls[0].Arg("content_type") != "image/png" || calls[0].Arg("run_id") != "run-1" {
		t.Errorf("create_image_upload calls = %v", calls)
	}
	if u.n() != 1 || u.puts[0] != "image/png "+pngBytes {
		t.Errorf("PUTs = %q", u.puts)
	}
}

// Elk refuses a device shot until its half ships (sharing off): the PNG
// stays where it is, the refusal is logged once, and the turn goes on.
func TestBuildKeepsARefusedDeviceShot(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.elk.Handle("create_image_upload", func(map[string]any) elktest.Reply {
		return elktest.Reply{Text: "Snapshots are off for this build.", IsError: true}
	})
	_ = os.MkdirAll(filepath.Join(h.wts.root, "bld-1"), 0o700)
	stop := h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	wt := h.session(0).Spec().WorktreeDir
	var shots []string
	for i, msg := range []string{"one", "two"} {
		shot := filepath.Join(wt, ".elk", "shots", msg+".png")
		saveShot(t, shot)
		shots = append(shots, shot)
		b.push(comment(msg))
		waitFor(t, "the refusal", func() bool { return len(h.elk.CallsTo("create_image_upload")) == i+1 })
	}
	b.push(comment("three"))
	waitFor(t, "the fourth turn's end", func() bool { return len(h.reports("turn_end")) == 4 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, s := range shots {
		if _, err := os.Stat(s); err != nil {
			t.Errorf("a shot Elk refused was not kept: %v", err)
		}
	}
	if n := len(h.elk.CallsTo("create_image_upload")); n != 2 {
		t.Errorf("uploads asked = %d, want one per new shot, none again", n)
	}
	if n := strings.Count(h.log.String(), "Snapshots are off"); n != 1 {
		t.Errorf("the refusal was logged %d times, want once:\n%s", n, h.log)
	}
}
