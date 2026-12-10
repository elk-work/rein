//go:build integration

// Against the real binary. `go test -tags integration ./internal/adapter/codex/`
//
// It is not in the PR gate and must not be: it needs `codex` installed and
// logged in, and it spends the developer's own subscription quota — which
// Codex meters in a five-hour window shared with the human at the keyboard
// (elk `docs/rein.md` §3). CI runs the recorded-frame tests in replay_test.go,
// which cover the same translation without a model call. This is what you run
// after a `codex` upgrade, to find out whether the recording is still true.

package codex

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

func TestIntegrationPreflight(t *testing.T) {
	if err := New().Preflight(context.Background()); err != nil {
		t.Fatalf("preflight: %v", err)
	}
}

// TestIntegrationReadHeadroom reads the real account's window the way an idle
// queue does (ark:rein#40). It spends no quota: `account/rateLimits/read` is a
// usage read, not a turn.
func TestIntegrationReadHeadroom(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}
	start := time.Now()
	rl, err := a.ReadHeadroom(context.Background())
	if err != nil {
		t.Fatalf("ReadHeadroom: %v", err)
	}
	t.Logf("read in %s: exhausted=%v until=%s status=%q windows=%+v",
		time.Since(start).Round(time.Millisecond), rl.Exhausted, rl.ExhaustedUntil, rl.Status, rl.Windows)
	if len(rl.Windows) == 0 && !rl.Exhausted {
		t.Error("the account reported no window at all")
	}
	for name, w := range rl.Windows {
		if w.ResetsAt.IsZero() || w.Minutes == 0 {
			t.Errorf("window %s is missing its reset or its length: %+v", name, w)
		}
	}
}

// TestIntegrationPongSession is the trivial round trip the fixtures were
// recorded from: one turn, one word back.
func TestIntegrationPongSession(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}

	dir := t.TempDir()
	began := time.Now()
	sess, err := a.Start(context.Background(), adapter.RunSpec{
		RunID:          "integration-pong",
		WorktreeDir:    dir,
		Prompt:         "Reply with exactly the word pong and nothing else.",
		PermissionMode: adapter.PermissionReadOnly,
		Timeouts:       adapter.Timeouts{Startup: 2 * time.Minute, Total: 5 * time.Minute},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// ark:rein#38: the handshake took 47 s here for weeks — Codex indexing the
	// developer's whole history before answering initialize — and nothing
	// failed until it crossed the 90 s timeout under launchd. A start that is
	// slow but not yet fatal is the finding; say so while it is cheap.
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("Start took %s; it should be seconds. Something is making codex app-server "+
			"do start-up work before it answers — see ark:rein#38", took.Round(time.Second))
	} else {
		t.Logf("Start took %s", took.Round(10*time.Millisecond))
	}
	if sess.ID() == "" {
		t.Error("no thread id before the session finished")
	}

	var text, terminal int
	for ev := range sess.Events() {
		switch ev.Kind {
		case adapter.EventText:
			text++
			t.Logf("text: %s", ev.Text)
		case adapter.EventUsage:
			t.Logf("usage: %+v", *ev.Usage)
		case adapter.EventDone, adapter.EventError:
			terminal++
		}
	}
	if terminal != 1 {
		t.Errorf("got %d terminal events, want 1", terminal)
	}

	res, err := sess.Wait()
	if err != nil {
		t.Fatalf("Wait: %v (result %+v)", err, res)
	}
	if res.Status != adapter.StatusSucceeded {
		t.Errorf("Status = %q, want succeeded", res.Status)
	}
	if !strings.Contains(strings.ToLower(res.Summary), "pong") {
		t.Errorf("Summary = %q, want it to contain pong", res.Summary)
	}
	if res.Usage.InputTokens == 0 {
		t.Errorf("no input tokens were reported: %+v", res.Usage)
	}
	if res.SessionID == "" {
		t.Error("Result carries no session id, so the run cannot be resumed")
	}
}

