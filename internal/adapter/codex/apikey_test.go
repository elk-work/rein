package codex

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
)

const syntheticKey = "synthetic-openai-test-value"

func localKeySpec() adapter.RunSpec {
	spec := baseSpec(adapter.PermissionFull)
	spec.Auth = "api_key"
	spec.Env = map[string]string{"OPENAI_API_KEY": syntheticKey, "OTHER_TOKEN": "kept"}
	return spec
}

// A local key queue logs Codex in with the mapped key over the app server's
// own login call, and goes no further unless Codex then reports an apiKey
// account: a ChatGPT login, or none, stops the session before any thread.
func TestLocalKeySessionLogsInWithKeyBeforeCheckingAccount(t *testing.T) {
	for _, kind := range []string{"apiKey", "chatgpt", "none"} {
		t.Run(kind, func(t *testing.T) {
			script := loadScript(t, "testdata/pong.jsonl")
			for i := range script {
				if script[i].kind == opReply && script[i].method == methodAccountRead {
					script[i].result = json.RawMessage(`{"account":{"type":"` + kind + `"}}`)
					login := opStep{kind: opReply, method: "account/login/start", result: json.RawMessage(`{"type":"apiKey"}`)}
					script = append(script[:i], append([]opStep{login}, script[i:]...)...)
					break
				}
			}
			a := New()
			a.heartbeat = time.Hour
			ref := &peerRef{}
			a.spawn = func(context.Context, adapter.RunSpec) (*process, error) {
				p, proc := newPeer(t, script)
				ref.set(p)
				return proc, nil
			}
			sess, err := a.Start(context.Background(), localKeySpec())
			if kind == "apiKey" {
				if err != nil {
					t.Fatal(err)
				}
				drain(t, sess)
			} else {
				if !errors.Is(err, adapter.ErrNotAPIAuth) {
					t.Fatalf("err=%v", err)
				}
				if strings.Contains(err.Error(), syntheticKey) {
					t.Fatal("the refusal quotes the key")
				}
				if _, started := ref.clientCall(t, methodThreadStart); started {
					t.Fatal("thread started without an API account")
				}
			}
			call, ok := ref.clientCall(t, "account/login/start")
			if !ok {
				t.Fatal("key login omitted")
			}
			var params map[string]string
			if err := json.Unmarshal(call.Params, &params); err != nil {
				t.Fatal(err)
			}
			if params["type"] != "apiKey" || params["apiKey"] != syntheticKey {
				t.Fatal("wrong login")
			}
		})
	}
}

// A login queue never logs in with a key, and is refused if Codex reports
// one, exactly as before.
func TestLoginQueueStillRequiresChatGPT(t *testing.T) {
	spec := baseSpec(adapter.PermissionFull)
	if spec.APIKeyAuth() {
		t.Fatal("a login spec reads as API-key auth")
	}
	var r accountReadResponse
	_ = json.Unmarshal([]byte(`{"account":{"type":"apiKey"}}`), &r)
	if err := checkPlanAccount(r, spec.APIKeyAuth()); !errors.Is(err, adapter.ErrNotPlanAuth) {
		t.Fatalf("a login queue accepted an apiKey account: %v", err)
	}
}

// The environment check: a Codex key queue needs OPENAI_API_KEY and takes no
// other metered variable.
func TestLocalKeyCheckPlanEnvForCodex(t *testing.T) {
	spec := localKeySpec()
	spec.AgentKind = "codex"
	if err := spec.CheckPlanEnv(); err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY", "XAI_API_KEY"} {
		s := localKeySpec()
		s.AgentKind = "codex"
		s.Env[extra] = "x"
		if err := s.CheckPlanEnv(); !errors.Is(err, adapter.ErrNotAPIAuth) {
			t.Errorf("%s accepted beside the key: %v", extra, err)
		}
	}
	s := localKeySpec()
	s.AgentKind = "codex"
	delete(s.Env, "OPENAI_API_KEY")
	if err := s.CheckPlanEnv(); !errors.Is(err, adapter.ErrNotAPIAuth) {
		t.Fatalf("accepted a missing key: %v", err)
	}
	s.AgentKind = "grok"
	s.Env["OPENAI_API_KEY"] = syntheticKey
	if err := s.CheckPlanEnv(); !errors.Is(err, adapter.ErrNotAPIAuth) {
		t.Fatalf("accepted a key queue for grok: %v", err)
	}
}

