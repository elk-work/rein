package runner

import (
	"context"
	"errors"
	"fmt"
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
// to launchd). Whatever listens on TCP among them and answers `GET /`, at the
// address it listens on, with HTML is the app; the lowest such port wins.
// That holds for any runtime and any framework.
//
// Never the coding agent itself: Rein starts it in the build's folder, and
// one (`opencode acp`) serves its own web page on a loopback port. The agent
// is Rein's own child; anything the build starts is the agent's child or
// launchd's, so a listener whose parent is Rein is skipped (2026-12-07).

// previewGetTimeout bounds each port's `GET /`.
const previewGetTimeout = 2 * time.Second

// preview is a build's Preview: the port and the exact URL probed (literal
// loopback address, never localhost); zero for none.
type preview struct {
	port int
	url  string
}

// scanPreview is the build's Preview in dir.
func scanPreview(ctx context.Context, dir string) preview {
	if _, err := os.Stat(dir); err != nil {
		return preview{}
	}
	procs, err := worktree.ProcessesIn(dir)
	if err != nil {
		return preview{}
	}
	self := os.Getpid()
	pids := map[int]bool{}
	for _, p := range procs {
		if pid, err := strconv.Atoi(strings.SplitN(p, " ", 2)[0]); err == nil && pid != self {
			pids[pid] = true
		}
	}
	ls, err := listeningOn(ctx, pids, self)
	if err != nil {
		return preview{}
	}
	port, url := previewTarget(ctx, ls, getContentType)
	return preview{port, url}
}

// listener is one TCP socket a build's process listens on: the process, the
// address as lsof prints it (`127.0.0.1`, `[::1]`, `*`), and the port.
type listener struct {
	pid  int
	host string
	port int
}

// loopbackHosts are the listening addresses a Preview may load: loopback,
// or every address.
var loopbackHosts = map[string]bool{"127.0.0.1": true, "[::1]": true, "*": true}

// listeningOn is what pids listen on, by port, but for the processes whose
// parent is agentParent (the coding agents Rein started).
func listeningOn(ctx context.Context, pids map[int]bool, agentParent int) ([]listener, error) {
	if len(pids) == 0 {
		return nil, nil
	}
	list := make([]string, 0, len(pids))
	for p := range pids {
		list = append(list, strconv.Itoa(p))
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-iTCP", "-sTCP:LISTEN", "-p", strings.Join(list, ","), "-FpRn").Output()
	if len(out) == 0 && err != nil {
		// lsof exits 1 when nothing matched, which is an answer.
		if _, ok := err.(*exec.ExitError); ok {
			return nil, nil
		}
		return nil, err
	}
	return parseListening(string(out), pids, agentParent), nil
}

// parseListening reads lsof -FpRn (`p501`, `R400`, then `n*:5173`,
// `n127.0.0.1:3000`, `n[::1]:24678`), keeping only the sockets of pids whose
// parent is not agentParent, ordered by port.
func parseListening(out string, pids map[int]bool, agentParent int) []listener {
	var ls []listener
	pid, parent := 0, 0
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
			parent = 0
		case strings.HasPrefix(line, "R"):
			parent, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n") && pids[pid] && parent != agentParent:
			i := strings.LastIndexByte(line, ':')
			p, err := strconv.Atoi(line[i+1:])
			if i <= 1 || err != nil || p <= 0 || !loopbackHosts[line[1:i]] {
				continue // a server on another address is not shown on this Mac
			}
			l := listener{pid: pid, host: line[1:i], port: p}
			if !slices.Contains(ls, l) {
				ls = append(ls, l)
			}
		}
	}
	slices.SortStableFunc(ls, func(a, b listener) int { return a.port - b.port })
	return ls
}

// previewTarget is the lowest port whose `GET /`, at the exact address the
// build's process listens on, answers HTML, and that URL; 0 and "" for none.
// Never `localhost`: on a Mac it can reach another program on the same port
// number at the other loopback address (Docker on [::1], 2026-12-04).
func previewTarget(ctx context.Context, ls []listener, get func(url string) (contentType string, err error)) (int, string) {
	for _, l := range ls {
		hosts := []string{l.host}
		if l.host == "*" {
			hosts = []string{"127.0.0.1", "[::1]"}
		}
		for _, h := range hosts {
			if ctx.Err() != nil {
				return 0, ""
			}
			url := "http://" + h + ":" + strconv.Itoa(l.port) + "/"
			ct, err := get(url)
			if err == nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/html") {
				return l.port, url
			}
		}
	}
	return 0, ""
}

// previewClient follows a redirect only within the page's own origin: a
// server that sends Rein elsewhere is no Preview, and no snapshot is taken of it.
var previewClient = &http.Client{Timeout: previewGetTimeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("it redirects off the Preview, to %s", req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}}

// getContentType is a page's content type; a server error is no page.
func getContentType(url string) (string, error) {
	resp, err := previewClient.Get(url)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.Header.Get("Content-Type"), nil
}
