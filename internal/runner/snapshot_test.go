//go:build !windows

package runner_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/browser"
	"github.com/elk-work/rein/internal/elk/elktest"
	"github.com/elk-work/rein/internal/runner"
)

// Elk V2 Sprint 3: snapshots of a build's Preview, taken with the Mac's
// managed Chrome outside the session, while the builder has them on.

const snapPreview = "http://127.0.0.1:5173/"

// fakeChrome is a chrome that logs each argv, one line per launch, writes a
// PNG to its --screenshot (the same bytes each time, or bytes that change with
// every launch) and prints the page's DOM, as --dump-dom does.
func fakeChrome(t *testing.T, changing bool) (c *browser.Chrome, launches func() []string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "argv.log")
	extra := ""
	if changing {
		extra = `wc -l < "` + log + `" >> "$out"`
	}
	script := "#!/bin/sh\n" +
		`echo "$*" >> "` + log + `"` + "\n" +
		`for a in "$@"; do case "$a" in --screenshot=*) out="${a#--screenshot=}";; esac; done` + "\n" +
		`printf '\211PNG fixed' > "$out"` + "\n" + extra + "\n" +
		`echo '<html><head></head><body><p>hi</p></body></html>'` + "\n"
	path := filepath.Join(dir, "chrome")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &browser.Chrome{Path: path, Source: browser.SourceRein}, func() []string {
		blob, _ := os.ReadFile(log)
		if len(blob) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(blob)), "\n")
	}
}

// snapUploads is the signed-upload half of Elk: create_image_upload signs a
// path, and an upload server takes the PUTs.
type snapUploads struct {
	mu   sync.Mutex
	puts []string // content type, then body
}

func (u *snapUploads) n() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.puts)
}

// snapshotElk also gives the build a Preview that answers, or none when
// withPreview is false.
func (h *harness) snapshotElk(withPreview bool) *snapUploads {
	h.t.Helper()
	u := &snapUploads{}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<p>hi</p>")
	}))
	h.t.Cleanup(page.Close)
	previewURL := ""
	if withPreview {
		previewURL = page.URL + "/"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPut || r.Header.Get("Authorization") != "" {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		u.mu.Lock()
		u.puts = append(u.puts, r.Header.Get("Content-Type")+" "+string(body))
		u.mu.Unlock()
	}))
	h.t.Cleanup(srv.Close)
	var mu sync.Mutex
	n := 0
	h.elk.Handle("create_image_upload", func(args map[string]any) elktest.Reply {
		mu.Lock()
		n++
		path := fmt.Sprintf("ws-1/bld-1/%d.png", n)
		mu.Unlock()
		body := map[string]any{"path": path, "upload_url": srv.URL + "/" + path}
		if src, ok := args["source"]; ok {
			body["source"] = src // Elk's half echoes the source it took (Task B3)
		}
		return elktest.Reply{Text: "PUT the PNG.", Structured: body}
	})
	h.t.Cleanup(runner.SetPreviewScan(func(string) (int, string) {
		if previewURL == "" {
			return 0, ""
		}
		return page.Listener.Addr().(*net.TCPAddr).Port, previewURL
	}))
	return u
}

