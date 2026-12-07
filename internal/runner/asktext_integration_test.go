//go:build integration

package runner

import (
	"os"
	"testing"
)

// The real model puts a real ask into words, on the developer's key:
//
//	OPENROUTER_API_KEY=... go test -tags integration -run TestIntegrationDescribeAsk ./internal/runner/
func TestIntegrationDescribeAsk(t *testing.T) {
	key := os.Getenv("OPENROUTER_API_KEY")
	if key == "" {
		t.Skip("OPENROUTER_API_KEY is not set")
	}
	cmd := "cd /Users/x/build && (nohup python3 -m http.server 8080 --bind 127.0.0.1 > /tmp/server.log 2>&1 &) ; sleep 2; curl -s http://127.0.0.1:8080/"
	got := describeAsk(t.Context(), key, "A landing page for a bakery", cmd)
	t.Logf("model said %q; plain: %q", got, plainSentence(got))
	if plainSentence(got) == "" {
		t.Errorf("the model's sentence is not plain: %q", got)
	}
}
