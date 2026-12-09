package claude

import (
	"errors"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
)

func TestHostedInitRequiresExactAPIKeySource(t *testing.T) {
	for _, source := range []string{"ANTHROPIC_API_KEY", "none", "", "managed key", "ANTHROPIC_AUTH_TOKEN"} {
		err := checkPlanInit(source, true)
		if source == "ANTHROPIC_API_KEY" {
			if err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, adapter.ErrNotAPIAuth) {
			t.Fatalf("source %q accepted: %v", source, err)
		}
	}
}
