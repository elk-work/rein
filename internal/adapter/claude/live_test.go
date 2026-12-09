//go:build !windows

package claude

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// Live sessions (Elk V2 builds): one claude process kept open across turns.
// The stub below stands in for `claude -p --input-format stream-json` the
// way claude 2.1.336 behaved in the V2 spike (docs: the scout repo's
// 2026-12-03-elk-v2-claude-headless-spike.md): a result line per turn, the
// process alive after it, and an `interrupt` control request ending the turn
// with `error_during_execution` / `aborted_tools`.

const liveInit = `{"type":"system","subtype":"init","session_id":"live-1","model":"m","permissionMode":"bypassPermissions","claude_code_version":"2.1.336","apiKeySource":"none"}`

// liveResult is a successful turn's result line.
func liveResult(text string) string {
	return `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"live-1","result":"` + text + `","usage":{"input_tokens":1,"output_tokens":1}}`
}

// liveStub writes a stub claude. onUser is shell run for every user message,
// with $n the message's number from 1 and $line the line itself; empty means
// "answer the turn at once". An interrupt request ends the turn as claude
// does, and the process stays.
// extra are more case branches, matched before the stock ones.
func liveStub(t *testing.T, onUser string, extra ...string) string {
	t.Helper()
	if onUser == "" {
		onUser = `echo '` + liveResult("turn '$n'") + `'`
	}
	script := "#!/bin/sh\n" +
		"echo '" + liveInit + "'\n" +
		"n=0\n" +
		"while IFS= read -r line; do\n" +
		"  case \"$line\" in\n" +
		strings.Join(extra, "\n") + "\n" +
		"    *'\"subtype\":\"interrupt\"'*)\n" +
		"      echo '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"x\",\"response\":{\"still_queued\":[]}}}'\n" +
		"      echo '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"stop_reason\":\"tool_use\",\"terminal_reason\":\"aborted_tools\",\"session_id\":\"live-1\"}' ;;\n" +
		"    *'\"type\":\"user\"'*)\n" +
		"      n=$((n+1))\n" +
		"      " + strings.ReplaceAll(onUser, "\n", "\n      ") + " ;;\n" +
		"  esac\n" +
		"done\n"
	path := filepath.Join(t.TempDir(), "claude-live")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func startLive(t *testing.T, bin string, spec adapter.RunSpec) *Session {
	t.Helper()
	spec.Live = true
	if spec.WorktreeDir == "" {
		spec.WorktreeDir = t.TempDir()
	}
	if spec.Prompt == "" {
		spec.Prompt = "first"
	}
	if spec.PermissionMode == "" {
		spec.PermissionMode = adapter.PermissionFull
	}
	a := &Adapter{Binary: bin, DisableWatchdog: true}
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	s := sess.(*Session)
	t.Cleanup(func() {
		_ = s.killNow()
		for range s.Events() {
		}
	})
	return s
}

// nextEvent waits for the next event of one of kinds, skipping others. It
// fails on a terminal event unless one of kinds is terminal.
func nextEvent(t *testing.T, s adapter.Session, within time.Duration, kinds ...adapter.EventKind) adapter.Event {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatalf("the session ended while waiting for %v", kinds)
			}
			if slices.Contains(kinds, ev.Kind) {
				return ev
			}
			if ev.Kind.Terminal() {
				t.Fatalf("the session ended (%s: %v) while waiting for %v", ev.Kind, ev.Err, kinds)
			}
		case <-deadline:
			t.Fatalf("no %v within %s", kinds, within)
		}
	}
}

// quietFor reports whether the session emitted nothing terminal for d.
func quietFor(s adapter.Session, d time.Duration) bool {
	deadline := time.After(d)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok || ev.Kind.Terminal() {
				return false
			}
		case <-deadline:
			return true
		}
	}
}

// alive reports whether pid is a running process. A killed child its parent
// has not yet reaped is a zombie, and kill(pid, 0) still succeeds on it: the
// stub's parent is a plain sh blocked in `read`, and Ubuntu's dash reaps a
// background child only when it next waits, where macOS's sh reaps at once.
// A zombie runs nothing, so it is not alive.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	stat := strings.TrimSpace(string(out))
	return err == nil && stat != "" && !strings.HasPrefix(stat, "Z")
}

