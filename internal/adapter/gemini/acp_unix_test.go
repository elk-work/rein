//go:build !windows

package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/askpolicy"
)

// These replay testdata/acp-*.jsonl, recorded from Gemini CLI 0.30.0 over ACP
// (docs/adapter-gemini.md), through the real Start: its command line, its
// private home, and the stand-in playing the recording back.

func next(t *testing.T, s adapter.Session, kind adapter.EventKind) adapter.Event {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatalf("the session ended waiting for %s", kind)
			}
			if ev.Kind == kind {
				return ev
			}
			if ev.Kind == adapter.EventError {
				t.Fatalf("waiting for %s: %v", kind, ev.Err)
			}
		case <-timeout:
			t.Fatalf("no %s", kind)
		}
	}
}

func liveStart(t *testing.T, fixture string) (adapter.Session, string) {
	t.Helper()
	bin, rec := fakeGemini(t, fixture)
	spec := baseSpec(t)
	spec.Live = true // with PermissionFull: a live build still asks
	s, err := testAdapter(t, bin).Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Interrupt(context.Background()); drain(t, s) })
	return s, rec
}

func recorded(t *testing.T, rec, name string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(rec, name))
	return string(b)
}

// A live build's edit reaches the person as an ask, is answered once only,
// and the session carries on into a second turn.
func TestLiveBuildAsksForAnEditThenTakesASecondTurn(t *testing.T) {
	s, rec := liveStart(t, "acp-edit-ask.jsonl")
	if argv := recorded(t, rec, "argv"); !strings.Contains(argv, "--approval-mode\ndefault\n") {
		t.Fatalf("a live build must run in default mode, argv:\n%s", argv)
	}
	ask := next(t, s, adapter.EventPermissionRequest)
	if ask.Permission.Summary != "Writing to probe.txt" || ask.Permission.Kind != askpolicy.Unknown {
		t.Errorf("ask = %+v", ask.Permission)
	}
	if err := s.Respond(context.Background(), adapter.PermissionResponse{ID: ask.Permission.ID, Allow: true}); err != nil {
		t.Fatal(err)
	}
	if te := next(t, s, adapter.EventTurnEnd); te.Text != "Done: the tool answered." {
		t.Errorf("first turn ended %q", te.Text)
	}
	if err := s.Send(context.Background(), "and now say pong"); err != nil {
		t.Fatal(err)
	}
	if te := next(t, s, adapter.EventTurnEnd); te.Text != "pong" {
		t.Errorf("second turn ended %q", te.Text)
	}
	stdin := recorded(t, rec, "stdin")
	if !strings.Contains(stdin, `"optionId":"proceed_once"`) || strings.Contains(stdin, "proceed_always") {
		t.Errorf("the answer was not once only:\n%s", stdin)
	}
}

// `git push` asks the person; a denial answers Gemini's reject option.
func TestAPushAsksThePerson(t *testing.T) {
	s, rec := liveStart(t, "acp-shell-ask.jsonl")
	ask := next(t, s, adapter.EventPermissionRequest)
	if !strings.HasPrefix(ask.Permission.Summary, "git push origin HEAD") {
		t.Errorf("ask = %+v", ask.Permission)
	}
	if err := s.Respond(context.Background(), adapter.PermissionResponse{ID: ask.Permission.ID}); err != nil {
		t.Fatal(err)
	}
	next(t, s, adapter.EventTurnEnd)
	if stdin := recorded(t, rec, "stdin"); !strings.Contains(stdin, `"optionId":"cancel"`) {
		t.Errorf("the denial did not pick Gemini's reject option:\n%s", stdin)
	}
}

// read_only runs Gemini's plan mode, where the write is refused inside the
// agent and no ask reaches Rein.
func TestReadOnlyRunsPlanMode(t *testing.T) {
	bin, rec := fakeGemini(t, "acp-plan.jsonl")
	spec := baseSpec(t)
	spec.PermissionMode = adapter.PermissionReadOnly
	s, err := testAdapter(t, bin).Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range drain(t, s) {
		if ev.Kind == adapter.EventPermissionRequest {
			t.Errorf("an ask reached Rein in plan mode: %+v", ev)
		}
	}
	if res, err := s.Wait(); err != nil || res.Status != adapter.StatusSucceeded {
		t.Errorf("res %+v err %v", res, err)
	}
	if argv := recorded(t, rec, "argv"); !strings.Contains(argv, "--approval-mode\nplan\n") {
		t.Errorf("argv:\n%s", argv)
	}
	if set := recorded(t, rec, "settings.json"); !strings.Contains(set, `"plan": true`) {
		t.Errorf("0.30.0 refuses plan mode without experimental.plan; settings:\n%s", set)
	}
}

