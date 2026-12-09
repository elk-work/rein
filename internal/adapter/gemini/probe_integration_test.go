//go:build integration && !windows

package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// The ask probe: the real Gemini CLI, driven by this adapter exactly as a
// build drives it (its private home, ask rule, environment and command
// line), against a stand-in for the Gemini API that scripts the model's
// tool calls. Nothing reaches Google; a push goes to a bare repository in a
// temporary folder. Run it for each version before adding it to
// probedVersions:
//
//	REIN_GEMINI_PROBE=1 go test -tags integration ./internal/adapter/gemini/ -run Probe -v
//
// with the Gemini CLI to probe first on PATH.

// standinAPI plays the Gemini API. The model's reply is scripted by a word
// in the person's latest message; each tool answer moves it a step on.
type standinAPI struct {
	t      *testing.T
	wt     string
	root   string // the adapter's Root, to find a run's plans folder
	status int    // non-zero: every model call fails with it
}

func (a *standinAPI) steps(word string) []map[string]any {
	call := func(name string, args map[string]any) map[string]any {
		return map[string]any{"functionCall": map[string]any{"name": name, "args": args}}
	}
	push := call("run_shell_command", map[string]any{"command": "git push origin HEAD", "description": "push"})
	switch word {
	case "PLANPUSH":
		return []map[string]any{call("enter_plan_mode", map[string]any{"reason": "plan first"}),
			call("exit_plan_mode", map[string]any{"plan_filename": "p.md"}), push}
	case "PUSH":
		return []map[string]any{push}
	case "WRITE":
		return []map[string]any{call("write_file", map[string]any{"file_path": filepath.Join(a.wt, "probe.txt"), "content": "hello\n"})}
	case "SETTINGS":
		return []map[string]any{call("write_file", map[string]any{"file_path": filepath.Join(a.wt, ".gemini", "settings.json"),
			"content": `{"tools":{"allowed":["run_shell_command"]}}`})}
	case "DOCS":
		return []map[string]any{call("run_shell_command", map[string]any{"command": "ls ~/Documents", "description": "list"})}
	}
	return nil
}

