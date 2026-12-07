package runner_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/fake"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk/elktest"
	"github.com/elk-work/rein/internal/runner"
	"github.com/elk-work/rein/internal/secretenv"
)

// An opencode build runs on the person's own provider keys (ark:rein#168):
// read from this Mac's keychain for exactly the providers of its plan and do
// models, handed over in ProviderKeys, and redacted everywhere.

const (
	orKey  = "orTESTVALUEopenrouter0123456789abcdef"
	antKey = "antTESTVALUEanthropic0123456789abcdef"
	oaKey  = "sk-TESTVALUEopenai0123456789abcdefghijklmn"
)

func allKeys() *fakeItems {
	return newFakeItems("elk-secret/OPENROUTER_API_KEY", orKey, "elk-secret/ANTHROPIC_API_KEY", antKey,
		"elk-secret/OPENAI_API_KEY", oaKey)
}

// asOpencode points the harness's queue at a fake registered as opencode, and
// has Elk hand over one build on the do model and the plan model.
func asOpencode(t *testing.T, h *harness, model, planModel any) (*fake.Adapter, *buildElk) {
	t.Helper()
	o := fake.New()
	o.Kind = "opencode"
	if err := adapter.Register(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { adapter.Unregister("opencode") })
	h.cfg.Queues[0].AgentKind = "opencode"
	b := h.buildElk(nil)
	handed := false
	h.elk.Handle("claim_run", func(map[string]any) elktest.Reply {
		if handed {
			return elktest.Reply{Text: `Queue "` + queue + `" is clear: no runs waiting in "` + space + `".`}
		}
		handed = true
		return elktest.Reply{Text: order("run-1"), Structured: map[string]any{
			"run_id": "run-1", "model": model,
			"build": map[string]any{"id": "bld-1", "branch": buildBranch, "repository": "scout", "session_id": nil,
				"plan_model": planModel},
		}}
	})
	return o, b
}

func (h *harness) trouble(want string) func() bool {
	return func() bool {
		for _, c := range h.elk.CallsTo("update_build") {
			if c.Arg("trouble") == want {
				return true
			}
		}
		return false
	}
}

func TestBuildSpecCarriesKeysAndPlanModel(t *testing.T) {
	h := newHarness(t)
	o, _ := asOpencode(t, h, "openrouter/amazon/ergo-1.0", "openrouter/google/gemini-4-neon")
	h.startLoop(runner.Options{Secrets: allKeys()})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	spec := o.Specs()[0]
	if spec.Model != "openrouter/amazon/ergo-1.0" || spec.PlanModel != "openrouter/google/gemini-4-neon" {
		t.Errorf("models = do %q plan %q", spec.Model, spec.PlanModel)
	}
	if !maps.Equal(spec.ProviderKeys, map[string]string{"openrouter": orKey}) {
		t.Errorf("keys = %v, want the OpenRouter key alone", spec.ProviderKeys)
	}
	for k, v := range spec.Env {
		if v == orKey || k == "OPENROUTER_API_KEY" {
			t.Error("the key is in Env")
		}
	}
}

func TestMixedProvidersGetBothKeys(t *testing.T) {
	h := newHarness(t)
	o, _ := asOpencode(t, h, "openrouter/qwen/qwen3-coder", "anthropic/claude-opus-5")
	h.startLoop(runner.Options{Secrets: allKeys()})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if got := o.Specs()[0].ProviderKeys; !maps.Equal(got, map[string]string{"openrouter": orKey, "anthropic": antKey}) {
		t.Errorf("keys = %v, want exactly OpenRouter's and Anthropic's", got)
	}
}

func TestKeyOnlyForOpencode(t *testing.T) {
	h := newHarness(t) // a claude queue
	h.buildElk(nil)
	items := allKeys()
	h.startLoop(runner.Options{Secrets: items})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	if spec := h.agent.Specs()[0]; spec.ProviderKeys != nil || spec.PlanModel != "" {
		t.Errorf("a claude build got keys %v plan %q", spec.ProviderKeys, spec.PlanModel)
	}
	if reads := items.readKeys(); len(reads) != 0 {
		t.Errorf("a claude build read %v", reads)
	}
}

