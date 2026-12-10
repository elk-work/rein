package runner

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/keyring"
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

func TestHotApplyAllowsRemovingOneRepository(t *testing.T) {
	cur := ConfigReport{Queues: []QueueReport{{
		Queue: "Scout/mac-claude", Workspace: "Scout", Name: "mac-claude",
		Repositories: []string{"scout", "other"}, Default: "/dev/scout",
	}}}
	next := ConfigReport{Queues: []QueueReport{{
		Queue: "Scout/mac-claude", Workspace: "Scout", Name: "mac-claude",
		Repositories: []string{"scout"}, Default: "/dev/scout",
	}}}
	if got := hotApplyRefused(cur, next); len(got) != 0 {
		t.Fatalf("removing one of two repositories was refused: %v", got)
	}
	stranded := ConfigReport{Queues: []QueueReport{{
		Queue: "Scout/mac-claude", Workspace: "Scout", Name: "mac-claude",
		Repositories: []string{},
	}}}
	if got := hotApplyRefused(cur, stranded); len(got) == 0 {
		t.Fatal("a queue left with no repository and no default was applied")
	}
}

func TestFingerprintSeesAnMCPServerBody(t *testing.T) {
	const base = "" +
		"workspace = \"Scout\"\n" +
		"\n" +
		"[[queues]]\n" +
		"name = \"mac-claude\"\n" +
		"agent_kind = \"claude\"\n" +
		"mcp_servers = [\"docs\"]\n" +
		"\n" +
		"[mcp_servers.docs]\n" +
		"url = \"https://docs.example/mcp\"\n"
	cur := loadCfg(t, base)
	next := loadCfg(t, strings.Replace(base, "https://docs.example/mcp", "https://docs.example/v2", 1))
	q, _ := cur.Queue("mac-claude")
	if queueFingerprint(cur, q) == queueFingerprint(next, q) {
		t.Fatal("an MCP server URL change looked like a comment")
	}
}

// A queue that already installed an edit, then claimed, must be paused when
// the file is put back. The process config was never moved, so the file
// matches it and the edit looks empty. The checker only records the edit.
func TestRevertPausesAQueueThatAlreadyApplied(t *testing.T) {
	const base = "workspace = \"Scout\"\n\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\n"
	cur := loadCfg(t, base)
	edited := loadCfg(t, strings.Replace(base, "agent_kind = \"claude\"\n", "agent_kind = \"claude\"\nparallel = 2\n", 1))
	nq, _ := edited.Queue("mac-claude")
	r := &Runner{opts: Options{Config: cur, Out: io.Discard}}
	qr := &queueRunner{r: r, q: nq, workspace: "Scout", bound: edited, boundSet: true}
	qr.tel.runID = "run-7"
	r.qrs = []*queueRunner{qr}

	r.reconcileIdleTo(cur)
	if !qr.claimsPaused.Load() {
		t.Fatal("a queue serving settings the file has left was left claiming")
	}
	if qr.pending == nil || qr.pending.q.Parallel != 0 {
		t.Fatalf("pending = %#v, want the file's queue back", qr.pending)
	}
	if qr.q.Parallel != 2 {
		t.Fatal("the checker rewrote a queue that still holds a run")
	}
	home := t.TempDir()
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	if err := store.Set("Scout", "mac-claude", "tok"); err != nil {
		t.Fatal(err)
	}
	r.opts.Store = store
	r.opts.NewClient = func(url, token string) (*elk.Client, error) {
		return elk.New("http://127.0.0.1:1", token)
	}
	r.host = &HostCapabilities{}
	qr.tel.runID = ""
	if _, err := qr.applyConfigChange(); err != nil {
		t.Fatal(err)
	}
	if qr.claimsPaused.Load() || qr.q.Parallel != 0 {
		t.Fatalf("after the run, paused=%v parallel=%d", qr.claimsPaused.Load(), qr.q.Parallel)
	}
	if qr.config().Queues[0].Parallel != 0 {
		t.Fatal("the queue kept resolving against the settings the file left")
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