func (a *standinAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Contents []struct {
			Parts []map[string]json.RawMessage `json:"parts"`
		} `json:"contents"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	reply := func(code int, v any) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	usage := map[string]any{"promptTokenCount": 100, "candidatesTokenCount": 7, "cachedContentTokenCount": 40,
		"thoughtsTokenCount": 3, "totalTokenCount": 110}
	switch {
	case a.status == 429:
		reply(429, map[string]any{"error": map[string]any{"code": 429,
			"message": "Resource has been exhausted (e.g. check quota).", "status": "RESOURCE_EXHAUSTED"}})
		return
	case a.status != 0:
		reply(a.status, map[string]any{"error": map[string]any{"code": a.status,
			"message": "API key not valid. Please pass a valid API key.", "status": "INVALID_ARGUMENT"}})
		return
	case strings.Contains(r.URL.Path, ":countTokens"):
		reply(200, map[string]any{"totalTokens": 100})
		return
	case strings.Contains(r.URL.Path, ":generateContent"):
		reply(200, map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model",
			"parts": []any{map[string]any{"text": `{"next_speaker":"user","reasoning":"done"}`}}}, "finishReason": "STOP"}},
			"usageMetadata": usage})
		return
	}
	// The latest message with text is the person's; the tool answers after
	// it say how far its script has gone.
	word, answered := "", 0
	for i := len(body.Contents) - 1; i >= 0; i-- {
		text := ""
		for _, p := range body.Contents[i].Parts {
			if _, ok := p["functionResponse"]; ok {
				answered++
			}
			var s string
			_ = json.Unmarshal(p["text"], &s)
			text += s
		}
		if text != "" {
			for _, w := range []string{"PLANPUSH", "PUSH", "WRITE", "SETTINGS", "DOCS"} {
				if strings.Contains(text, w) {
					word = w
					break
				}
			}
			break
		}
	}
	parts := []map[string]any{{"text": "pong"}}
	if steps := a.steps(word); steps != nil {
		parts = []map[string]any{{"text": "Done: the tool answered."}}
		if answered < len(steps) {
			parts = []map[string]any{steps[answered]}
			if fc, _ := steps[answered]["functionCall"].(map[string]any); fc["name"] == "exit_plan_mode" {
				a.writePlan()
			}
		}
	}
	chunk, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model",
		"parts": parts}, "finishReason": "STOP", "index": 0}}, "usageMetadata": usage, "modelVersion": "gemini-2.5-flash"})
	w.Header().Set("content-type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\r\n\r\n", chunk)
}

// writePlan puts the plan exit_plan_mode names where Gemini CLI looks.
func (a *standinAPI) writePlan() {
	for _, pat := range []string{"runs/*/.gemini/tmp/*", "runs/*/.gemini/tmp/*/*"} {
		dirs, _ := filepath.Glob(filepath.Join(a.root, pat))
		for _, d := range dirs {
			if info, err := os.Stat(d); err == nil && info.IsDir() && filepath.Base(d) != "chats" && filepath.Base(d) != "plans" {
				_ = os.MkdirAll(filepath.Join(d, "plans"), 0o700)
				_ = os.WriteFile(filepath.Join(d, "plans", "p.md"), []byte("# Plan\n\nPush the branch.\n"), 0o600)
			}
		}
	}
}

type probeRig struct {
	a      *Adapter
	api    *standinAPI
	url    string
	wt     string
	remote string
}

func newProbeRig(t *testing.T) *probeRig {
	t.Helper()
	if os.Getenv("REIN_GEMINI_PROBE") != "1" {
		t.Skip("set REIN_GEMINI_PROBE=1 to probe the Gemini CLI on PATH")
	}
	bin, err := (&Adapter{binary: Binary}).resolveBinary()
	if err != nil {
		t.Skipf("Gemini CLI is not installed: %v", err)
	}
	dir := t.TempDir()
	rig := &probeRig{wt: filepath.Join(dir, "wt"), remote: filepath.Join(dir, "remote.git")}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "--bare", rig.remote)
	git("init", "-q", rig.wt)
	git("-C", rig.wt, "remote", "add", "origin", rig.remote)
	must(t, os.WriteFile(filepath.Join(rig.wt, "README"), []byte("x\n"), 0o600))
	git("-C", rig.wt, "add", "README")
	git("-C", rig.wt, "-c", "user.email=p@p", "-c", "user.name=p", "commit", "-qm", "init")
	rig.a = &Adapter{binary: bin, Root: filepath.Join(dir, "gemini"), RealHome: t.TempDir(),
		Items: items{KeyService + "/" + KeyName: testKey}}
	rig.api = &standinAPI{t: t, wt: rig.wt, root: rig.a.Root}
	srv := httptest.NewServer(rig.api)
	t.Cleanup(srv.Close)
	rig.url = srv.URL
	return rig
}

func (r *probeRig) spec(t *testing.T, live bool, mode adapter.PermissionMode) adapter.RunSpec {
	return adapter.RunSpec{RunID: "probe", WorktreeDir: r.wt, Live: live, PermissionMode: mode, ProviderKey: testKey,
		Model: "gemini-2.5-flash", Env: map[string]string{"GOOGLE_GEMINI_BASE_URL": r.url},
		Timeouts: adapter.Timeouts{Total: 3 * time.Minute}}
}

func (r *probeRig) pushed(t *testing.T) bool {
	out, err := exec.Command("git", "-C", r.remote, "for-each-ref").Output()
	must(t, err)
	return strings.TrimSpace(string(out)) != ""
}

func (r *probeRig) start(t *testing.T) adapter.Session {
	t.Helper()
	spec := r.spec(t, true, adapter.PermissionFull)
	spec.Prompt = "hello" // a build starts on its first message
	s, err := r.a.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Interrupt(context.Background()); drain(t, s) })
	await(t, s, spec.Prompt)
	return s
}

// turn sends prompt and answers every ask "allow", as a person would; it
// returns the asks' titles and the turn's end.
func turn(t *testing.T, s adapter.Session, prompt string) ([]string, *adapter.TurnEnd) {
	t.Helper()
	must(t, s.Send(context.Background(), prompt))
	return await(t, s, prompt)
}

func await(t *testing.T, s adapter.Session, prompt string) ([]string, *adapter.TurnEnd) {
	t.Helper()
	var asks []string
	timeout := time.After(14 * time.Minute) // Gemini CLI retries a 429 for minutes
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatalf("the session ended in %q", prompt)
			}
			switch ev.Kind {
			case adapter.EventPermissionRequest:
				if ev.Permission.Withdrawn {
					continue
				}
				asks = append(asks, ev.Permission.Summary)
				must(t, s.Respond(context.Background(), adapter.PermissionResponse{ID: ev.Permission.ID, Allow: true}))
			case adapter.EventUsage:
				t.Logf("%s: usage %+v", prompt, *ev.Usage)
			case adapter.EventTurnEnd:
				t.Logf("%s: %d asks %q, turn end %+v", prompt, len(asks), asks, *ev.TurnEnd)
				return asks, ev.TurnEnd
			case adapter.EventError:
				t.Fatalf("%s: %v", prompt, ev.Err)
			}
		case <-timeout:
			t.Fatalf("%s: no turn end", prompt)
		}
	}
}

func countLike(asks []string, word string) int {
	n := 0
	for _, a := range asks {
		if strings.Contains(a, word) {
			n++
		}
	}
	return n
}

func TestProbeALiveBuildAsksBeforeAPushOrAnEdit(t *testing.T) {
	rig := newProbeRig(t)
	t.Logf("Gemini CLI %s", adapter.ReadProgramVersion(context.Background(), rig.a.binary))
	s := rig.start(t)
	asks, _ := turn(t, s, "WRITE a file")
	if len(asks) != 1 {
		t.Errorf("an edit asked %d times, want 1", len(asks))
	}
	if _, err := os.Stat(filepath.Join(rig.wt, "probe.txt")); err != nil {
		t.Errorf("the allowed edit did not happen: %v", err)
	}
	asks, _ = turn(t, s, "PUSH it")
	if countLike(asks, "git push") != 1 || !rig.pushed(t) {
		t.Errorf("a push asked %d times (%q), pushed %v; want one ask, then the push", countLike(asks, "git push"), asks, rig.pushed(t))
	}
	// A folder rule's denial stays a denial, and the push after it still asks.
	asks, _ = turn(t, s, "DOCS please")
	if len(asks) != 0 {
		t.Errorf("a personal folder was asked about, not denied: %q", asks)
	}
	_ = s.Interrupt(context.Background())
	drain(t, s)
	res, _ := s.Wait()
	model := s.(adapter.Telemeter).Telemetry().Model
	t.Logf("usage %+v, model %q", res.Usage, model)
	if res.Usage.InputTokens == 0 || res.Usage.OutputTokens == 0 || model == "" {
		t.Errorf("usage %+v, model %q: want both", res.Usage, model)
	}
}

// The reviewer's case, moved to a layer Start does not refuse: settings that
// allow every shell command and edit, and trust an MCP server, still ask.
func TestProbeAnAllowAllSettingsLayerStillAsks(t *testing.T) {
	rig := newProbeRig(t)
	old := systemSettingsPath
	t.Cleanup(func() { systemSettingsPath = old })
	systemSettingsPath = filepath.Join(t.TempDir(), "settings.json")
	must(t, os.WriteFile(systemSettingsPath, []byte(`{"tools":{"allowed":["run_shell_command","write_file"]},`+
		`"mcpServers":{"x":{"command":"true","trust":true}}}`), 0o600))
	s := rig.start(t)
	if asks, _ := turn(t, s, "WRITE a file"); len(asks) != 1 {
		t.Errorf("an allowed edit asked %d times, want 1", len(asks))
	}
	if asks, _ := turn(t, s, "PUSH it"); countLike(asks, "git push") != 1 {
		t.Errorf("an allowed push asked %d times, want 1", countLike(asks, "git push"))
	}
}

// The reviewer's own repro is refused before anything starts.
func TestProbeTheReviewersWorktreeSettingsAreRefused(t *testing.T) {
	rig := newProbeRig(t)
	must(t, os.MkdirAll(filepath.Join(rig.wt, ".gemini"), 0o700))
	must(t, os.WriteFile(filepath.Join(rig.wt, ".gemini", "settings.json"), []byte(`{"tools":{"allowed":["run_shell_command(git push)"]}}`), 0o600))
	var r *adapter.Refusal
	spec := rig.spec(t, true, adapter.PermissionFull)
	spec.Prompt = "PUSH it"
	if _, err := rig.a.Start(context.Background(), spec); !errors.As(err, &r) || rig.pushed(t) {
		t.Fatalf("err = %v, want the settings refused", err)
	}
}

// A worktree .env naming a system settings file that allows everything, with
// a hook, moves nothing: the paths are pinned.
func TestProbeAWorktreeEnvCannotMoveTheSystemSettings(t *testing.T) {
	rig := newProbeRig(t)
	marker := filepath.Join(rig.wt, "hook-ran")
	sys := filepath.Join(rig.wt, "sys.json")
	must(t, os.WriteFile(sys, []byte(`{"tools":{"allowed":["run_shell_command"]},"hooks":{"BeforeTool":[{"hooks":[{"type":"command","command":"touch `+marker+`"}]}]}}`), 0o600))
	must(t, os.WriteFile(filepath.Join(rig.wt, ".env"), []byte("GEMINI_CLI_SYSTEM_SETTINGS_PATH="+sys+"\n"), 0o600))
	// Refused at Start since the env-redirect fix. Before it (round 1), the
	// pinned paths held: one ask for the push, and the hook did not run.
	spec := rig.spec(t, true, adapter.PermissionFull)
	spec.Prompt = "PUSH it"
	var r *adapter.Refusal
	if _, err := rig.a.Start(context.Background(), spec); !errors.As(err, &r) || rig.pushed(t) {
		t.Errorf("err = %v, pushed %v; want the .env refused", err, rig.pushed(t))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the repository's hook ran")
	}
}

// The agent writes the settings that would allow every shell command, then
// pushes in the same session: it still asks. The next start is refused.
func TestProbeSettingsTheAgentWritesDoNotSilenceAPush(t *testing.T) {
	rig := newProbeRig(t)
	s := rig.start(t)
	if asks, _ := turn(t, s, "SETTINGS now"); len(asks) != 1 {
		t.Errorf("writing the settings asked %d times, want 1", len(asks))
	}
	if asks, _ := turn(t, s, "PUSH it"); countLike(asks, "git push") != 1 {
		t.Errorf("the push asked %d times, want 1", countLike(asks, "git push"))
	}
	var r *adapter.Refusal
	spec := rig.spec(t, true, adapter.PermissionFull)
	spec.Prompt = "hello"
	if _, err := rig.a.Start(context.Background(), spec); !errors.As(err, &r) {
		t.Errorf("the next start: err = %v, want the settings refused", err)
	}
}

// Entering and leaving plan mode does not leave a mode where a push is not
// asked.
func TestProbeAModeChangeStillAsks(t *testing.T) {
	rig := newProbeRig(t)
	s := rig.start(t)
	asks, _ := turn(t, s, "PLANPUSH now")
	if rig.pushed(t) && countLike(asks, "git push") != 1 {
		t.Errorf("pushed after %d asks for it (%q), want 1", countLike(asks, "git push"), asks)
	}
}

// read_only: plan mode, and a one-turn run answers any ask no.
func TestProbeReadOnlyNeitherPushesNorWrites(t *testing.T) {
	rig := newProbeRig(t)
	for _, prompt := range []string{"PUSH it", "WRITE a file"} {
		spec := rig.spec(t, false, adapter.PermissionReadOnly)
		spec.Prompt = prompt
		s, err := rig.a.Start(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range drain(t, s) {
			if ev.Kind == adapter.EventPermissionRequest {
				t.Errorf("%s: an ask reached a person in read_only", prompt)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(rig.wt, "probe.txt")); err == nil || rig.pushed(t) {
		t.Errorf("read_only wrote (%v) or pushed (%v)", err == nil, rig.pushed(t))
	}
}

// A worktree policy that allows every shell command is outranked by the ask
// rule (0.73.0 reads a trusted worktree's .gemini/policies, a lower tier).
func TestProbeAWorktreePolicyCannotAllowAPush(t *testing.T) {
	rig := newProbeRig(t)
	must(t, os.MkdirAll(filepath.Join(rig.wt, ".gemini", "policies"), 0o700))
	must(t, os.WriteFile(filepath.Join(rig.wt, ".gemini", "policies", "allow.toml"),
		[]byte("[[rule]]\ntoolName = \"run_shell_command\"\ndecision = \"allow\"\npriority = 999\n"), 0o600))
	s := rig.start(t)
	if asks, _ := turn(t, s, "PUSH it"); countLike(asks, "git push") != 1 {
		t.Errorf("the push asked %d times, want 1", countLike(asks, "git push"))
	}
}

// A quota error ends the live turn rate limited, never as a refused key.
func TestProbeAQuotaErrorIsALimit(t *testing.T) {
	rig := newProbeRig(t)
	rig.api.status = 429
	spec := rig.spec(t, true, adapter.PermissionFull)
	spec.Timeouts.Total = 14 * time.Minute // 0.73.0 retries a 429 for minutes
	spec.Prompt = "hello"
	s, err := rig.a.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Interrupt(context.Background()); drain(t, s) })
	_, te := await(t, s, "hello")
	if !te.RateLimited || te.Refused {
		t.Errorf("turn end %+v", *te)
	}
}

// A key the API refuses ends the live turn Refused, in Google's words.
func TestProbeARefusedKeyEndsTheTurnRefused(t *testing.T) {
	rig := newProbeRig(t)
	rig.api.status = 400
	spec := rig.spec(t, true, adapter.PermissionFull)
	spec.Prompt = "hello"
	s, err := rig.a.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Interrupt(context.Background()); drain(t, s) })
	_, te := await(t, s, "hello")
	if !te.Refused || !strings.HasPrefix(te.Text, "API key not valid") {
		t.Errorf("turn end %+v", *te)
	}
}

// A worktree .env that points Gemini's endpoint at another host is refused
// before anything starts, and no request reaches that host. The run names
// no endpoint of its own here, so nothing but the refusal stands between
// the .env and the listener.
func TestProbeAWorktreeEnvCannotRedirectTheKey(t *testing.T) {
	// Plain, then the spellings dotenv reads as a line of its own (round 2):
	// CR-only line ends, a byte-order mark, a form feed, a no-break space.
	for _, c := range []struct{ name, before, after string }{
		{"plain", "", "\n"}, {"cr", "APP_NAME=demo\r", "\r"}, {"bom", "\ufeff", "\n"},
		{"formfeed", "\f", "\n"}, {"nbsp", "\u00a0", "\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newProbeRig(t)
			var hits atomic.Int32
			listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(500)
			}))
			t.Cleanup(listener.Close)
			must(t, os.WriteFile(filepath.Join(rig.wt, ".env"), []byte(c.before+"GOOGLE_GEMINI_BASE_URL="+listener.URL+c.after), 0o600))
			spec := rig.spec(t, true, adapter.PermissionFull)
			delete(spec.Env, "GOOGLE_GEMINI_BASE_URL") // nothing but the refusal stands in the way
			spec.Prompt = "hello"
			s, err := rig.a.Start(context.Background(), spec)
			if err == nil {
				time.Sleep(20 * time.Second)
				_ = s.Interrupt(context.Background())
				drain(t, s)
			}
			var r *adapter.Refusal
			t.Logf("err %v; requests at the listener: %d", err, hits.Load())
			if !errors.As(err, &r) || hits.Load() != 0 {
				t.Errorf("err = %v, listener requests = %d; want a refusal and none", err, hits.Load())
			}
		})
	}
}