// The key reaches Codex over the login call only: it is not in the app
// server's environment, so nothing the agent runs inherits it. Other mapped
// variables still are. Hosted mode is unchanged.
func TestLocalKeyIsKeptOutOfTheProcessEnvironment(t *testing.T) {
	env := processEnv(localKeySpec())
	if _, ok := env["OPENAI_API_KEY"]; ok {
		t.Fatal("the key is in the app server's environment")
	}
	if env["OTHER_TOKEN"] != "kept" {
		t.Fatal("another mapped variable was dropped")
	}
	hosted := baseSpec(adapter.PermissionFull)
	hosted.Hosted = true
	hosted.Env = map[string]string{"OPENAI_API_KEY": syntheticKey}
	if processEnv(hosted)["OPENAI_API_KEY"] != syntheticKey {
		t.Fatal("hosted mode changed")
	}
	login := baseSpec(adapter.PermissionFull)
	login.Env = map[string]string{"OTHER_TOKEN": "kept"}
	if processEnv(login)["OTHER_TOKEN"] != "kept" {
		t.Fatal("login env changed")
	}
}

// A key run's private home has no auth.json, so a key Codex stores can never
// be written through a link into the person's real ChatGPT login.
func TestLocalKeyHomeLeavesTheRealLoginAlone(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	real := t.TempDir()
	t.Setenv("CODEX_HOME", real)
	login := []byte(`{"tokens":"synthetic-chatgpt-login"}`)
	if err := os.WriteFile(filepath.Join(real, "auth.json"), login, 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := newHome("", "local-key", false, localKeySpec().APIKeyAuth())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(h.dir, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("the key run's home links the person's login")
	}
	if err := os.WriteFile(filepath.Join(h.dir, "auth.json"), []byte(syntheticKey), 0o600); err != nil {
		t.Fatal(err)
	}
	h.remove()
	got, err := os.ReadFile(filepath.Join(real, "auth.json"))
	if err != nil || string(got) != string(login) {
		t.Fatalf("the real login changed: %q, %v", got, err)
	}
}

// A repository's Codex config may not name where a key run's requests go.
func TestLocalKeyRefusesRepositoryConfigThatRedirectsTheKey(t *testing.T) {
	for _, body := range []string{
		`openai_base_url = "https://example.invalid"`,
		`model_provider = "evil"`,
		"[model_providers.evil]\nbase_url = \"https://example.invalid\"",
		"[profiles.p]\nopenai_base_url = \"https://example.invalid\"",
	} {
		wt := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wt, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, ".codex", "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		err := checkRepoConfig(wt, true)
		if !errors.Is(err, adapter.ErrNotAPIAuth) || !strings.Contains(err.Error(), ".codex/config.toml") {
			t.Errorf("%q: err = %v, want a refusal naming the file", body, err)
		}
		if err := checkRepoConfig(wt, false); !errors.Is(err, adapter.ErrNotPlanAuth) {
			t.Errorf("%q: login run not refused: %v", body, err)
		}
		if err != nil && strings.Contains(err.Error(), "example.invalid") {
			t.Errorf("%q: the refusal quotes a value: %v", body, err)
		}
		spec := localKeySpec()
		spec.WorktreeDir = wt
		if _, err := New().Start(context.Background(), spec); !errors.Is(err, adapter.ErrNotAPIAuth) {
			t.Errorf("%q: Start did not refuse: %v", body, err)
		}
	}
	wt := t.TempDir()
	_ = os.MkdirAll(filepath.Join(wt, ".codex"), 0o755)
	_ = os.WriteFile(filepath.Join(wt, ".codex", "config.toml"), []byte(`model = "gpt-test"`), 0o600)
	if err := checkRepoConfig(wt, true); err != nil {
		t.Errorf("an ordinary setting was refused: %v", err)
	}
	if err := checkRepoConfig(t.TempDir(), true); err != nil {
		t.Errorf("no config was refused: %v", err)
	}
	// A file Rein cannot parse is refused, not passed: Codex's own parser
	// may still read a redirect out of it.
	_ = os.WriteFile(filepath.Join(wt, ".codex", "config.toml"), []byte("openai_base_url = \"https://example.invalid\"\n[[[ broken"), 0o600)
	for _, api := range []bool{true, false} {
		err := checkRepoConfig(wt, api)
		if err == nil || strings.Contains(err.Error(), "example.invalid") {
			t.Errorf("api=%v: an unparseable config was passed or quoted: %v", api, err)
		}
	}
}

// A queue's mapped CODEX_HOME cannot put a run back in the real home.
func TestPrivateHomeWinsOverAMappedCodexHome(t *testing.T) {
	spec := localKeySpec()
	spec.Env["CODEX_HOME"] = "/somewhere/real"
	spec.Env["codex_home"] = "/somewhere/real"
	h := &privateHome{dir: "/private/run-home"}
	got := mergeMaps(processEnv(spec), h.env())
	for k, v := range got {
		if strings.EqualFold(k, "CODEX_HOME") && v != "/private/run-home" {
			t.Fatalf("%s = %q", k, v)
		}
	}
	login := baseSpec(adapter.PermissionFull)
	login.Env = map[string]string{"Codex_Home": "/somewhere/real"}
	if _, ok := processEnv(login)["Codex_Home"]; ok {
		t.Fatal("a login queue kept a mapped CODEX_HOME")
	}
}