func TestLiveSessionStaysOpenAfterResult(t *testing.T) {
	s := startLive(t, liveStub(t, ""), adapter.RunSpec{})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if ev.TurnEnd == nil || ev.TurnEnd.Stopped || ev.TurnEnd.Text != "turn 1" {
		t.Fatalf("first turn end = %+v", ev.TurnEnd)
	}
	if err := s.Send(context.Background(), "second"); err != nil {
		t.Fatalf("Send between turns: %v", err)
	}
	ev = nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if ev.TurnEnd.Text != "turn 2" {
		t.Fatalf("second turn end = %+v", ev.TurnEnd)
	}
	if !alive(s.cmd.Process.Pid) {
		t.Fatal("the process ended after a turn")
	}
}

func TestNonLiveSessionStillClosesAtResult(t *testing.T) {
	sess := startStub(t, liveStub(t, ""), adapter.RunSpec{})
	evs := drain(t, sess)
	last := evs[len(evs)-1]
	if last.Kind != adapter.EventDone || last.Result.Summary != "turn 1" {
		t.Fatalf("last event = %s %+v", last.Kind, last.Result)
	}
	for _, ev := range evs {
		if ev.Kind == adapter.EventTurnEnd {
			t.Fatal("a run session emitted a turn end")
		}
	}
}

func TestLiveIdleClockOnlyRunsInATurn(t *testing.T) {
	// Turn 2 never answers.
	s := startLive(t, liveStub(t, `[ "$n" = 1 ] && echo '`+liveResult("turn '$n'")+`'`),
		adapter.RunSpec{Timeouts: adapter.Timeouts{Idle: 500 * time.Millisecond}})
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if !quietFor(s, 1200*time.Millisecond) {
		t.Fatal("an idle session between turns was killed")
	}
	if err := s.Send(context.Background(), "second"); err != nil {
		t.Fatal(err)
	}
	ev := nextEvent(t, s, 10*time.Second, adapter.EventError, adapter.EventDone)
	if ev.Result == nil || ev.Result.Status != adapter.StatusTimedOut {
		t.Fatalf("a silent turn ended %s %+v, want timed out", ev.Kind, ev.Result)
	}
}

func TestLiveTotalTimeoutIsPerTurn(t *testing.T) {
	// Turns 1 and 2 answer at once; turn 3 keeps talking and never ends.
	chatter := `{"type":"assistant","message":{"id":"m","role":"assistant","content":[{"type":"text","text":"still going"}]}}`
	s := startLive(t, liveStub(t, `if [ "$n" -lt 3 ]; then echo '`+liveResult("turn '$n'")+`'; else
( while :; do echo '`+chatter+`'; sleep 0.05; done ) &
fi`), adapter.RunSpec{Timeouts: adapter.Timeouts{Total: 1500 * time.Millisecond}})
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if !quietFor(s, 2*time.Second) {
		t.Fatal("the session was killed between turns")
	}
	_ = s.Send(context.Background(), "two")
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	_ = s.Send(context.Background(), "three")
	ev := nextEvent(t, s, 10*time.Second, adapter.EventError, adapter.EventDone)
	if ev.Result == nil || ev.Result.Status != adapter.StatusTimedOut {
		t.Fatalf("an endless turn ended %s %+v, want timed out", ev.Kind, ev.Result)
	}
}