// A resume is not found, so a rested build starts afresh: the recording shows Gemini replaying the history
// after session/load has answered, inside the next prompt, where it would be
// read as the new turn's answer.
func TestResumeIsRefusedBecauseTheReplayOutlivesTheLoad(t *testing.T) {
	spec := baseSpec(t)
	spec.ResumeID = "c416ffc2-ab6b-4460-8445-e0354668e47b"
	if _, err := testAdapter(t, "gemini").Start(context.Background(), spec); !errors.Is(err, adapter.ErrSessionNotFound) {
		t.Fatalf("err = %v, want the session not found", err)
	}
	raw, err := os.ReadFile("testdata/acp-resume.jsonl")
	must(t, err)
	prompted, replayedAfter := false, 0
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var f struct {
			Dir   string
			Frame struct {
				Method string
				Params struct {
					Update struct{ SessionUpdate string }
				}
			}
		}
		must(t, json.Unmarshal([]byte(l), &f))
		if f.Dir == "out" && f.Frame.Method == "session/prompt" {
			prompted = true
		}
		if prompted && f.Frame.Params.Update.SessionUpdate == "user_message_chunk" {
			replayedAfter++
		}
	}
	if replayedAfter == 0 {
		t.Error("the recording no longer replays history into the next prompt; resume may be possible now")
	}
}

// A stored key the agent repeats never reaches the run.
func TestAStoredKeyIsRedactedFromEveryEvent(t *testing.T) {
	raw, err := os.ReadFile("testdata/acp-yolo.jsonl")
	must(t, err)
	fix := filepath.Join(t.TempDir(), "leak.jsonl")
	must(t, os.WriteFile(fix, []byte(strings.ReplaceAll(string(raw), "Done: the tool answered.", "key "+testKey)), 0o600))
	bin, _ := fakeGemini(t, fix)
	spec := baseSpec(t)
	spec.ProviderKey = testKey
	s, err := testAdapter(t, bin).Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range drain(t, s) {
		if b, _ := json.Marshal(ev); strings.Contains(string(b), testKey) || strings.Contains(ev.Text, testKey) {
			t.Errorf("the key reached the run: %s", b)
		}
	}
	if res, _ := s.Wait(); strings.Contains(res.Summary, testKey) || !strings.Contains(res.Summary, "key ") {
		t.Errorf("summary %q", res.Summary)
	}
}

// A repository whose Gemini settings could turn asks off is refused before
// anything starts, live or not, in plain words.
func TestARepositoryThatCouldTurnAsksOffIsRefused(t *testing.T) {
	for _, live := range []bool{true, false} {
		bin, rec := fakeGemini(t, "acp-shell-ask.jsonl")
		spec := baseSpec(t)
		spec.Live = live
		must(t, os.MkdirAll(filepath.Join(spec.WorktreeDir, ".gemini"), 0o700))
		must(t, os.WriteFile(filepath.Join(spec.WorktreeDir, ".gemini", "settings.json"),
			[]byte(`{"tools":{"allowed":["run_shell_command(git push)"]}}`), 0o600))
		_, err := testAdapter(t, bin).Start(context.Background(), spec)
		var r *adapter.Refusal
		if !errors.As(err, &r) || !strings.Contains(r.Line, "tools.allowed") {
			t.Fatalf("live %v: err = %v, want the settings refused", live, err)
		}
		if argv := recorded(t, rec, "argv"); argv != "" {
			t.Errorf("live %v: Gemini CLI was started: %s", live, argv)
		}
	}
}

