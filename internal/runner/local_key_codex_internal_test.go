package runner

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk"
)

// Elk is told how each run was paid for (ark:rein#202): metered on an API
// key, subscription on a plan login Rein checks, and nothing for an agent
// whose billing Rein cannot see.
func TestUsageSaysHowTheRunWasBilled(t *testing.T) {
	for _, tc := range []struct {
		kind, auth string
		hosted     bool
		want       string
	}{
		{"claude", "", false, elk.BillingSubscription},
		{"claude", "login", false, elk.BillingSubscription},
		{"claude", "api_key", false, elk.BillingMetered},
		{"codex", "", false, elk.BillingSubscription},
		{"codex", "api_key", false, elk.BillingMetered},
		{"grok", "", false, elk.BillingSubscription},
		{"gemini", "", false, ""},
		{"opencode", "", false, elk.BillingMetered},
		{"claude", "", true, elk.BillingMetered},
		{"codex", "", true, elk.BillingMetered},
	} {
		qr := &queueRunner{q: config.Queue{AgentKind: tc.kind, Auth: tc.auth}, r: &Runner{opts: Options{Hosted: tc.hosted}}}
		if got := qr.billing(); got != tc.want {
			t.Errorf("%s auth=%q hosted=%v: billing %q, want %q", tc.kind, tc.auth, tc.hosted, got, tc.want)
		}
	}
	// An opencode model names its provider, which beats a guess from its id.
	oc := &queueRunner{q: config.Queue{AgentKind: "opencode"}}
	if got := oc.provider("openrouter/google/gemini-4-neon"); got != "openrouter" {
		t.Errorf("opencode provider %q, want openrouter", got)
	}
	var u elk.Usage
	u.Add(elk.Usage{InputTokens: 1, Billing: elk.BillingMetered})
	u.Add(elk.Usage{InputTokens: 1})
	if u.Billing != elk.BillingMetered {
		t.Fatalf("billing lost in accumulation: %+v", u)
	}
	b, _ := json.Marshal(elk.Usage{Model: "m", Provider: "p"})
	if json.Valid(b) && string(b) != "" && containsKey(b, "billing") {
		t.Fatal("an unknown billing is sent instead of left out")
	}
}

func containsKey(b []byte, key string) bool {
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	_, ok := m[key]
	return ok
}

// A revision saves the review checkpoint each time Elk accepts usage that
// carried cost, so a hard kill partway through restores the map Elk has: it
// neither counts again what Elk received nor drops what it did not
// (ark:rein#202). The checkpoint keeps the verdict, so the restart still
// reruns the revision.
func TestRevisionCostIsCheckpointedAsItGrows(t *testing.T) {
	dir := t.TempDir()
	qr := &queueRunner{q: config.Queue{Auth: "api_key"}, sessionCosts: map[string]float64{"s1": 0.25}, r: &Runner{opts: Options{StateDir: dir}}}
	c := reviewCont{round: 1, wo: &elk.WorkOrder{RunID: "run-cost"}, sessionID: "s1"}
	qr.onCost = qr.saveCostsFor(c, "please fix the tests")
	pending := &elk.Usage{}
	qr.addSessionCost("s1", 0.5)
	pending.Add(elk.Usage{CostUSD: 0.5})
	if _, err := os.Stat(reviewFile(dir, "run-cost")); !os.IsNotExist(err) {
		t.Fatal("checkpoint saved ahead of what Elk received")
	}
	qr.usageSent(pending)
	if !pending.Empty() {
		t.Fatal("pending not emptied")
	}

	b, err := os.ReadFile(reviewFile(dir, "run-cost"))
	if err != nil {
		t.Fatal(err)
	}
	var saved pendingReview
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.SessionCosts["s1"] != 0.75 {
		t.Fatalf("checkpoint cost = %v, want 0.75", saved.SessionCosts["s1"])
	}
	if saved.Verdict != "please fix the tests" || saved.Round != 1 {
		t.Fatalf("checkpoint would not rerun the revision: verdict %q round %d", saved.Verdict, saved.Round)
	}
}

// The app cannot give a Codex key queue a variable that steers where Codex
// sends its requests, any more than a Claude one.
func TestApplyElkSettingsKeepsAuthSteeringOffCodexKeyQueues(t *testing.T) {
	cfg := settingsCfg(config.Queue{Name: "mac-codex", AgentKind: "codex", Auth: "api_key", Secrets: map[string]string{"OPENAI_API_KEY": "my-openai/rein"}})
	next, _, err := ApplyElkSettings(cfg, "Elk Scout", "mac-codex",
		elk.WorkerSettings{Secrets: []string{"OPENAI_BASE_URL", "codex_home", "POSTHOG_API_KEY"}})
	if err != nil {
		t.Fatal(err)
	}
	q, _ := next.QueueIn("Elk Scout", "mac-codex")
	if _, ok := q.Secrets["OPENAI_BASE_URL"]; ok {
		t.Error("the app gave a Codex key queue OPENAI_BASE_URL")
	}
	if _, ok := q.Secrets["codex_home"]; ok {
		t.Error("the app gave a Codex key queue a CODEX_ variable")
	}
	if q.Secrets["POSTHOG_API_KEY"] == "" || q.Secrets["OPENAI_API_KEY"] != "my-openai/rein" {
		t.Errorf("secrets = %v", q.Secrets)
	}
}