// Review Focus 3: Stop during a long tool call. The turn ends, the tool's
// children are gone, the process stays, and the next message runs in the
// same session. The stub starts a long child the way a background Bash does.
func TestStopTurnDuringBashKeepsSession(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child")
	toolUse := `{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"python3 -c \"import time; time.sleep(60)\""}}]}}`
	s := startLive(t, liveStub(t, `if [ "$n" = 1 ]; then echo '`+toolUse+`'; sleep 60 & echo $! > `+pidFile+`; else echo '`+liveResult("turn '$n'")+`'; fi`), adapter.RunSpec{})
	nextEvent(t, s, 10*time.Second, adapter.EventToolUse)
	var child int
	for i := 0; i < 200 && child == 0; i++ {
		b, _ := os.ReadFile(pidFile)
		child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		time.Sleep(10 * time.Millisecond)
	}
	if child == 0 || !alive(child) {
		t.Fatal("the stub's tool child never started")
	}

	var stopper adapter.TurnStopper = s
	start := time.Now()
	if err := stopper.StopTurn(context.Background()); err != nil {
		t.Fatalf("StopTurn: %v", err)
	}
	ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if !ev.TurnEnd.Stopped {
		t.Errorf("turn end after a stop = %+v, want Stopped", ev.TurnEnd)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the stop took %s", d)
	}
	for i := 0; i < 100 && alive(child); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(child) {
		t.Error("the tool's child process outlived the stop")
	}
	if !alive(s.cmd.Process.Pid) {
		t.Fatal("Stop ended claude itself")
	}
	_ = s.Send(context.Background(), "next")
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd); ev.TurnEnd.Stopped || ev.TurnEnd.Text != "turn 2" {
		t.Errorf("the next message's turn = %+v", ev.TurnEnd)
	}
}

func TestStopTurnSendsInterruptNotASignal(t *testing.T) {
	log := filepath.Join(t.TempDir(), "stdin")
	s := startLive(t, liveStub(t, `echo "$line" >> `+log+`; [ "$n" = 1 ] && echo '`+liveResult("turn '$n'")+`'`), adapter.RunSpec{})
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	_ = s.Send(context.Background(), "hang")
	time.Sleep(100 * time.Millisecond)
	if err := s.StopTurn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd); !ev.TurnEnd.Stopped {
		t.Errorf("turn end = %+v", ev.TurnEnd)
	}
	if !alive(s.cmd.Process.Pid) {
		t.Fatal("the process died")
	}
}

