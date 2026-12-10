package runner

import (
	"os"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/config"
)

func TestQueuesTouchedIgnoresACommentAndAScopedDefault(t *testing.T) {
	const scoped = "" +
		"workspace = \"Scout\"\n" +
		"default_repo = \"/dev/scout\"\n" +
		"\n" +
		"[[queues]]\n" +
		"name = \"mac-claude\"\n" +
		"agent_kind = \"claude\"\n" +
		"workspace = \"Other\"\n" +
		"\n" +
		"[[queues]]\n" +
		"name = \"mac-codex\"\n" +
		"agent_kind = \"codex\"\n" +
		"repos = [\"scout\"]\n" +
		"\n" +
		"[repos]\n" +
		"scout = \"/dev/scout-checkout\"\n"
	cur := loadCfg(t, scoped)
	next := loadCfg(t, scoped+"# a comment\n")
	if keys := queuesTouched(cur, next); len(keys) != 0 {
		t.Fatalf("a comment touched %v", keys)
	}
	changed := strings.Replace(scoped, "default_repo = \"/dev/scout\"", "default_repo = \"/dev/other\"", 1)
	if keys := queuesTouched(cur, loadCfg(t, changed)); len(keys) != 0 {
		t.Fatalf("default_repo touched a scoped queue that does not use it: %v", keys)
	}

	const open = "" +
		"workspace = \"Scout\"\n" +
		"default_repo = \"/dev/a\"\n" +
		"\n" +
		"[[queues]]\n" +
		"name = \"mac-claude\"\n" +
		"agent_kind = \"claude\"\n" +
		"\n" +
		"[[queues]]\n" +
		"name = \"mac-codex\"\n" +
		"agent_kind = \"codex\"\n" +
		"repo = \"scout\"\n" +
		"workspace = \"Other\"\n" +
		"\n" +
		"[repos]\n" +
		"scout = \"/dev/scout\"\n"
	openCur := loadCfg(t, open)
	openNext := loadCfg(t, strings.Replace(open, "default_repo = \"/dev/a\"", "default_repo = \"/dev/b\"", 1))
	keys := queuesTouched(openCur, openNext)
	if strings.Join(keys, ",") != "Scout/mac-claude" {
		t.Fatalf("compatibility-mode default touched %v, want only the queue that uses it", keys)
	}
}

func loadCfg(t *testing.T, body string) config.Config {
	t.Helper()
	path := t.TempDir() + "/config.toml"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
