//go:build !windows

package runner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/worktree"
)

// Preview: the running app is whatever serves HTML on localhost from a
// process working inside the build's folder, lowest port first.

func TestListeningPortsParsesLsof(t *testing.T) {
	out := "p501\nf12\nn*:5173\np502\nf8\nn127.0.0.1:3000\nf9\nn[::1]:24678\nf10\nn*:5173\np999\nf3\nn127.0.0.1:80\np501\nf4\nn192.168.1.5:9000\n"
	got := parseListening(out, map[int]bool{501: true, 502: true})
	want := []listener{{502, "127.0.0.1", 3000}, {501, "*", 5173}, {502, "*", 5173}, {502, "[::1]", 24678}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("listeners = %+v, want %+v (and never another process's port 80)", got, want)
	}
}

func contentTypes(m map[string]string) func(string) (string, error) {
	return func(url string) (string, error) {
		if ct, ok := m[url]; ok {
			return ct, nil
		}
		return "", errors.New("connection refused")
	}
}

func TestPreviewPortPicksLowestHTML(t *testing.T) {
	get := contentTypes(map[string]string{"http://127.0.0.1:5173/": "text/html",
		"http://127.0.0.1:8080/": "text/html; charset=utf-8"})
	ls := []listener{{1, "127.0.0.1", 4000}, {1, "127.0.0.1", 5173}, {1, "127.0.0.1", 8080}}
	if port, url := previewTarget(context.Background(), ls, get); port != 5173 || url != "http://127.0.0.1:5173/" {
		t.Errorf("preview = %d %q, want 5173 at its literal address", port, url)
	}
}

// Review Focus 1: an API serving JSON is not the app.
func TestPreviewIgnoresNonHTML(t *testing.T) {
	get := contentTypes(map[string]string{"http://127.0.0.1:3000/": "application/json", "http://127.0.0.1:5173/": "text/html"})
	if port, _ := previewTarget(context.Background(), []listener{{1, "127.0.0.1", 3000}, {1, "127.0.0.1", 5173}}, get); port != 5173 {
		t.Errorf("port = %d, want 5173", port)
	}
	if port, _ := previewTarget(context.Background(), []listener{{1, "127.0.0.1", 3000}}, get); port != 0 {
		t.Errorf("JSON alone = %d, want none", port)
	}
}

func htmlServer(t *testing.T, network, addr string, status int) int {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("<html></html>"))
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return ln.Addr().(*net.TCPAddr).Port
}

// Review Focus 1: a dev server bound to [::1] alone (Vite's default on some
// Macs) is found at [::1], and one listening on * at either loopback.
func TestPreviewPortFindsIPv6Only(t *testing.T) {
	port := htmlServer(t, "tcp6", "[::1]:0", 200)
	for _, host := range []string{"[::1]", "*"} {
		if got, url := previewTarget(context.Background(), []listener{{1, host, port}}, getContentType); got != port ||
			url != "http://[::1]:"+strconv.Itoa(port)+"/" {
			t.Errorf("listening on %s: preview = %d %q", host, got, url)
		}
	}
}

// Review Focus 1, measured 2026-12-04: Docker held [::1]:5173 while the
// build's dev server held 127.0.0.1:5173, and localhost reached Docker. The
// build's own address is the one probed.
func TestPreviewProbesTheBuildsOwnAddress(t *testing.T) {
	port := htmlServer(t, "tcp4", "127.0.0.1:0", 200)
	htmlServer(t, "tcp6", "[::1]:"+strconv.Itoa(port), 500) // someone else's
	got, url := previewTarget(context.Background(), []listener{{1, "127.0.0.1", port}}, getContentType)
	if got != port || url != "http://127.0.0.1:"+strconv.Itoa(port)+"/" {
		t.Errorf("preview = %d %q, want the build's 127.0.0.1", got, url)
	}
	if got, _ := previewTarget(context.Background(), []listener{{1, "[::1]", port}}, getContentType); got != 0 {
		t.Errorf("a server answering 500 counted as the app: %d", got)
	}
}

func TestPreviewFindsAServerStartedInTheWorktree(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not on PATH")
	}
	dir := t.TempDir()
	// Not `python3 -m http.server`: its HTTPServer.server_bind calls
	// socket.getfqdn between bind and listen, a reverse lookup that hangs on
	// hosted macOS runners (CI, 2026-12-07: the socket sat bound, never
	// listening, for the whole 20 s). TCPServer binds and listens at once.
	cmd := exec.Command("python3", "-c", "import http.server as h, socketserver as s; "+
		"s.TCPServer(('127.0.0.1', 0), h.SimpleHTTPRequestHandler).serve_forever()")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(20 * time.Second)
	for {
		if p := scanPreview(context.Background(), dir); p.port > 0 && strings.HasPrefix(p.url, "http://127.0.0.1:") {
			return
		}
		if time.Now().After(deadline) {
			procs, perr := worktree.ProcessesIn(dir)
			ls, lerr := listeningOn(context.Background(), map[int]bool{cmd.Process.Pid: true})
			var gets []string
			for _, l := range ls {
				ct, err := getContentType("http://" + l.host + ":" + strconv.Itoa(l.port) + "/")
				gets = append(gets, fmt.Sprintf("%s:%d %q %v", l.host, l.port, ct, err))
			}
			raw, rerr := exec.Command("lsof", "-nP", "-a", "-iTCP", "-p", strconv.Itoa(cmd.Process.Pid), "-Fpn").CombinedOutput()
			t.Fatalf("the server in the worktree was never found (pid %d; processes in %s: %q, %v; listening %+v %v; gets %q; lsof %q %v)",
				cmd.Process.Pid, dir, procs, perr, ls, lerr, gets, raw, rerr)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestBuildRulesAskForCommitsAndPreview(t *testing.T) {
	got := buildSystemPrompt(&worktree.Worktree{Dir: t.TempDir(), Branch: "elk/x"}, "", "", false, nil)
	for _, want := range []string{
		"When there is something to see, keep the app's dev server running in the background from this folder, " +
			"on localhost, and say so; the builder sees it in Preview.",
		"Commit your work with a clear message when a piece of it is done: the builder ships what you committed.",
		"Never push or open a pull request yourself: the builder ships from Elk.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the build rules lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "unless they ask") {
		t.Error("the build rules still let the agent push when asked")
	}
}

func TestBuildSystemPromptNamesTools(t *testing.T) {
	// finish_build_task only with tasks to finish (TestBuildPromptKeepsTheMachineryOut).
	got := buildSystemPrompt(&worktree.Worktree{Dir: t.TempDir(), Branch: "elk/x"}, "", "", false,
		[]elk.BuildTask{{ID: "t-1", Title: "Add the menu"}})
	for _, want := range []string{
		"If something they ask belongs elsewhere, say so, then call send_to_assistant with one or two sentences and carry on here.",
		"call finish_build_task",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the build rules lack %q", want)
		}
	}
}
