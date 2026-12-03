package config_test

import (
	"github.com/elk-work/rein/internal/config"
	"testing"
)

func TestLocalAuth(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{``, true}, {`auth = "login"`, true},
		{`auth = "api_key"`, false}, {`auth = "other"`, false},
		{"auth = \"api_key\"\n[queues.secrets]\nANTHROPIC_API_KEY = \"customer-claude\"", true},
		{"auth = \"login\"\n[queues.secrets]\nANTHROPIC_API_KEY = \"customer-claude\"", false},
	} {
		_, err := loadQueueTOML(t, tc.body)
		if (err == nil) != tc.ok {
			t.Fatalf("validation: %v, want accepted=%v", err, tc.ok)
		}
	}
	for _, kind := range []string{"claude", "codex", "grok", "gemini"} {
		for _, extra := range []string{"", "OPENAI_API_KEY", "XAI_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_BEDROCK"} {
			q := config.Queue{Name: "test", AgentKind: kind, Auth: "api_key", Secrets: map[string]string{"ANTHROPIC_API_KEY": "customer-claude"}}
			if extra != "" {
				q.Secrets[extra] = "other"
			}
			c := config.Config{Queues: []config.Queue{q}}
			err := c.Validate()
			if (err == nil) != (kind == "claude" && extra == "") {
				t.Fatalf("kind=%s extra=%s: %v", kind, extra, err)
			}
		}
	}
}