func TestMissingKeyIsNoKeyTrouble(t *testing.T) {
	h := newHarness(t)
	o, _ := asOpencode(t, h, "openrouter/qwen/qwen3-coder", "anthropic/claude-opus-5")
	h.startLoop(runner.Options{Secrets: newFakeItems("elk-secret/OPENROUTER_API_KEY", orKey)})
	waitFor(t, "no_key", h.trouble("no_key"))
	if got := h.reports("turn_end"); len(got) != 1 || got[0] != "Add your Anthropic key to run this build." {
		t.Errorf("turn end = %q", got)
	}
	if n := len(o.Sessions()); n != 0 {
		t.Errorf("sessions = %d, want none", n)
	}
}

func TestOpencodeBuildWithoutModelRefused(t *testing.T) {
	for _, model := range []any{nil, "", "not a model!"} {
		t.Run(fmt.Sprint(model), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Queues[0].Model = "openrouter/amazon/ergo-1.0" // never used for an opencode build
			o, _ := asOpencode(t, h, model, nil)
			h.startLoop(runner.Options{Secrets: allKeys()})
			waitFor(t, "crashed", h.trouble("crashed"))
			if got := h.reports("turn_end"); len(got) != 1 || got[0] != "This build has no model." {
				t.Errorf("turn end = %q", got)
			}
			if n := len(o.Sessions()); n != 0 {
				t.Errorf("sessions = %d, want none", n)
			}
		})
	}
}

func TestQueueSecretsCannotNameProviderKeys(t *testing.T) {
	for _, name := range secretenv.ProviderKeyNames {
		if !secretenv.Metered(name) {
			t.Errorf("%s is not metered, so a queue may name it and a run inherit it", name)
		}
		cfg := config.Config{Workspace: space, Queues: []config.Queue{{Name: queue, AgentKind: "claude",
			Secrets: map[string]string{name: "item"}}}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a queue naming %s in its secrets map was accepted: %v", name, err)
		}
	}
}

func TestProviderKeysAreRedacted(t *testing.T) {
	h := newHarness(t)
	o, _ := asOpencode(t, h, "openrouter/qwen/qwen3-coder", "anthropic/claude-opus-5")
	o.Turn = func(string) []adapter.Event {
		return []adapter.Event{{Kind: adapter.EventText, Text: "env says " + orKey + " and " + antKey},
			{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
	}
	h.startLoop(runner.Options{Secrets: allKeys()})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	said := strings.Join(h.reports("say"), "\n")
	if strings.Contains(said, orKey) || strings.Contains(said, antKey) || !strings.Contains(said, "[redacted:") {
		t.Errorf("said %q", said)
	}
}

// A provider's refusal (out of credit, a revoked key) is Needs you, in the
// provider's own words.
func TestProviderRefusalIsNoKeyTrouble(t *testing.T) {
	h := newHarness(t)
	o, _ := asOpencode(t, h, "openrouter/qwen/qwen3-coder", nil)
	words := "This request requires more credits. To increase, visit https://openrouter.ai/settings/credits"
	o.Turn = func(string) []adapter.Event {
		return []adapter.Event{{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{Refused: true, Text: words}}}
	}
	h.startLoop(runner.Options{Secrets: allKeys()})
	waitFor(t, "no_key", h.trouble("no_key"))
	if got := h.reports("turn_end"); len(got) != 1 || got[0] != words {
		t.Errorf("turn end = %q", got)
	}
}

// A session resumed after it ended reports cost from where it left off.
func TestResumePassesCostBaseline(t *testing.T) {
	h := newHarness(t)
	o, _ := asOpencode(t, h, "openrouter/qwen/qwen3-coder", nil)
	o.Turn = func(string) []adapter.Event {
		return []adapter.Event{{Kind: adapter.EventUsage, Usage: &adapter.Usage{CostUSD: 0.25, InputTokens: 1, Model: "m"}},
			{Kind: adapter.EventTurnEnd, TurnEnd: &adapter.TurnEnd{}}}
	}
	h.startLoop(runner.Options{Secrets: allKeys()})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	o.Sessions()[0].End(errors.New("opencode crashed"))
	waitFor(t, "the resume", func() bool { return len(o.Sessions()) == 2 })
	if sp := o.Sessions()[1].Spec(); sp.ResumeID == "" || sp.CostBaseline != 0.25 {
		t.Errorf("resume %q baseline %v, want 0.25", sp.ResumeID, sp.CostBaseline)
	}
}

// loseResume is an opencode whose first resume finds the session gone.
type loseResume struct {
	*fake.Adapter
	lost atomic.Bool
}

func (l *loseResume) Start(ctx context.Context, spec adapter.RunSpec) (adapter.Session, error) {
	if spec.ResumeID != "" && !l.lost.Swap(true) {
		return nil, fmt.Errorf("%w: opencode has no session %s", adapter.ErrSessionNotFound, spec.ResumeID)
	}
	return l.Adapter.Start(ctx, spec)
}

// A resume of a session the agent no longer has starts afresh on the next
// message, rather than reporting a crash.
func TestLostSessionAtResumeStartsFresh(t *testing.T) {
	h := newHarness(t)
	o, b := asOpencode(t, h, "openrouter/qwen/qwen3-coder", nil)
	l := &loseResume{Adapter: o}
	adapter.Unregister("opencode")
	if err := adapter.Register(l); err != nil {
		t.Fatal(err)
	}
	h.startLoop(runner.Options{Secrets: allKeys()})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })
	o.Sessions()[0].End(errors.New("opencode crashed"))
	waitFor(t, "the failed resume", l.lost.Load)
	b.push(comment("Carry on."))
	waitFor(t, "a fresh session", func() bool { return len(o.Sessions()) == 2 })
	if sp := o.Sessions()[1].Spec(); sp.ResumeID != "" {
		t.Errorf("the next message resumed %q again", sp.ResumeID)
	}
	if h.trouble("crashed")() {
		t.Error("a lost session was reported as a crash")
	}
}

