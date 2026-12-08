//go:build !windows

package runner

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/worktree"
)

// Preview: the running app is whatever serves HTML on localhost from a
// process working inside the build's folder, lowest port first.

func TestListeningPortsParsesLsof(t *testing.T) {
	// 503 is the coding agent Rein started (its parent is Rein, 400): its own
	// server is never the Preview, the build's servers (parent 1 or 503) are.
	out := "p501\nR503\nf12\nn*:5173\np502\nR1\nf8\nn127.0.0.1:3000\nf9\nn[::1]:24678\nf10\nn*:5173\n" +
		"p999\nR1\nf3\nn127.0.0.1:80\np501\nR503\nf4\nn192.168.1.5:9000\np503\nR400\nf5\nn127.0.0.1:2000\n"
	got := parseListening(out, map[int]bool{501: true, 502: true, 503: true}, 400)
	want := []listener{{502, "127.0.0.1", 3000}, {501, "*", 5173}, {502, "*", 5173}, {502, "[::1]", 24678}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("listeners = %+v, want %+v (never another process's port 80, never the agent's 2000)", got, want)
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

// htmlServerIn starts a static HTML server working in dir and returns its
// port. As a direct child of the test it stands in for the coding agent Rein
// starts; viaShell makes it a grandchild, as the servers a build starts are.
//
// Not `python3 -m http.server`: its HTTPServer.server_bind calls
// socket.getfqdn between bind and listen, a reverse lookup that hangs on
// hosted macOS runners (CI, 2026-12-07: the socket sat bound, never
// listening, for the whole 20 s). TCPServer binds and listens at once.
func htmlServerIn(t *testing.T, dir string, viaShell bool) (port, pid int) {
	t.Helper()
	py := "import http.server as h, socketserver as s; " +
		"srv = s.TCPServer(('127.0.0.1', 0), h.SimpleHTTPRequestHandler); " +
		"print(srv.server_address[1], flush=True); srv.serve_forever()"
	cmd := exec.Command("python3", "-c", py)
	if viaShell {
		cmd = exec.Command("sh", "-c", `python3 -c "$0" & wait`, py)
	}
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("the server never said its port: %v", err)
	}
	port, err = strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return port, cmd.Process.Pid
}

func TestPreviewFindsAServerStartedInTheWorktree(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not on PATH")
	}
	dir := t.TempDir()
	// The agent's own page (OpenCode serves one, 2026-12-07) is never the
	// Preview, whatever its port.
	agentPort, _ := htmlServerIn(t, dir, false)
	port, pid := htmlServerIn(t, dir, true)
	deadline := time.Now().Add(20 * time.Second)
	for {
		p := scanPreview(context.Background(), dir)
		if p.port == agentPort {
			t.Fatalf("the Preview is the agent's own server on %d", agentPort)
		}
		if p.port == port && p.url == "http://127.0.0.1:"+strconv.Itoa(port)+"/" {
			return
		}
		if time.Now().After(deadline) {
			procs, perr := worktree.ProcessesIn(dir)
			raw, rerr := exec.Command("lsof", "-nP", "-a", "-iTCP", "-sTCP:LISTEN", "-g", strconv.Itoa(pid), "-FpRn").CombinedOutput()
			t.Fatalf("the server in the worktree was never found (got %+v, want %d; processes in %s: %q, %v; lsof %q %v)",
				p, port, dir, procs, perr, raw, rerr)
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