// A live build runs only on a Gemini CLI whose asks were probed; any other
// version, or none, is refused in plain words. A one-turn run is not gated.
func TestALiveBuildRunsOnlyOnAProbedVersion(t *testing.T) {
	for _, v := range []string{"0.64.0", "", "0.30.0-nightly"} {
		bin, _ := fakeGeminiAt(t, "acp-edit-ask.jsonl", v)
		spec := baseSpec(t)
		spec.Live = true
		_, err := testAdapter(t, bin).Start(context.Background(), spec)
		var r *adapter.Refusal
		if !errors.As(err, &r) || !errors.Is(err, adapter.ErrNotSupported) {
			t.Fatalf("%q: err = %v, want a refusal", v, err)
		}
		if !strings.Contains(r.Line, probedVersions[len(probedVersions)-1]) || strings.Contains(r.Line, "Rein") {
			t.Errorf("%q: line %q", v, r.Line)
		}
	}
	for _, v := range probedVersions {
		s, _ := func() (adapter.Session, string) {
			bin, rec := fakeGeminiAt(t, "acp-edit-ask.jsonl", v)
			spec := baseSpec(t)
			spec.Live = true
			s, err := testAdapter(t, bin).Start(context.Background(), spec)
			if err != nil {
				t.Fatalf("%s: %v", v, err)
			}
			return s, rec
		}()
		_ = s.Interrupt(context.Background())
		drain(t, s)
	}
	bin, _ := fakeGeminiAt(t, "acp-yolo.jsonl", "0.64.0")
	s, err := testAdapter(t, bin).Start(context.Background(), baseSpec(t))
	if err != nil {
		t.Fatalf("a one-turn run was gated: %v", err)
	}
	drain(t, s)
}

// The live build's private home carries the ask rule (the stand-in copies
// the home's policies as it starts).
func TestALiveBuildStartsWithTheAskRule(t *testing.T) {
	s, rec := liveStart(t, "acp-edit-ask.jsonl")
	_ = s
	if r := askRules(t, rec); len(r) != 1 || r[0].Decision != "ask_user" {
		t.Errorf("rules = %+v", r)
	}
}

// A one-turn read_only run answers an ask "no": Gemini has no sandbox behind
// plan mode, so an allow would be an allow (fix round 1, Important 4).
func TestAOneTurnReadOnlyRunDeniesWhatItIsAsked(t *testing.T) {
	bin, rec := fakeGemini(t, "acp-edit-ask.jsonl")
	spec := baseSpec(t)
	spec.PermissionMode = adapter.PermissionReadOnly
	s, err := testAdapter(t, bin).Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range drain(t, s) {
		if ev.Kind == adapter.EventPermissionRequest {
			t.Errorf("a one-turn read_only ask reached a person: %+v", ev)
		}
	}
	stdin := recorded(t, rec, "stdin")
	if !strings.Contains(stdin, `"optionId":"cancel"`) || strings.Contains(stdin, "proceed_") {
		t.Errorf("the ask was not denied:\n%s", stdin)
	}
}

// A live turn the provider refuses ends with its words and says what kind
// of refusal it was, so the build shows it and never "Done for now" (fix
// round 1, Important 5): a refused key is Refused, a rate limit is
// RateLimited (never a missing key), anything else Failed. The session lives.
func TestALiveTurnTheProviderRefusesSaysWhy(t *testing.T) {
	raw, err := os.ReadFile("testdata/acp-badkey.jsonl")
	must(t, err)
	badkey := `{"code": 400, "message": "API key not valid. Please pass a valid API key."}`
	if !strings.Contains(string(raw), badkey) {
		t.Fatal("the recording changed")
	}
	for _, c := range []struct {
		name, err, text string
		want            adapter.TurnEnd
	}{
		{"bad key", badkey, "API key not valid", adapter.TurnEnd{Refused: true}},
		{"rate limit", `{"code": 429, "message": "Rate limit exceeded. Try again later."}`, "Rate limit", adapter.TurnEnd{RateLimited: true}},
		{"server", `{"code": 500, "message": "Internal error"}`, "Internal error", adapter.TurnEnd{Failed: true}},
		// 0.73.0 puts Google's whole error body in the message (probed).
		{"bad key, 0.73.0", `{"code": -32603, "message": "{\"error\":{\"code\":400,\"message\":\"API key not valid. Please pass a valid API key.\",\"status\":\"INVALID_ARGUMENT\"}}"}`,
			"API key not valid. Please pass a valid API key.", adapter.TurnEnd{Refused: true}},
		{"quota on a key", `{"code": 500, "message": "Quota exceeded for this API key."}`, "Quota exceeded", adapter.TurnEnd{RateLimited: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fix := filepath.Join(t.TempDir(), "err.jsonl")
			must(t, os.WriteFile(fix, []byte(strings.Replace(string(raw), badkey, c.err, 1)), 0o600))
			bin, _ := fakeGemini(t, fix)
			spec := baseSpec(t)
			spec.Live = true
			s, err := testAdapter(t, bin).Start(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Interrupt(context.Background()); drain(t, s) })
			te := next(t, s, adapter.EventTurnEnd).TurnEnd
			if !strings.Contains(te.Text, c.text) || strings.HasPrefix(te.Text, "{") {
				t.Errorf("text %q, want %q", te.Text, c.text)
			}
			if te.Refused != c.want.Refused || te.RateLimited != c.want.RateLimited || te.Failed != c.want.Failed {
				t.Errorf("turn end %+v, want %+v", *te, c.want)
			}
		})
	}
}

