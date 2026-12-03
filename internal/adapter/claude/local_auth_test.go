package claude

import (
	"github.com/elk-work/rein/internal/adapter"
	"testing"
)

func TestLocalAPIAuthAndCost(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	spec := adapter.RunSpec{Auth: "api_key", AgentKind: "claude", Env: map[string]string{"ANTHROPIC_API_KEY": "synthetic-test-value"}}
	if err := spec.CheckPlanEnv(); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"none", "apiKeyHelper", "", "ANTHROPIC_API_KEY"} {
		if err := checkPlanInit(source, true); (err == nil) != (source == "ANTHROPIC_API_KEY") {
			t.Fatalf("source %s: %v", source, err)
		}
	}
	for _, report := range []bool{false, true} {
		d := &decoder{reportCost: report, model: "claude-test"}
		var sum adapter.Usage
		for _, cost := range []float64{0.1, 0.1, 0.25} {
			evs, _ := d.decodeResult(streamLine{TotalCostUSD: cost}, nil)
			for _, ev := range evs {
				if ev.Usage != nil {
					sum.Add(*ev.Usage)
				}
			}
		}
		want := 0.0
		if report {
			want = 0.25
		}
		if sum.CostUSD != want {
			t.Fatalf("cost %v, want %v", sum.CostUSD, want)
		}
	}
	delete(spec.Env, "ANTHROPIC_API_KEY")
	if spec.CheckPlanEnv() == nil {
		t.Fatal("accepted missing key")
	}
}
