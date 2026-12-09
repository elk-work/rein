package gemini

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/secretenv"
)

// Ported from the stream-json path: Gemini counts the cached part inside the
// prompt, and its thinking is what the total holds beyond prompt and answer.
func TestThinkingIsWhatTotalHoldsBeyondPromptAndAnswer(t *testing.T) {
	u := tokens{Input: 100, Output: 30, Cached: 40, Total: 150}.usage("gemini-3.8-flash")
	if u.InputTokens != 60 || u.CacheReadTokens != 40 || u.OutputTokens != 30 || u.ReasoningTokens != 20 || u.Model != "gemini-3.8-flash" {
		t.Fatalf("usage = %+v", u)
	}
}

func TestATotalBelowTheOtherCountsIsNoThinking(t *testing.T) {
	u := tokens{Input: 100, Output: 30}.usage("gemini-3.8-flash")
	if u.ReasoningTokens != 0 {
		t.Fatalf("reasoning = %d, want 0 when there is no total", u.ReasoningTokens)
	}
}

// A redacted error keeps its chain, so the run loop still routes it.
func TestARedactedErrorKeepsItsChain(t *testing.T) {
	s := &session{red: secretenv.NewRedactor(keyValues(testKey)), stderr: &stderrWatch{}}
	err := s.mapErr(fmt.Errorf("%w: it said %s", adapter.ErrSessionNotFound, testKey))
	if !errors.Is(err, adapter.ErrSessionNotFound) || strings.Contains(err.Error(), testKey) {
		t.Fatalf("err = %v", err)
	}
}
