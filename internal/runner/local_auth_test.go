package runner_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/fake"
	"github.com/elk-work/rein/internal/runlog"
	"github.com/elk-work/rein/internal/runner"
)

type apiFake struct{ *fake.Adapter }

func (a apiFake) PreflightHosted(context.Context) error { return nil }

type osFakeItems struct{ *fakeItems }

func (osFakeItems) Name() string { return "os" }

func TestLocalKeyQueueUsesMappedKeyAndRedactsUsageReports(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "stored", true: "missing"}[missing], func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Queues[0].Auth = "api_key"
			h.cfg.Queues[0].Secrets = map[string]string{"ANTHROPIC_API_KEY": "customer-claude"}
			h.agent.PreflightErr = errors.New("subscription login unavailable")
			adapter.Unregister(kind)
			if err := adapter.Register(apiFake{h.agent}); err != nil {
				t.Fatal(err)
			}
			items := osFakeItems{newFakeItems()}
			if !missing {
				items.items["customer-claude/rein"] = posthogValue
			}
			h.agent.Script, h.agent.Result = leakingScript(posthogValue)
			h.agent.Script = append(h.agent.Script, adapter.Event{Kind: adapter.EventUsage, Usage: &adapter.Usage{CostUSD: 0.25, Model: "claude-test"}})
			h.elk.Text("claim_run", order("run-1"))
			dir := filepath.Join(t.TempDir(), "logs")
			logs, err := runlog.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.run(runner.Options{Secrets: items, Logs: logs}); err != nil {
				t.Fatal(err)
			}
			specs := h.agent.Specs()
			if missing {
				if len(specs) != 0 {
					t.Fatal("started without mapped key")
				}
				created, _ := h.wts.counts()
				if created != 0 {
					t.Fatal("created worktree without key")
				}
				return
			}
			if len(specs) != 1 || specs[0].Auth != "api_key" || specs[0].Hosted || specs[0].Env["ANTHROPIC_API_KEY"] != posthogValue {
				t.Fatal("key queue spec not preserved")
			}
			written := everythingWritten(t, h, dir)
			if strings.Contains(written, posthogValue) {
				t.Fatal("mapped key leaked")
			}
			if !strings.Contains(written, `"cost_usd":0.25`) {
				t.Fatal("cost absent from reports")
			}
			if !strings.Contains(written, `"billing":"metered"`) {
				t.Fatal("reports do not say the run was metered")
			}
			if !strings.Contains(written, `"auth": "api_key"`) && !strings.Contains(written, `"auth":"api_key"`) {
				t.Fatal("auth absent from run metadata")
			}
		})
	}
}

func TestLocalKeyQueueRejectsFileSecrets(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	h := newHarness(t)
	h.cfg.Queues[0].Auth = "api_key"
	h.cfg.Queues[0].Secrets = map[string]string{"ANTHROPIC_API_KEY": "customer-claude"}
	adapter.Unregister(kind)
	if err := adapter.Register(apiFake{h.agent}); err != nil {
		t.Fatal(err)
	}
	h.elk.Text("claim_run", order("run-1"))
	if err := h.run(runner.Options{Secrets: newFakeItems("customer-claude/rein", posthogValue)}); err != nil {
		t.Fatal(err)
	}
	if len(h.agent.Specs()) != 0 {
		t.Fatal("accepted non-OS secret backend")
	}
}