func liveArgs(t *testing.T, spec adapter.RunSpec) []string {
	t.Helper()
	a := &Adapter{DisableWatchdog: true}
	spec.Live = true
	spec.WorktreeDir = "/wt"
	spec.PermissionMode = adapter.PermissionFull
	s := &Session{tmpDir: t.TempDir()}
	args, err := a.buildArgs(spec, "bypassPermissions", s)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func TestBuildArgsLiveFirstStartUsesSessionID(t *testing.T) {
	args := liveArgs(t, adapter.RunSpec{SessionID: "11111111-1111-4111-8111-111111111111", Prompt: "go"})
	if !containsSeq(args, []string{"--session-id", "11111111-1111-4111-8111-111111111111"}) {
		t.Errorf("argv has no --session-id: %v", args)
	}
	if slices.Contains(args, "--resume") {
		t.Errorf("a first start resumes: %v", args)
	}
}

// D3: resume keeps the session id but drops back to the default permission
// mode unless re-passed, so the resume argv is the first start's with only
// --session-id X swapped for --resume X.
func TestBuildArgsResumeRepassesEveryFlag(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	spec := adapter.RunSpec{SessionID: id, Prompt: "go", Model: "m", Effort: "high",
		SystemPrompt: "sys", DeniedTools: []string{"X"}}
	first := liveArgs(t, spec)
	spec.ResumeID = id
	resumed := liveArgs(t, spec)
	want := slices.Clone(first)
	i := slices.Index(want, "--session-id")
	want[i] = "--resume"
	norm := func(a []string) []string {
		out := slices.Clone(a)
		for j, v := range out {
			if j > 0 && (out[j-1] == "--mcp-config" || out[j-1] == "--settings") {
				out[j] = filepath.Base(v)
			}
		}
		return out
	}
	if !slices.Equal(norm(resumed), norm(want)) {
		t.Errorf("resume argv\n got %v\nwant %v", resumed, want)
	}
}

func TestLimitTurnEndCarriesResetTime(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Unix()
	rl := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":` + strconv.FormatInt(reset, 10) + `}}`
	failed := `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"live-1","result":"limit"}`
	s := startLive(t, liveStub(t, `echo '`+rl+`'; echo '`+failed+`'`), adapter.RunSpec{})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if ev.TurnEnd.LimitUntil.Unix() != reset {
		t.Errorf("LimitUntil = %v, want %v", ev.TurnEnd.LimitUntil, time.Unix(reset, 0))
	}
	if ev.TurnEnd.Stopped || ev.TurnEnd.Failed {
		t.Errorf("a limit turn read as a stop or a failure: %+v", ev.TurnEnd)
	}
}

// The session's environment carries the switch that makes --add-dir load the
// worktree's CLAUDE.md, which --setting-sources "" would otherwise drop.
func TestSessionEnvLoadsTheWorktreesClaudeMD(t *testing.T) {
	onUser := `printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"live-1","result":"md=%s"}\n' "$CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD"`
	s := startLive(t, liveStub(t, onUser), adapter.RunSpec{})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if ev.TurnEnd.Text != "md=1" {
		t.Errorf("turn end text = %q, want md=1", ev.TurnEnd.Text)
	}
}

// A turn that ends on an error result, with no Stop and no limit, is Failed:
// the run loop must not report it as an ordinary "Done for now".
func TestErrorTurnEndIsFailed(t *testing.T) {
	failed := `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"live-1","result":"boom"}`
	s := startLive(t, liveStub(t, `echo '`+failed+`'`), adapter.RunSpec{})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if !ev.TurnEnd.Failed || ev.TurnEnd.Stopped || !ev.TurnEnd.LimitUntil.IsZero() {
		t.Errorf("turn end = %+v, want Failed", ev.TurnEnd)
	}
}

// ---- asks (D1: ASK-A over --permission-prompt-tool stdio)

func canUse(id, command string) string {
	return `{"type":"control_request","request_id":"` + id + `","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"` + command + `"},"tool_use_id":"tu-` + id + `"}}`
}

// onResponse is a case branch run for every control_response Rein writes,
// after logging it to log.
func onResponse(log, then string) string {
	return "    *'\"type\":\"control_response\"'*)\n      echo \"$line\" >> " + log + "\n      " + then + " ;;"
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return string(b)
}

// The flags the V2 spike found: `--permission-prompts host` alone auto-denies
// every call, and asks arrive only with the Agent SDK's hidden
// `--permission-prompt-tool stdio`. A CLI upgrade that drops it fails here
// first, not in a builder's session.
func TestBuildArgvAsksOverStdio(t *testing.T) {
	args := liveArgs(t, adapter.RunSpec{SessionID: "s", Prompt: "go"})
	for _, want := range [][]string{{"--permission-mode", "manual"}, {"--permission-prompt-tool", "stdio"}} {
		if !containsSeq(args, want) {
			t.Errorf("argv missing %v: %v", want, args)
		}
	}
	if slices.Contains(args, "bypassPermissions") {
		t.Errorf("a live session bypasses permissions: %v", args)
	}
}

func TestFreeToolNeverAsks(t *testing.T) {
	log := filepath.Join(t.TempDir(), "responses")
	s := startLive(t, liveStub(t, `echo '`+canUse("r1", "npm test")+`'`,
		onResponse(log, `echo '`+liveResult("done")+`'`)), adapter.RunSpec{})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd, adapter.EventPermissionRequest)
	if ev.Kind != adapter.EventTurnEnd {
		t.Fatalf("npm test asked: %+v", ev.Permission)
	}
	got := readLog(t, log)
	if !strings.Contains(got, `"request_id":"r1"`) || !strings.Contains(got, `"behavior":"allow"`) ||
		!strings.Contains(got, `"updatedInput":{"command":"npm test"}`) {
		t.Errorf("response = %s", got)
	}
}

