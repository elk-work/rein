package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/keyring"
)

func TestMakeWranglerStoresTheConnectorWithoutPrintingIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	t.Setenv(keyring.EnvBackend, "file")
	const secret = "https://elk.example/connector/secret-value"
	cfg := config.Config{
		Workspace: "Scout",
		Queues:    []config.Queue{{Name: "mac-claude", AgentKind: "claude"}},
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	var storedAccount, storedSecret string
	prevSave, prevProbe := saveConnector, probeConnector
	t.Cleanup(func() {
		saveConnector = prevSave
		probeConnector = prevProbe
	})
	probeConnector = func(context.Context, string) error { return nil }
	saveConnector = func(account, value string) error {
		storedAccount, storedSecret = account, value
		return nil
	}
	var out, errb bytes.Buffer
	code := Execute(Options{
		Version: "v0",
		Args:    []string{"queue", "wrangler", "--queue", "Scout/mac-claude", "--connector", secret},
		Stdout:  &out, Stderr: &errb,
	})
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errb.String())
	}
	if strings.Contains(out.String()+errb.String(), secret) || strings.Contains(out.String(), "https://") {
		t.Fatalf("the connector URL was printed:\n%s", out.String())
	}
	if storedAccount != "Scout/mac-claude" || storedSecret != secret {
		t.Fatalf("stored %s = %q", storedAccount, storedSecret)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	q, ok := loaded.Queue("mac-claude")
	if !ok || !q.Wrangler || q.WranglerConnectorAccount != "Scout/mac-claude" {
		t.Fatalf("queue = %+v", q)
	}
}

func TestMakeWranglerWritesNothingWhenTheConnectorDoesNotAnswer(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	t.Setenv(keyring.EnvBackend, "file")
	cfg := config.Config{
		Workspace: "Scout",
		Queues:    []config.Queue{{Name: "mac-claude", AgentKind: "claude"}},
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	prevSave, prevProbe := saveConnector, probeConnector
	t.Cleanup(func() {
		saveConnector = prevSave
		probeConnector = prevProbe
	})
	probeConnector = func(context.Context, string) error {
		return errors.New("the connector did not answer. Nothing was changed")
	}
	saved := false
	saveConnector = func(string, string) error {
		saved = true
		return nil
	}
	var out, errb bytes.Buffer
	code := Execute(Options{
		Version: "v0",
		Args:    []string{"queue", "wrangler", "--queue", "Scout/mac-claude", "--connector", "https://elk.example/c"},
		Stdout:  &out, Stderr: &errb,
	})
	if code == 0 || saved {
		t.Fatalf("exit %d saved %v stderr %s", code, saved, errb.String())
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	q, _ := loaded.Queue("mac-claude")
	if q.IsWrangler() {
		t.Fatal("the config was marked the Wrangler after a failed check")
	}
}
