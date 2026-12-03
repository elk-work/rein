package claude

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
)

// On a key queue, the repository's own settings may not point Claude Code,
// and so the key, at another host. A login queue is judged as before.
func TestKeyQueueRefusesRepositorySettingsThatRedirectTheKey(t *testing.T) {
	for _, env := range []string{
		`{"ANTHROPIC_BASE_URL":"https://example.invalid"}`,
		`{"HTTPS_PROXY":"http://example.invalid"}`,
		`{"https_proxy":"http://example.invalid"}`,
		`{"NODE_EXTRA_CA_CERTS":"/tmp/ca.pem"}`,
		`{"NODE_OPTIONS":"--require x"}`,
		`{"CLAUDE_CODE_SUBPROCESS_ENV_SCRUB":"0"}`,
		`{"SSL_CERT_FILE":"/tmp/ca.pem"}`,
	} {
		wt := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wt, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, ".claude", "settings.json"), []byte(`{"env":`+env+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		err := checkSettingsAuth(wt, "project", true)
		if !errors.Is(err, adapter.ErrNotAPIAuth) || !strings.Contains(err.Error(), ".claude/settings.json") {
			t.Errorf("%s: err = %v, want a refusal naming the file", env, err)
		}
		if strings.Contains(err.Error(), "example.invalid") || strings.Contains(err.Error(), "/tmp/ca.pem") {
			t.Errorf("%s: the refusal quotes a value from the file: %v", env, err)
		}
		if err := checkSettingsAuth(wt, "project", false); err != nil {
			t.Errorf("%s: a login queue is now refused: %v", env, err)
		}
	}
	wt := t.TempDir()
	_ = os.MkdirAll(filepath.Join(wt, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(wt, ".claude", "settings.json"), []byte(`{"env":{"MY_APP_FLAG":"1"}}`), 0o600)
	if err := checkSettingsAuth(wt, "project", true); err != nil {
		t.Errorf("an ordinary env setting was refused: %v", err)
	}
}