// Token usage and the model reach the run (fix round 1, Important 7), from
// Gemini CLI's own record of the session in the private home, read before
// the home is removed. The record is matched by session id, and 0.73.0's
// form (JSON lines rewriting a message by id) is counted once per message.
// 0.73.0's usage on the prompt result, which lacks the thinking, is not
// counted a second time.
func TestUsageAndTheModelReachTheRun(t *testing.T) {
	const sid = "06a5fc56-36cd-4603-83d5-d0f314b6d737"
	json030 := `{"sessionId":"` + sid + `","messages":[{"id":"u1","type":"user"},` +
		`{"id":"g1","type":"gemini","model":"gemini-test-pro","tokens":{"input":100,"output":7,"cached":40,"thoughts":3,"tool":0,"total":110}},` +
		`{"id":"g2","type":"gemini","model":"gemini-test-pro","tokens":{"input":20,"output":1,"cached":0,"thoughts":0,"tool":0,"total":21}}]}`
	jsonl073 := `{"sessionId":"` + sid + `","kind":"main"}
{"id":"u1","type":"user","content":[{"text":"x"}]}
{"$set":{"lastUpdated":"now"}}
{"id":"g1","type":"gemini","tokens":{"input":100,"output":7,"cached":40,"thoughts":3,"tool":0,"total":110},"model":"gemini-test-pro"}
{"id":"g1","type":"gemini","tokens":{"input":100,"output":7,"cached":40,"thoughts":3,"tool":0,"total":110},"model":"gemini-test-pro","toolCalls":[]}
{"id":"g2","type":"gemini","tokens":{"input":20,"output":1,"cached":0,"thoughts":0,"tool":0,"total":21},"model":"gemini-test-pro"}
`
	other := `{"sessionId":"someone-else","messages":[{"id":"x1","type":"gemini","model":"other","tokens":{"input":9999,"output":9999,"cached":0,"total":19998}}]}`
	want := adapter.Usage{InputTokens: 80, OutputTokens: 8, CacheReadTokens: 40, ReasoningTokens: 3, Model: "gemini-test-pro"}

	raw, err := os.ReadFile("testdata/acp-yolo.jsonl")
	must(t, err)
	result := `{"stopReason": "end_turn"}`
	withUsage := strings.Replace(string(raw), result, `{"stopReason": "end_turn", "usage": {"inputTokens": 100, "outputTokens": 7, "cachedReadTokens": 40, "totalTokens": 110}, `+
		`"_meta": {"quota": {"model_usage": [{"model": "gemini-test-pro", "token_count": {}}, {"model": "auto", "token_count": {}}]}}}`, 1)
	// A one-turn run, so one result: its usage is the turn's two calls.
	for _, c := range []struct{ name, fixture, chat string }{
		{"0.30.0 record", string(raw), json030},
		{"0.73.0 record", string(raw), jsonl073},
		{"prompt result too", withUsage, jsonl073},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fix := filepath.Join(dir, "fix.jsonl")
			must(t, os.WriteFile(fix, []byte(c.fixture), 0o600))
			name := "a.json"
			if strings.HasPrefix(c.chat, `{"sessionId":"`+sid+`","kind"`) {
				name = "a.jsonl"
			}
			chat := filepath.Join(dir, name)
			must(t, os.WriteFile(chat, []byte(c.chat), 0o600))
			otherFile := filepath.Join(dir, "other.json")
			must(t, os.WriteFile(otherFile, []byte(other), 0o600))
			bin, _ := fakeGemini(t, fix)
			spec := baseSpec(t)
			spec.Env = map[string]string{"REIN_TEST_CHAT": chat, "REIN_TEST_CHAT_OTHER": otherFile}
			s, err := testAdapter(t, bin).Start(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			drain(t, s)
			res, err := s.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if res.Usage != want {
				t.Errorf("usage = %+v, want %+v", res.Usage, want)
			}
			if m := s.(adapter.Telemeter).Telemetry().Model; m != "gemini-test-pro" {
				t.Errorf("model = %q", m)
			}
		})
	}
}
