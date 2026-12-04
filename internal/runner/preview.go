package runner

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/worktree"
)

// A build's Preview: the app the agent started, as the builder sees it in
// the V2 app on this Mac.
//
// It is found by the processes working inside the build's folder, not by a
// command the agent declares and not by the session's process group (Claude
// Code's Bash runs in its own group, and a backgrounded dev server reparents
// to launchd). Whatever listens on TCP among them and answers `GET /` on
// localhost with HTML is the app; the lowest such port wins. That holds for
// any runtime and any framework.

// previewGetTimeout bounds each port's `GET /`.
const previewGetTimeout = 2 * time.Second

// scanPreview is the build's Preview port in dir, 0 for none.
func scanPreview(ctx context.Context, dir string) int {
	if _, err := os.Stat(dir); err != nil {
		return 0
	}
	procs, err := worktree.ProcessesIn(dir)
	if err != nil {
		return 0
	}
	self := os.Getpid()
	var pids []int
	for _, p := range procs {
		if pid, err := strconv.Atoi(strings.SplitN(p, " ", 2)[0]); err == nil && pid != self {
			pids = append(pids, pid)
		}
	}
	ports, err := listeningPorts(ctx, pids)
	if err != nil {
		return 0
	}
	return previewPort(ctx, ports, getContentType)
}

// listeningPorts is the TCP ports pids listen on, ascending.
func listeningPorts(ctx context.Context, pids []int) ([]int, error) {
	if len(pids) == 0 {
		return nil, nil
	}
	list := make([]string, len(pids))
	for i, p := range pids {
		list[i] = strconv.Itoa(p)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-iTCP", "-sTCP:LISTEN", "-p", strings.Join(list, ","), "-Fn").Output()
	if len(out) == 0 && err != nil {
		// lsof exits 1 when nothing matched, which is an answer.
		if _, ok := err.(*exec.ExitError); ok {
			return nil, nil
		}
		return nil, err
	}
	return parseListening(string(out)), nil
}

// parseListening reads lsof -Fn: `n*:5173`, `n127.0.0.1:3000`, `n[::1]:24678`.
func parseListening(out string) []int {
	var ports []int
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		i := strings.LastIndexByte(line, ':')
		if p, err := strconv.Atoi(line[i+1:]); i > 0 && err == nil && p > 0 && !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	slices.Sort(ports)
	return ports
}

// previewPort is the lowest of ports whose `GET /` on localhost answers HTML,
// 0 for none. localhost reaches a server on 127.0.0.1 and one on [::1] alike.
func previewPort(ctx context.Context, ports []int, get func(url string) (contentType string, err error)) int {
	sorted := slices.Sorted(slices.Values(ports))
	for _, p := range sorted {
		if ctx.Err() != nil {
			return 0
		}
		ct, err := get("http://localhost:" + strconv.Itoa(p) + "/")
		if err == nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/html") {
			return p
		}
	}
	return 0
}

var previewClient = &http.Client{Timeout: previewGetTimeout}

func getContentType(url string) (string, error) {
	resp, err := previewClient.Get(url)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	return resp.Header.Get("Content-Type"), nil
}
