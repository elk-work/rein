//go:build !windows

package claude

import (
	"errors"
	"fmt"
	"github.com/elk-work/rein/internal/adapter"
	"testing"
)

func TestLocalKeyStartupAndResumedCost(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	for _, tc := range []struct {
		source, version string
		pass            bool
	}{
		{"ANTHROPIC_API_KEY", "2.1.300", true},
		{"none", "2.1.300", false},
		{"ANTHROPIC_API_KEY", "2.1.276", false},
	} {
		t.Run(tc.source+tc.version, func(t *testing.T) {
			var sum float64
			for _, total := range []float64{0.25, 0.50} {
				script := fmt.Sprintf(`printf '%%s\n' '{"type":"system","subtype":"init","session_id":"key-session","model":"claude-test","apiKeySource":"%s","claude_code_version":"%s"}' '{"type":"result","subtype":"success","num_turns":1,"result":"done","total_cost_usd":%g}'`, tc.source, tc.version, total)
				spec := adapter.RunSpec{Auth: "api_key", Env: map[string]string{"ANTHROPIC_API_KEY": "synthetic-test-value"}, CostBaseline: sum}
				if sum > 0 {
					spec.ResumeID = "key-session"
				}
				sess := startStub(t, stubBinary(t, script), spec)
				for _, ev := range drain(t, sess) {
					if ev.Usage != nil {
						sum += ev.Usage.CostUSD
					}
				}
				_, err := sess.Wait()
				if tc.pass && err != nil {
					t.Fatal(err)
				}
				if !tc.pass && !errors.Is(err, adapter.ErrNotAPIAuth) {
					t.Fatalf("want API refusal: %v", err)
				}
			}
			if tc.pass && sum != 0.50 {
				t.Fatalf("resumed session counted cost twice: %g", sum)
			}
		})
	}
}
