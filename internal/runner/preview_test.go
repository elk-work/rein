//go:build !windows

package runner

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/worktree"
)

// Preview: the running app is whatever serves HTML on localhost from a
// process working inside the build's folder, lowest port first.

func TestListeningPortsParsesLsof(t *testing.T) {
	out := "p501\nf12\nn*:5173\np502\nf8\nn127.0.0.1:3000\nf9\nn[::1]:24678\nf10\nn*:5173\n"
	if got := parseListening(out); !reflect.DeepEqual(got, []int{3000, 5173, 24678}) {
		t.Errorf("ports = %v", got)
	}
}

func contentTypes(m map[int]string) func(string) (string, error) {
	return func(url string) (string, error) {
		for p, ct := range m {
			if url == "http://localhost:"+strconv.Itoa(p)+"/" {
				return ct, nil
			}
		}
		return "", errors.New("connection refused")
	}
}

func TestPreviewPortPicksLowestHTML(t *testing.T) {
	get := contentTypes(map[int]string{5173: "text/html", 8080: "text/html; charset=utf-8"})
	if got := previewPort(context.Background(), []int{8080, 5173, 4000}, get); got != 5173 {
		t.Errorf("port = %d, want 5173", got)
	}
}

// Review Focus 1: an API serving JSON is not the app.
func TestPreviewIgnoresNonHTML(t *testing.T) {
	get := contentTypes(map[int]string{3000: "application/json", 5173: "text/html"})
	if got := previewPort(context.Background(), []int{3000, 5173}, get); got != 5173 {
		t.Errorf("port = %d, want 5173", got)
	}
	if got := previewPort(context.Background(), []int{3000}, get); got != 0 {
		t.Errorf("JSON alone = %d, want none", got)
	}
}

// Review Focus 1: a dev server bound to [::1] alone (Vite's default on some
// Macs) is still found through localhost.
func TestPreviewPortFindsIPv6Only(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback here")
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html></html>"))
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if got := previewPort(context.Background(), []int{port}, getContentType); got != port {
		t.Errorf("port = %d, want %d", got, port)
	}
}

func TestPreviewFindsAServerStartedInTheWorktree(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not on PATH")
	}
	dir := t.TempDir()
	cmd := exec.Command("python3", "-m", "http.server", "0", "--bind", "127.0.0.1")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(20 * time.Second)
	for {
		if p := scanPreview(context.Background(), dir); p > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the server in the worktree was never found")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestBuildRulesAskForCommitsAndPreview(t *testing.T) {
	got := buildSystemPrompt(&worktree.Worktree{Dir: t.TempDir(), Branch: "elk/x"}, "")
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
