//go:build !windows

package runner_test

import (
	"os"
	"path/filepath"
	"regexp"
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
	// The folder first on PATH is rein-*, which no build's write sandbox can
	// write; the profiles Chrome makes go in elk-*, which a sandboxed
	// Chrome can.
	if !strings.HasPrefix(filepath.Base(dir), "rein-chrome-") {
		t.Errorf("the wrapper directory %q is not a rein-chrome- one", dir)
	}
	wrapper, err := os.ReadFile(filepath.Join(dir, "chrome"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`mktemp -d '([^']+)/profile\.XXXXXX'`).FindSubmatch(wrapper)
	if m == nil || !strings.HasPrefix(filepath.Base(string(m[1])), "elk-chrome-") {
		t.Fatalf("the wrapper does not make its profiles in an elk-chrome- folder:\n%s", wrapper)
	}
	profiles := string(m[1])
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
	for _, d := range []string{dir, profiles} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("the build's Chrome directory %s outlived it: %v", d, err)
		}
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

// Today's Elk drops source and would file a device shot as a Preview
// snapshot teammates see. Without the echo the shot is not uploaded: it
// stays where it is, the refusal is logged once, and the turn goes on.
func TestBuildKeepsADeviceShotElkDidNotMark(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	u := h.snapshotElk(false)
	h.elk.Handle("create_image_upload", func(map[string]any) elktest.Reply {
		return elktest.Reply{Text: "PUT the PNG.", Structured: map[string]any{"path": "ws-1/bld-1/x.png", "upload_url": "http://127.0.0.1:1/x"}}
	})
	_ = os.MkdirAll(filepath.Join(h.wts.root, "bld-1"), 0o700)
	stop := h.startLoop(runner.Options{})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	shot := filepath.Join(h.session(0).Spec().WorktreeDir, ".elk", "shots", "home.png")
	saveShot(t, shot)
	b.push(comment("check it on the phone"))
	waitFor(t, "the upload asked for", func() bool { return len(h.elk.CallsTo("create_image_upload")) == 1 })
	b.push(comment("carry on"))
	waitFor(t, "the third turn's end", func() bool { return len(h.reports("turn_end")) == 3 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shot); err != nil {
		t.Errorf("a shot Elk did not mark as a device shot was not kept: %v", err)
	}
	if u.n() != 0 || len(h.snapshotsRecorded()) != 0 {
		t.Errorf("PUTs %d, recorded %q: want none", u.n(), h.snapshotsRecorded())
	}
	if n := strings.Count(h.log.String(), "did not mark the upload as source device"); n != 1 {
		t.Errorf("logged %d times, want once:\n%s", n, h.log)
	}
}
