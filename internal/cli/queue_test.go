package cli_test

import (
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk/elktest"
	"github.com/elk-work/rein/internal/keyring"
	"path/filepath"
)

func TestQueueRenameRefusesANameOverTwelveBeforeAnyCall(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	writeQueue(t, home, "https://example.test/unused")
	out, errb, code := run(t, "queue", "rename", "--queue", "Scout/mac-claude", "claude-laptop")
	if code == 0 {
		t.Fatalf("exit 0, want a refusal\n%s", out)
	}
	if !strings.Contains(errb, "13 characters") || !strings.Contains(errb, "not shortened") {
		t.Fatalf("stderr = %q", errb)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Queue("mac-claude"); !ok {
		t.Fatal("the address changed though Elk was never asked")
	}
}

func TestQueueRenameLeavesTheMachineAloneWhenElkRefuses(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	const token = "queue-token"
	s := elktest.New(t, token)
	s.Reply("rename_queue", elktest.Reply{IsError: true, Text: "that address is already in use"})
	writeQueue(t, home, s.URL)
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	if err := store.Set("Scout", "mac-claude", token); err != nil {
		t.Fatal(err)
	}
	_, errb, code := run(t, "queue", "rename", "--queue", "Scout/mac-claude", "mac-codex")
	if code == 0 || !strings.Contains(errb, "nothing on this Mac was changed") {
		t.Fatalf("exit %d stderr %q", code, errb)
	}
	if _, err := store.Get("Scout", "mac-claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get("Scout", "mac-codex"); err == nil {
		t.Fatal("the token was moved though Elk refused")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Queue("mac-claude"); !ok {
		t.Fatal("config was rewritten though Elk refused")
	}
}

func TestQueueRenameMovesTheAddressAndTheToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	const token = "queue-token"
	s := elktest.New(t, token)
	s.Text("rename_queue", "Address is now mac-codex.")
	writeQueue(t, home, s.URL)
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	if err := store.Set("Scout", "mac-claude", token); err != nil {
		t.Fatal(err)
	}
	out, errb, code := run(t, "queue", "rename", "--queue", "Scout/mac-claude", "Mac-Codex")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if strings.Contains(out+errb, token) {
		t.Fatal("the token was printed")
	}
	if !strings.Contains(out, "Scout/mac-codex") {
		t.Fatalf("stdout = %q", out)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Queue("mac-codex"); !ok {
		t.Fatalf("config queues = %+v", cfg.Queues)
	}
	if _, ok := cfg.Queue("mac-claude"); ok {
		t.Fatal("the old address is still in the config")
	}
	if got, err := store.Get("Scout", "mac-codex"); err != nil || got != token {
		t.Fatalf("new token = %q err %v", got, err)
	}
	if _, err := store.Get("Scout", "mac-claude"); err == nil {
		t.Fatal("the old token is still stored")
	}
	calls := s.CallsTo("rename_queue")
	if len(calls) != 1 || calls[0].Args["queue"] != "mac-claude" || calls[0].Args["name"] != "mac-codex" {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestQueueRenameRefusesAnAddressAnotherQueueHolds(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	cfg := config.Config{
		Workspace: "Scout",
		Elk:       config.Elk{MCPURL: "https://example.test/unused"},
		Queues: []config.Queue{
			{Name: "mac-claude", AgentKind: "claude"},
			{Name: "mac-codex", AgentKind: "codex"},
		},
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	if err := store.Set("Scout", "mac-claude", "token-claude"); err != nil {
		t.Fatal(err)
	}
	if err := store.Set("Scout", "mac-codex", "token-codex"); err != nil {
		t.Fatal(err)
	}
	_, errb, code := run(t, "queue", "rename", "--queue", "Scout/mac-claude", "mac-codex")
	if code == 0 || !strings.Contains(errb, "already another queue") {
		t.Fatalf("exit %d stderr %q", code, errb)
	}
	if got, err := store.Get("Scout", "mac-codex"); err != nil || got != "token-codex" {
		t.Fatalf("codex token = %q err %v", got, err)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Queue("mac-claude"); !ok {
		t.Fatal("the address changed though the name was taken")
	}
}

func TestQueueRenameOfTheSameAddressChangesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	writeQueue(t, home, "https://example.test/unused")
	out, _, code := run(t, "queue", "rename", "--queue", "Scout/mac-claude", "mac-claude")
	if code != 0 || !strings.Contains(out, "already that address") {
		t.Fatalf("exit %d out %q", code, out)
	}
}

func TestQueueWranglerRefusesAQueueThatCannotServeIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	cfg := config.Config{
		Workspace: "Scout",
		Queues:    []config.Queue{{Name: "mac-grok", AgentKind: "grok"}},
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	_, errb, code := run(t, "queue", "wrangler", "--queue", "Scout/mac-grok", "--connector", "https://elk.example/c")
	if code == 0 || !strings.Contains(errb, "Nothing was changed") {
		t.Fatalf("exit %d stderr %q", code, errb)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	q, _ := loaded.Queue("mac-grok")
	if q.IsWrangler() {
		t.Fatal("a grok queue was marked the Wrangler")
	}
}

func TestStatusShowsTheDisplayNameBesideTheAddress(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	const token = "queue-token"
	s := elktest.New(t, token)
	s.Reply("list_executors", elktest.Reply{
		Text: "mac-claude",
		Structured: map[string]any{
			"executors": []any{
				map[string]any{"queue_name": "mac-claude", "display_name": "Desk"},
			},
		},
	})
	writeQueue(t, home, s.URL)
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	if err := store.Set("Scout", "mac-claude", token); err != nil {
		t.Fatal(err)
	}
	out, errb, code := run(t, "status")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if !strings.Contains(out, "Desk (mac-claude)") {
		t.Fatalf("status did not show the display name:\n%s", out)
	}
	if strings.Contains(out, token) {
		t.Fatal("status printed the token")
	}
}

func writeQueue(t *testing.T, home, mcp string) {
	t.Helper()
	t.Setenv(config.EnvHome, home)
	cfg := config.Config{
		Workspace: "Scout",
		Elk:       config.Elk{MCPURL: mcp},
		Queues:    []config.Queue{{Name: "mac-claude", AgentKind: "claude"}},
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
}