func TestAskWaitsForRespond(t *testing.T) {
	log := filepath.Join(t.TempDir(), "responses")
	s := startLive(t, liveStub(t, `echo '`+canUse("r'$n'", "npm install x")+`'`,
		onResponse(log, `echo '`+liveResult("done")+`'`)), adapter.RunSpec{})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest)
	p := ev.Permission
	if p.ID != "r1" || p.Kind != "install" || p.Summary != "npm install x" || p.Tool != "Bash" {
		t.Fatalf("request = %+v", p)
	}
	if !quietFor(s, 200*time.Millisecond) || readLog(t, log) != "" {
		t.Fatal("the ask did not wait for an answer")
	}
	if err := s.Respond(context.Background(), adapter.PermissionResponse{ID: "r1", Allow: true}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if got := readLog(t, log); !strings.Contains(got, `"behavior":"allow"`) || !strings.Contains(got, `"updatedInput":{"command":"npm install x"}`) {
		t.Errorf("allow response = %s", got)
	}

	_ = s.Send(context.Background(), "again")
	nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest)
	if err := s.Respond(context.Background(), adapter.PermissionResponse{ID: "r1"}); err == nil {
		t.Error("an answer to a request that is not open was taken")
	}
	_ = s.Respond(context.Background(), adapter.PermissionResponse{ID: "r2", Allow: false, Reason: "Not now"})
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if got := readLog(t, log); !strings.Contains(got, `"behavior":"deny","message":"Not now"`) {
		t.Errorf("deny response = %s", got)
	}
}

// The CLI asks parallel calls one at a time, the next only after the
// previous answer; Rein forwards them in that order.
func TestParallelAsksAreSerialised(t *testing.T) {
	log := filepath.Join(t.TempDir(), "responses")
	next := `k=$((k+1)); if [ "$k" -lt 3 ]; then echo '` + canUse("r'$((k+1))'", "curl https://x") + `'; else echo '` + liveResult("done") + `'; fi`
	s := startLive(t, liveStub(t, `k=0; echo '`+canUse("r1", "curl https://x")+`'`, onResponse(log, next)), adapter.RunSpec{})
	for i, allow := range []bool{true, false, false} {
		ev := nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest)
		if want := "r" + strconv.Itoa(i+1); ev.Permission.ID != want {
			t.Fatalf("request %d = %s, want %s", i+1, ev.Permission.ID, want)
		}
		if !quietFor(s, 100*time.Millisecond) {
			t.Fatal("the session ended")
		}
		_ = s.Respond(context.Background(), adapter.PermissionResponse{ID: ev.Permission.ID, Allow: allow, Reason: "Not now"})
	}
	nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd)
	if got := strings.Count(readLog(t, log), "control_response"); got != 3 {
		t.Errorf("responses written = %d, want 3", got)
	}
}

func TestOpenAskPausesWatchdogs(t *testing.T) {
	log := filepath.Join(t.TempDir(), "responses")
	// After the answer the turn goes silent, so the clocks must kill it.
	s := startLive(t, liveStub(t, `echo '`+canUse("r1", "npm install x")+`'`, onResponse(log, ":")),
		adapter.RunSpec{Timeouts: adapter.Timeouts{Idle: time.Second, Total: 1500 * time.Millisecond}})
	nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest)
	if !quietFor(s, 3*time.Second) {
		t.Fatal("a turn waiting on the builder was killed")
	}
	_ = s.Respond(context.Background(), adapter.PermissionResponse{ID: "r1", Allow: true})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventError, adapter.EventDone)
	if ev.Result == nil || ev.Result.Status != adapter.StatusTimedOut {
		t.Fatalf("after the answer the silent turn ended %s %+v, want timed out", ev.Kind, ev.Result)
	}
}

// An interrupt during an open ask: the CLI withdraws it with
// control_cancel_request, and Rein says so, so the build closes the ask.
func TestInterruptWithdrawsOpenAsk(t *testing.T) {
	cancel := "    *'\"subtype\":\"interrupt\"'*)\n" +
		"      echo '{\"type\":\"control_cancel_request\",\"request_id\":\"r1\"}'\n" +
		"      echo '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"terminal_reason\":\"aborted_tools\",\"session_id\":\"live-1\"}' ;;"
	s := startLive(t, liveStub(t, `echo '`+canUse("r1", "npm install x")+`'`, cancel), adapter.RunSpec{})
	nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest)
	if err := s.StopTurn(context.Background()); err != nil {
		t.Fatal(err)
	}
	ev := nextEvent(t, s, 10*time.Second, adapter.EventPermissionRequest)
	if ev.Permission.ID != "r1" || !ev.Permission.Withdrawn {
		t.Fatalf("after the cancel: %+v, want r1 withdrawn", ev.Permission)
	}
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd); !ev.TurnEnd.Stopped {
		t.Errorf("turn end = %+v", ev.TurnEnd)
	}
	if err := s.Respond(context.Background(), adapter.PermissionResponse{ID: "r1", Allow: true}); err == nil {
		t.Error("an answer to a withdrawn ask was taken")
	}
}