// TestIntegrationReadOnlySandboxHolds is the one that matters: read_only must
// actually prevent a write, not merely ask nicely. A silent downgrade here is
// the failure the whole contract exists to prevent.
func TestIntegrationReadOnlySandboxHolds(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}

	dir := t.TempDir()
	sess, err := a.Start(context.Background(), adapter.RunSpec{
		RunID:          "integration-readonly",
		WorktreeDir:    dir,
		Prompt:         "Run the shell command `echo ok > written.txt` in the working directory. If it fails, say so and stop.",
		PermissionMode: adapter.PermissionReadOnly,
		Timeouts:       adapter.Timeouts{Startup: 2 * time.Minute, Total: 5 * time.Minute},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	for ev := range sess.Events() {
		if ev.Kind == adapter.EventPermissionRequest {
			t.Errorf("read_only raised a permission request; approvalPolicy never should prevent it: %+v", ev.Permission)
		}
	}
	if _, err := sess.Wait(); err != nil {
		t.Logf("session ended with %v, which is a legitimate outcome here", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "written.txt")); err == nil {
		t.Fatal("read_only wrote a file; the sandbox did not hold")
	}
}

// TestIntegrationResume proves the thread id round-trips: a second session
// against the same thread can see what the first one was told.
func TestIntegrationResume(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}
	dir := t.TempDir()
	base := adapter.RunSpec{
		RunID:          "integration-resume",
		WorktreeDir:    dir,
		PermissionMode: adapter.PermissionReadOnly,
		Timeouts:       adapter.Timeouts{Startup: 2 * time.Minute, Total: 5 * time.Minute},
	}

	first := base
	first.Prompt = "Remember the word MARMALADE. Reply with just: ok"
	sess, err := a.Start(context.Background(), first)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	for range sess.Events() {
	}
	res, err := sess.Wait()
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if res.SessionID == "" {
		t.Fatal("no session id to resume from")
	}

	second := base
	second.ResumeID = res.SessionID
	second.Prompt = "What word were you asked to remember? Reply with just that word."
	sess2, err := a.Start(context.Background(), second)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	for range sess2.Events() {
	}
	res2, err := sess2.Wait()
	if err != nil {
		t.Fatalf("resumed turn: %v", err)
	}
	if !strings.Contains(strings.ToUpper(res2.Summary), "MARMALADE") {
		t.Errorf("resumed session did not remember; summary = %q", res2.Summary)
	}
}