// snapshotsRecorded is every snapshot path update_build carried.
func (h *harness) snapshotsRecorded() []string {
	var out []string
	for _, c := range h.elk.CallsTo("update_build") {
		if p := c.Arg("snapshot"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (h *harness) previewSent() bool {
	for _, c := range h.elk.CallsTo("update_build") {
		if c.Arg("preview_url") != "" {
			return true
		}
	}
	return false
}

func TestSnapshotArgvUsesSafetyFlagsAndAFreshProfile(t *testing.T) {
	chrome, launches := fakeChrome(t, false)
	out := filepath.Join(t.TempDir(), "shot.png")
	if err := runner.TakeSnapshot(context.Background(), *chrome, snapPreview, out); err != nil {
		t.Fatal(err)
	}
	got := launches()
	if len(got) != 1 {
		t.Fatalf("launches = %q", got)
	}
	argv := strings.Fields(got[0])
	for _, want := range append(slices.Clone(browser.Flags), "--hide-scrollbars", "--window-size=1280,800", "--screenshot="+out) {
		if !slices.Contains(argv, want) {
			t.Errorf("argv lacks %q: %q", want, argv)
		}
	}
	if argv[len(argv)-1] != snapPreview {
		t.Errorf("the page is not the last argument: %q", argv)
	}
	profile := ""
	for _, a := range argv {
		if p, ok := strings.CutPrefix(a, "--user-data-dir="); ok {
			profile = p
		}
	}
	if profile == "" {
		t.Fatalf("no fresh profile: %q", argv)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Errorf("the profile %s outlived the snapshot: %v", profile, err)
	}

	// A chrome that writes nothing is an error.
	silent := filepath.Join(t.TempDir(), "chrome")
	_ = os.WriteFile(silent, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err := runner.TakeSnapshot(context.Background(), browser.Chrome{Path: silent}, snapPreview, filepath.Join(t.TempDir(), "none.png")); err == nil {
		t.Error("a chrome that wrote no file was taken as a snapshot")
	}

	// A page that left the Preview lands on Chrome's error page: no snapshot.
	away := filepath.Join(t.TempDir(), "chrome")
	_ = os.WriteFile(away, []byte("#!/bin/sh\n"+
		`for a in "$@"; do case "$a" in --screenshot=*) out="${a#--screenshot=}";; esac; done`+"\n"+
		`printf '\211PNG err' > "$out"`+"\n"+
		`echo '<html><body class="neterror"><div id="main-frame-error">ERR_PROXY_CONNECTION_FAILED</div></body></html>'`+"\n"), 0o755)
	if err := runner.TakeSnapshot(context.Background(), browser.Chrome{Path: away}, snapPreview, filepath.Join(t.TempDir(), "away.png")); err == nil {
		t.Error("Chrome's error page was taken as a snapshot")
	}
}

func TestSnapshotPostsOnTurnEnd(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	b.setSnapshots(true)
	u := h.snapshotElk(true)
	chrome, _ := fakeChrome(t, true)
	h.startLoop(runner.Options{Chrome: chrome})
	// The first turn ends before the Preview is found; finding it takes one.
	waitFor(t, "the first snapshot", func() bool { return len(h.snapshotsRecorded()) == 1 })
	b.push(comment("make it blue"))
	waitFor(t, "the second turn's snapshot", func() bool { return len(h.snapshotsRecorded()) == 2 })
	if got := h.snapshotsRecorded(); got[0] != "ws-1/bld-1/1.png" || got[1] != "ws-1/bld-1/2.png" {
		t.Errorf("recorded = %q, want the signed paths in order", got)
	}
	if u.n() != 2 {
		t.Fatalf("PUTs = %d", u.n())
	}
	for _, p := range u.puts {
		if !strings.HasPrefix(p, "image/png \x89PNG") {
			t.Errorf("PUT = %q, want a PNG as image/png", p)
		}
	}
	for _, c := range h.elk.CallsTo("create_image_upload") {
		if c.Arg("run_id") != "run-1" || c.Args["snapshot"] != true || c.Arg("content_type") != "image/png" {
			t.Errorf("create_image_upload args = %v", c.Args)
		}
	}
}

// Review Focus 5: an unchanged picture is never uploaded twice.
func TestSnapshotSkipsAnUnchangedImage(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	b.setSnapshots(true)
	h.snapshotElk(true)
	chrome, launches := fakeChrome(t, false)
	h.startLoop(runner.Options{Chrome: chrome})
	waitFor(t, "the first snapshot", func() bool { return len(h.snapshotsRecorded()) == 1 })
	// One shot at a time: the third look starts only once the second is done.
	for _, msg := range []string{"again", "and again"} {
		n := len(launches())
		b.push(comment(msg))
		waitFor(t, "another look", func() bool { return len(launches()) > n })
	}
	if n := len(h.elk.CallsTo("create_image_upload")); n != 1 {
		t.Errorf("uploads signed = %d, want 1 for an unchanged picture", n)
	}
}

func TestSnapshotOffTakesNone(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.snapshotElk(true)
	chrome, launches := fakeChrome(t, true)
	h.startLoop(runner.Options{Chrome: chrome})
	waitFor(t, "the Preview", h.previewSent)
	b.push(comment("carry on"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := len(launches()); n != 0 {
		t.Errorf("chrome launched %d times with snapshots off", n)
	}
	if n := len(h.elk.CallsTo("create_image_upload")); n != 0 {
		t.Errorf("uploads signed = %d with snapshots off", n)
	}
}

// Review Focus 5: with no Chrome the build says so once, and uploads nothing.
func TestSnapshotWithoutChromeSaysSoOnce(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	b.setSnapshots(true)
	h.snapshotElk(true)
	h.startLoop(runner.Options{Chrome: &browser.Chrome{}})
	waitFor(t, "the Preview", h.previewSent)
	b.push(comment("carry on"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	n := 0
	for _, s := range h.reports("step") {
		if s == "Snapshots need Google Chrome on this Mac." {
			n++
		}
	}
	if n != 1 {
		t.Errorf("said it %d times, want once: %q", n, h.reports("step"))
	}
	if c := len(h.elk.CallsTo("create_image_upload")); c != 0 {
		t.Errorf("uploads signed = %d with no Chrome", c)
	}
}

func TestSnapshotWithoutPreviewTakesNone(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	b.setSnapshots(true)
	h.snapshotElk(false)
	chrome, launches := fakeChrome(t, true)
	h.startLoop(runner.Options{Chrome: chrome})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	b.push(comment("carry on"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := len(launches()); n != 0 {
		t.Errorf("chrome launched %d times with no Preview", n)
	}
}

func TestSnapshotTurnedOnMidBuildTakesOne(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	h.snapshotElk(true)
	chrome, launches := fakeChrome(t, true)
	h.startLoop(runner.Options{Chrome: chrome})
	waitFor(t, "the Preview", h.previewSent)
	b.setSnapshots(true)
	waitFor(t, "the snapshot", func() bool { return len(h.snapshotsRecorded()) == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := len(launches()); n != 1 {
		t.Errorf("chrome launched %d times, want one for the switch", n)
	}
}

// A Preview that stopped answering is not photographed: Chrome would shoot
// its own error page.
func TestSnapshotSkipsAPreviewThatDoesNotAnswer(t *testing.T) {
	h := newHarness(t)
	b := h.buildElk(nil)
	b.setSnapshots(true)
	h.snapshotElk(false)
	gone := httptest.NewServer(http.NotFoundHandler())
	dead := gone.URL + "/"
	gone.Close()
	h.t.Cleanup(runner.SetPreviewScan(func(string) (int, string) { return 5173, dead }))
	chrome, launches := fakeChrome(t, true)
	h.startLoop(runner.Options{Chrome: chrome})
	waitFor(t, "the Preview", h.previewSent)
	b.push(comment("carry on"))
	waitFor(t, "the second turn's end", func() bool { return len(h.reports("turn_end")) == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := len(launches()); n != 0 {
		t.Errorf("chrome launched %d times for a Preview that does not answer", n)
	}
}