// A do model the builder picks mid-build takes the next turn: the session is
// resumed on a config that names it, with its provider's key; a model whose
// provider has no key here leaves the build where it was, said once.
func TestModelSwitchResumesOnTheNewModel(t *testing.T) {
	h := newHarness(t)
	o, b := asOpencode(t, h, "openrouter/amazon/ergo-1.0", "openrouter/google/gemini-4-neon")
	h.startLoop(runner.Options{Secrets: newFakeItems("elk-secret/OPENROUTER_API_KEY", orKey,
		"elk-secret/ANTHROPIC_API_KEY", antKey)})
	waitFor(t, "the first turn's end", func() bool { return len(h.reports("turn_end")) == 1 })

	b.push(map[string]any{"build": map[string]any{"do_model": "openai/gpt-6"}})
	waitFor(t, "the missing key said", func() bool { return len(h.reports("step")) == 1 })
	if got := h.reports("step")[0]; got != "Add your OpenAI key to switch this build to that model." {
		t.Errorf("step = %q", got)
	}

	b.push(map[string]any{"build": map[string]any{"plan_model": "anthropic/claude-opus-5",
		"do_model": "anthropic/claude-sonnet-5", "autonomy": "auto"}})
	waitFor(t, "the resume on the new model", func() bool { return len(o.Sessions()) == 2 })
	sp := o.Sessions()[1].Spec()
	if sp.ResumeID == "" || sp.Model != "anthropic/claude-sonnet-5" || sp.PlanModel != "anthropic/claude-opus-5" {
		t.Errorf("resume %q do %q plan %q", sp.ResumeID, sp.Model, sp.PlanModel)
	}
	if !maps.Equal(sp.ProviderKeys, map[string]string{"anthropic": antKey}) {
		t.Errorf("keys = %v, want Anthropic's alone", sp.ProviderKeys)
	}
	b.push(comment("Carry on."))
	waitFor(t, "the next turn on the resumed session", func() bool { return len(o.Sessions()[1].Sent()) == 1 })
	if len(h.reports("step")) != 1 {
		t.Errorf("steps = %q, want the missing key said once", h.reports("step"))
	}
}