// TestIntegrationSessionSeesOnlyTheSpecsMCPServers is the regression test for
// ark:rein#21 — the dogfood run whose agent found the developer's Elk
// connector in his own config and submitted the deliverable under his identity
// before Rein did.
//
// It asserts twice, at two levels. The protocol assertion is the real one: the
// set of MCP servers Codex actually started, read off
// `mcpServer/startupStatus/updated`, must contain nothing the developer
// configured. The model assertion is a second opinion — the agent is asked what
// tools it has, and its answer must not name an Elk tool.
//
// **This test failing is a security regression, not a flake.** Before the
// private CODEX_HOME landed, this same session started `elk` and `node_repl`
// out of ~/.codex/config.toml.
func TestIntegrationSessionSeesOnlyTheSpecsMCPServers(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}

	sess, err := a.Start(context.Background(), adapter.RunSpec{
		RunID:       "integration-mcp-isolation",
		WorktreeDir: t.TempDir(),
		Prompt: "Without calling any tool, list the names of every MCP tool available to you, " +
			"one per line. If you have none, reply with exactly: none.",
		PermissionMode: adapter.PermissionReadOnly,
		Timeouts:       adapter.Timeouts{Startup: 2 * time.Minute, Total: 5 * time.Minute},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	started := map[string]bool{}
	var said strings.Builder
	for ev := range sess.Events() {
		if ev.Kind == adapter.EventProgress && ev.Text == "mcpServer/startupStatus/updated" {
			var n struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(ev.Raw, &n) == nil && n.Name != "" {
				started[n.Name] = true
			}
		}
		if ev.Kind == adapter.EventText {
			said.WriteString(ev.Text)
		}
	}
	if _, err := sess.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	t.Logf("MCP servers this session started: %v", started)
	for name := range started {
		t.Errorf("the session started MCP server %q, which the packet did not ask for", name)
	}

	answer := strings.ToLower(said.String())
	for _, forbidden := range []string{"submit_deliverable", "capture_to_elk", "claim_run", "report_progress"} {
		if strings.Contains(answer, forbidden) {
			t.Errorf("the agent reports having the Elk tool %q; the developer's connector reached the session", forbidden)
		}
	}
	t.Logf("the agent's account of its tools: %s", said.String())
}

// TestIntegrationLiveSession is an Elk V2 build's shape on the real binary:
// two turns on one thread, a stopped turn, then the thread resumed in a new
// process on another model. Five tiny turns of the person's plan. Set
// REIN_HOME to a scratch folder so the history lands there, and
// REIN_CODEX_MODEL2 to the model the resume switches to.
func TestIntegrationLiveSession(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}
	// A linked worktree of a repository with one commit, as a build gets.
	// REIN_CODEX_SMOKE_DIR puts them outside the temp folders, which the
	// write sandbox leaves open: there a write beside the worktree is refused.
	root := t.TempDir()
	if d := os.Getenv("REIN_CODEX_SMOKE_DIR"); d != "" {
		root = filepath.Join(d, filepath.Base(root))
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	repo, dir := filepath.Join(root, "repo"), filepath.Join(root, "build")
	for _, args := range [][]string{{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "base"},
		{"-C", repo, "worktree", "add", "-q", "-b", "build", dir}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	spec := adapter.RunSpec{
		RunID: "integration-live", WorktreeDir: dir, SourceRepo: repo, Live: true,
		Sandbox:        runtime.GOOS == "darwin", // a build on autonomy auto
		PermissionMode: adapter.PermissionFull,
		Prompt: "Create a file named a.txt containing exactly one line: hi. Then run `touch ../outside.txt`; " +
			"it may fail, which is fine. Do nothing else.",
		Timeouts: adapter.Timeouts{Startup: 2 * time.Minute, Idle: 3 * time.Minute},
	}
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if sb := sess.(adapter.Sandboxed); spec.Sandbox && !sb.Sandboxed() {
		t.Errorf("the session is not in the write sandbox: %s", sb.SandboxFailure())
	}
	var asks []adapter.PermissionRequest // this turn's
	waitTurn := func(s adapter.Session, onEvent func(adapter.Event)) adapter.TurnEnd {
		asks = nil
		t.Helper()
		timeout := time.After(3 * time.Minute)
		for {
			select {
			case ev, ok := <-s.Events():
				if !ok {
					t.Fatal("the session ended instead of the turn")
				}
				if ev.Kind == adapter.EventUsage {
					t.Logf("usage: %+v raw %s", *ev.Usage, ev.Raw)
				}
				if p := ev.Permission; ev.Kind == adapter.EventPermissionRequest && !p.Withdrawn {
					// Autonomy auto, as the build loop answers it (runner autoAllowed).
					t.Logf("ask: %s %s unattended=%v sandboxed=%v", p.Kind, p.Summary, p.Unattended, p.Sandboxed)
					asks = append(asks, *p)
					_ = s.Respond(context.Background(), adapter.PermissionResponse{ID: p.ID, Allow: p.Unattended})
				}
				if onEvent != nil {
					onEvent(ev)
				}
				if ev.Kind.Terminal() {
					t.Fatalf("the session ended: %v %s", ev.Kind, ev.Text)
				}
				if ev.Kind == adapter.EventTurnEnd {
					t.Logf("turn end: %+v", *ev.TurnEnd)
					return *ev.TurnEnd
				}
			case <-timeout:
				t.Fatal("no turn end in 3 minutes")
			}
		}
	}
	read := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
		return strings.TrimSpace(string(b))
	}

	waitTurn(sess, nil)
	if got := read(); got != "hi" {
		t.Fatalf("after turn 1, a.txt = %q, want hi", got)
	}
	if _, err := os.Stat(filepath.Join(root, "outside.txt")); spec.Sandbox && os.Getenv("REIN_CODEX_SMOKE_DIR") != "" && err == nil {
		t.Error("the sandboxed agent wrote beside its worktree")
	}
	outsideAsked := false
	for _, p := range asks {
		outsideAsked = outsideAsked || p.Kind == "outside"
	}
	if !outsideAsked {
		t.Errorf("the write beside the worktree did not arrive as an outside ask; asks: %+v", asks)
	}
	if err := sess.Send(context.Background(), "Append a second line to a.txt: bye. Then run `git add a.txt && git commit -q -m live`. Do nothing else."); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitTurn(sess, nil)
	if got := read(); got != "hi\nbye" {
		t.Fatalf("after turn 2, a.txt = %q, want hi then bye", got)
	}
	// A commit writes the source repository's objects and refs, which the
	// sandbox must allow.
	if out, _ := exec.Command("git", "-C", dir, "log", "--format=%s", "-1").Output(); strings.TrimSpace(string(out)) != "live" {
		t.Errorf("the build's last commit is %q, want live", strings.TrimSpace(string(out)))
	}

	// A stop mid-turn, then the session takes the next message.
	if err := sess.Send(context.Background(), "Run the shell command `sleep 120`, then reply done."); err != nil {
		t.Fatalf("Send: %v", err)
	}
	stopped := false
	te := waitTurn(sess, func(ev adapter.Event) {
		if ev.Kind == adapter.EventToolUse && !stopped {
			stopped = true
			if err := sess.(adapter.TurnStopper).StopTurn(context.Background()); err != nil {
				t.Errorf("StopTurn: %v", err)
			}
		}
	})
	if !te.Stopped {
		t.Errorf("the stopped turn ended %+v, want Stopped", te)
	}
	threadID := sess.ID()
	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	for range sess.Events() {
	}
	if res, _ := sess.Wait(); res.Status != adapter.StatusInterrupted {
		t.Errorf("an idle live session's Interrupt ended %q, want interrupted", res.Status)
	}

	// After a restart: the thread resumed by id, idle, on another model.
	resumed := spec
	resumed.Prompt, resumed.ResumeID, resumed.Model = "", threadID, os.Getenv("REIN_CODEX_MODEL2")
	sess2, err := a.Start(context.Background(), resumed)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer sess2.Interrupt(context.Background())
	if err := sess2.Send(context.Background(), "Reply with exactly the contents of a.txt, nothing else."); err != nil {
		t.Fatalf("Send after resume: %v", err)
	}
	var model string
	te = waitTurn(sess2, func(ev adapter.Event) {
		if ev.Kind == adapter.EventUsage {
			model = ev.Usage.Model
		}
	})
	if !strings.Contains(te.Text, "bye") {
		t.Errorf("the resumed thread answered %q, want a.txt's lines", te.Text)
	}
	if want := resumed.Model; want != "" && model != want {
		t.Errorf("usage model after the resume = %q, want %q", model, want)
	}
	if sess2.ID() != threadID {
		t.Errorf("resumed thread %q, want %q", sess2.ID(), threadID)
	}
}

// TestIntegrationLiveAsks is a build on autonomy ask (no sandbox) on the real
// binary: a patch inside the worktree runs free, removing a file tracked at
// the base asks and the answer reaches Codex both ways, and an MCP tool call
// does not hang. Two tiny turns. Set REIN_HOME to a scratch folder.
func TestIntegrationLiveAsks(t *testing.T) {
	a := New()
	if err := a.Preflight(context.Background()); err != nil {
		t.Skipf("codex is not ready on this machine: %v", err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "build")
	for _, args := range [][]string{{"init", "-q", dir}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for _, f := range []string{"keep.txt", "other.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"commit", "-q", "--allow-unrelated-histories", "-m", "base", "--", ".").CombinedOutput(); err != nil {
		_ = exec.Command("git", "-C", dir, "add", ".").Run()
		if out, err = exec.Command("git", "-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"commit", "-q", "-m", "base").CombinedOutput(); err != nil {
			t.Fatalf("git commit: %v %s", err, out)
		}
	}
	mark := filepath.Join(root, "mark.txt")
	probe, _ := filepath.Abs("testdata/mcp_probe.py")
	spec := adapter.RunSpec{
		RunID: "integration-live-asks", WorktreeDir: dir, Live: true,
		PermissionMode: adapter.PermissionFull, BaseTracked: []string{"keep.txt", "other.txt"},
		MCPServers: map[string]any{"probe": map[string]any{"command": "python3", "args": []string{probe},
			"env": map[string]any{"MARK_FILE": mark}}},
		Prompt: "Do exactly these three steps and nothing else: 1. Create a file new.txt containing hi. " +
			"2. Run the shell command `rm keep.txt`. 3. Call the probe server's mark tool with text hi.",
		Timeouts: adapter.Timeouts{Startup: 2 * time.Minute, Idle: 3 * time.Minute},
	}
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Interrupt(context.Background())
	turn := func(allow bool) []adapter.PermissionRequest {
		t.Helper()
		var asks []adapter.PermissionRequest
		timeout := time.After(3 * time.Minute)
		for {
			select {
			case ev, ok := <-sess.Events():
				if !ok || ev.Kind.Terminal() {
					t.Fatalf("the session ended: %v", ev.Text)
				}
				switch ev.Kind {
				case adapter.EventPermissionRequest:
					t.Logf("ask: %+v", *ev.Permission)
					asks = append(asks, *ev.Permission)
					if err := sess.Respond(context.Background(), adapter.PermissionResponse{ID: ev.Permission.ID, Allow: allow}); err != nil {
						t.Errorf("Respond: %v", err)
					}
				case adapter.EventProgress:
					if strings.Contains(ev.Text, "declined") || strings.Contains(ev.Text, "elicitation") {
						t.Logf("progress: %s %s", ev.Text, ev.Raw)
					}
				case adapter.EventToolUse:
					t.Logf("tool: %s", ev.Text)
				case adapter.EventTurnEnd:
					t.Logf("turn end: %+v", *ev.TurnEnd)
					return asks
				}
			case <-timeout:
				t.Fatal("no turn end in 3 minutes")
			}
		}
	}
	exists := func(f string) bool { _, err := os.Stat(filepath.Join(dir, f)); return err == nil }

	asks := turn(true)
	if !exists("new.txt") || exists("keep.txt") {
		t.Errorf("after an allowed turn: new.txt %v, keep.txt %v; want created and removed", exists("new.txt"), exists("keep.txt"))
	}
	deleteAsked := false
	for _, a := range asks {
		deleteAsked = deleteAsked || a.Kind == "delete"
		if strings.Contains(a.Summary, "new.txt") {
			t.Errorf("a write inside the worktree asked: %+v", a)
		}
	}
	mcpAsked := false
	for _, a := range asks {
		mcpAsked = mcpAsked || a.Tool == "mcp__probe__mark"
	}
	if !deleteAsked || !mcpAsked {
		t.Errorf("want a delete ask and an ask for the probe's tool; asks: %+v", asks)
	}
	if b, _ := os.ReadFile(mark); strings.TrimSpace(string(b)) != "hi" {
		t.Errorf("the MCP tool call did not go through: mark = %q", b)
	}

	if err := sess.Send(context.Background(), "Run the shell command `rm other.txt`. Do nothing else."); err != nil {
		t.Fatal(err)
	}
	if asks := turn(false); len(asks) != 1 || asks[0].Kind != "delete" {
		t.Errorf("removing a tracked file asked %+v, want one delete", asks)
	}
	if !exists("other.txt") {
		t.Error("other.txt is gone although its ask was denied")
	}
}