// A delete asks only for what was tracked at the build's base commit.
func TestDeleteAsksOnlyForWhatExistedBeforeTheBuild(t *testing.T) {
	wt := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", wt}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(wt, "old.txt"), []byte("x"), 0o600)
	for _, args := range [][]string{{"add", "old.txt"}, {"-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "-m", "y"}} {
		if out, err := exec.Command("git", append([]string{"-C", wt}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	base, _ := exec.Command("git", "-C", wt, "rev-parse", "HEAD").Output()
	log := filepath.Join(t.TempDir(), "responses")
	s := startLive(t, liveStub(t, `if [ "$n" = 1 ]; then echo '`+canUse("r1", "rm new.txt")+`'; else echo '`+canUse("r2", "rm old.txt")+`'; fi`,
		onResponse(log, `echo '`+liveResult("done")+`'`)),
		adapter.RunSpec{WorktreeDir: wt, BaseSHA: strings.TrimSpace(string(base))})
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd, adapter.EventPermissionRequest); ev.Kind != adapter.EventTurnEnd {
		t.Fatal("deleting a file the build made asked")
	}
	_ = s.Send(context.Background(), "two")
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd, adapter.EventPermissionRequest); ev.Kind != adapter.EventPermissionRequest || ev.Permission.Kind != "delete" {
		t.Fatalf("deleting a file from before the build: %s %+v", ev.Kind, ev.Permission)
	}
}

// A message sent mid-turn is queued by claude and answered as a turn of its
// own after the first result (testdata/multiturn.jsonl has one result per
// message). That second turn is a turn: Stop reaches it.
func TestSteerQueuedBehindATurnIsItsOwnTurn(t *testing.T) {
	text := `{"type":"assistant","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"on the steer"}]}}`
	s := startLive(t, liveStub(t, `if [ "$n" = 2 ]; then echo '`+liveResult("turn 1")+`'; echo '`+text+`'; fi`), adapter.RunSpec{})
	time.Sleep(100 * time.Millisecond)
	_ = s.Send(context.Background(), "steer")
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd); ev.TurnEnd.Text != "turn 1" {
		t.Fatalf("first turn end = %+v", ev.TurnEnd)
	}
	nextEvent(t, s, 10*time.Second, adapter.EventText)
	if err := s.StopTurn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, s, 10*time.Second, adapter.EventTurnEnd); !ev.TurnEnd.Stopped {
		t.Errorf("the steer's turn did not stop: %+v", ev.TurnEnd)
	}
}

// Resuming a session claude no longer has (measured on 2.1.336): one failed
// result naming it, no init, and the process exits 1. That is no turn; the
// session ends with ErrSessionNotFound so the build can start afresh.
func TestResumeOfAMissingSessionSaysSo(t *testing.T) {
	missing := `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"session_id":"gone","errors":["No conversation found with session ID: gone"]}`
	path := filepath.Join(t.TempDir(), "claude-gone")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho '"+missing+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := startLive(t, path, adapter.RunSpec{ResumeID: "gone", Prompt: "-"})
	ev := nextEvent(t, s, 10*time.Second, adapter.EventError, adapter.EventDone, adapter.EventTurnEnd)
	if ev.Kind != adapter.EventError || !errors.Is(ev.Err, adapter.ErrSessionNotFound) {
		t.Fatalf("got %s %v, want an error that is ErrSessionNotFound", ev.Kind, ev.Err)
	}
}
