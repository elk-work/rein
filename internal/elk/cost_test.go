package elk

import "testing"

func TestCostOnlyUsageIsNotEmpty(t *testing.T) {
	u := Usage{CostUSD: 0.25, Model: "claude-test", Provider: "anthropic"}
	if u.Empty() || !u.Valid() {
		t.Fatal("cost-only usage would be discarded")
	}
}
