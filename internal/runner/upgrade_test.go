package runner

import (
	"bytes"
	"context"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/keyring"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpgradeProbe(t *testing.T) {
	for _, tc := range []struct {
		name, version  string
		missing, drain bool
	}{
		{"same", "v1", false, false}, {"new", "v2", false, true}, {"missing", "v2", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/rein"
			if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			baseline, _ := os.Stat(path)
			if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
				t.Fatal(err)
			}
			r := &Runner{opts: Options{Version: "v1", UnderService: true, Out: io.Discard, UpgradeStat: os.Stat, UpgradeVersion: func(context.Context, string) (string, error) { return tc.version, nil }}, upgradeDone: make(chan struct{})}
			if tc.missing {
				os.Remove(path)
			}
			r.checkUpgrade(context.Background(), path, &baseline)
			if r.isDraining() != tc.drain {
				t.Fatalf("draining = %v", r.isDraining())
			}
			if !tc.missing {
				info, _ := os.Stat(path)
				if !sameBinary(baseline, info) {
					t.Fatal("not rebaselined")
				}
			}
		})
	}
}

func TestDrainWaitsForClaim(t *testing.T) {
	r := &Runner{opts: Options{Out: io.Discard}, upgradeDone: make(chan struct{})}
	if !r.beginClaim() {
		t.Fatal("initial claim blocked")
	}
	r.drain("v2")
	if r.beginClaim() {
		t.Fatal("new claim admitted during drain")
	}
	select {
	case <-r.upgradeDone:
		t.Fatal("exited during drive")
	default:
	}
	r.endClaim()
	select {
	case <-r.upgradeDone:
	case <-time.After(time.Second):
		t.Fatal("did not finish drain")
	}
}

func TestUpgradeLogOnlyModes(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"interactive", Options{}}, {"once", Options{UnderService: true, Once: true}},
		{"dry-run", Options{UnderService: true, DryRun: true}},
		{"opt-out", Options{UnderService: true, Config: config.Config{SelfRestart: &off}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/binary"
			os.WriteFile(path, []byte("old"), 0600)
			baseline, _ := os.Stat(path)
			os.WriteFile(path, []byte("replacement"), 0600)
			tc.opts.Out = io.Discard
			tc.opts.Version = "v1"
			tc.opts.UpgradeStat = os.Stat
			tc.opts.UpgradeVersion = func(context.Context, string) (string, error) { return "v2", nil }
			r := &Runner{opts: tc.opts, upgradeDone: make(chan struct{})}
			r.checkUpgrade(context.Background(), path, &baseline)
			if r.isDraining() {
				t.Fatal("log-only mode drained")
			}
		})
	}
}

// A changed config.toml names the queues it touches and does not drain the
// process (ark:rein#233). A binary upgrade still does. A file this build
// cannot load, a stranding edit, an identical rewrite and the opt-out do not
// touch a queue.
func TestConfigChangeDrains(t *testing.T) {
	const base = "workspace = \"Scout\"\n\n[repos]\nscout = \"/dev/scout\"\n\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\nrepo = \"scout\"\n"
	off := false
	const two = base + "\n[[queues]]\nname = \"mac-codex\"\nagent_kind = \"codex\"\nrepo = \"scout\"\n"
	for _, tc := range []struct {
		name    string
		rewrite string
		opts    Options
		drain   bool
		start   string
		keys    []string
	}{
		{"unchanged", base, Options{UnderService: true}, false, "", nil},
		{"a queue added", base + "\n[[queues]]\nname = \"mac-codex\"\nagent_kind = \"codex\"\nrepo = \"scout\"\n", Options{UnderService: true}, false, "", []string{"Scout/mac-codex"}},
		{"a file that does not load", "this is [not toml", Options{UnderService: true}, false, "", nil},
		// A revoke takes one queue out on purpose; the other keeps its repositories.
		{"one of two queues dropped", base, Options{UnderService: true}, false, two, []string{"Scout/mac-codex"}},
		// A mistyped workspace is not a revoke: the queue moves, and loses its repository.
		{"a workspace renamed with a queue dropped", "workspace = \"Scuot\"\n\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\n", Options{UnderService: true}, false, two, nil},
		{"every queue dropped", "workspace = \"Scout\"\n", Options{UnderService: true}, false, "", nil},
		{"opt-out", base + "\n# changed\n", Options{UnderService: true, Config: config.Config{SelfRestart: &off}}, false, "", nil},
		{"interactive", base + "\n# changed\n", Options{}, false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/config.toml"
			start := base
			if tc.start != "" {
				start = tc.start
			}
			if err := os.WriteFile(path, []byte(start), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.opts.Config.SelfRestart != nil {
				cfg.SelfRestart = tc.opts.Config.SelfRestart
			}
			tc.opts.Config, tc.opts.ConfigPath, tc.opts.Version, tc.opts.Out = cfg, path, "v1", io.Discard
			r := &Runner{opts: tc.opts, upgradeDone: make(chan struct{})}
			r.baselineConfig()
			if err := os.WriteFile(path, []byte(tc.rewrite), 0600); err != nil {
				t.Fatal(err)
			}
			r.checkConfigChange()
			if r.isDraining() != tc.drain {
				t.Fatalf("draining = %v, want %v", r.isDraining(), tc.drain)
			}
			if !tc.drain && !r.beginClaim() {
				t.Fatal("a config edit blocked a claim on the process")
			}
			got := r.pendingQueueKeys()
			if strings.Join(got, ",") != strings.Join(tc.keys, ",") {
				t.Fatalf("pending queues = %v, want %v", got, tc.keys)
			}
		})
	}
}

func TestConfigChangeWaitsForInFlightRuns(t *testing.T) {
	const base = "workspace = \"Scout\"\n\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\n\n[[queues]]\nname = \"mac-codex\"\nagent_kind = \"codex\"\n"
	path := t.TempDir() + "/config.toml"
	if err := os.WriteFile(path, []byte(base), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	r := &Runner{opts: Options{UnderService: true, ConfigPath: path, Config: cfg, Version: "v1", Out: &log}, upgradeDone: make(chan struct{})}
	r.baselineConfig()
	if !r.beginClaim() {
		t.Fatal("claim blocked before any edit")
	}
	if err := os.WriteFile(path, []byte(base+"# edited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r.checkConfigChange()
	if r.isDraining() || !r.beginClaim() {
		t.Fatal("a comment drained the process or blocked a claim")
	}
	select {
	case <-r.upgradeDone:
		t.Fatal("a comment closed the upgrade")
	default:
	}
	r.endClaim()
	r.endClaim()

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
	claude := cfg.Queues[0]
	codex := cfg.Queues[1]
	held := &queueRunner{r: r, q: claude, workspace: "Scout"}
	held.tel.runID = "run-42"
	idle := &queueRunner{r: r, q: codex, workspace: "Scout"}
	r.qrs = []*queueRunner{held, idle}

	log.Reset()
	if err := os.WriteFile(path, []byte(strings.Replace(base, "name = \"mac-claude\"\n", "name = \"mac-claude\"\nparallel = 2\n", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	r.checkConfigChange()
	if r.isDraining() || !r.beginClaim() {
		t.Fatal("one queue's edit drained the process or blocked another claim")
	}
	r.endClaim()
	if !held.claimsHeld() || idle.claimsHeld() {
		t.Fatalf("pause claude=%v codex=%v, want only the queue whose settings changed", held.claimsHeld(), idle.claimsHeld())
	}
	if !strings.Contains(log.String(), "waiting for run run-42 on Scout/mac-claude") {
		t.Fatalf("log did not name the run being waited on:\n%s", log.String())
	}
	if r.opts.Config.Queues[0].Parallel != 0 {
		t.Fatal("the running config changed while a run was still in flight")
	}
	select {
	case <-r.upgradeDone:
		t.Fatal("the process exited while a queue still held a run")
	default:
	}

	held.tel.runID = ""
	exit, err := held.applyConfigChange()
	if err != nil || exit {
		t.Fatalf("apply after the run finished: exit=%v err=%v", exit, err)
	}
	if held.claimsHeld() || held.q.Parallel != 2 {
		t.Fatalf("queue did not take parallel=2 (paused=%v parallel=%d)", held.claimsHeld(), held.q.Parallel)
	}
	if idle.claimsHeld() {
		t.Fatal("the other queue was paused by an edit that was not its own")
	}
	if r.opts.Config.Queues[0].Parallel != 2 {
		t.Fatal("the new settings were not adopted once the run finished")
	}
	if held.q.Parallel != 2 {
		t.Fatal("the queue loop did not install the edit")
	}
}

// An idle edit is recorded by the checker and installed by the queue loop.
func TestConfigEditIsInstalledByTheQueueLoop(t *testing.T) {
	const base = "workspace = \"Scout\"\n\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\n"
	path := t.TempDir() + "/config.toml"
	if err := os.WriteFile(path, []byte(base), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	if err := store.Set("Scout", "mac-claude", "tok"); err != nil {
		t.Fatal(err)
	}
	r := &Runner{opts: Options{
		UnderService: true, ConfigPath: path, Config: cfg, Version: "v1", Out: io.Discard, Store: store,
		NewClient: func(url, token string) (*elk.Client, error) { return elk.New("http://127.0.0.1:1", token) },
	}, upgradeDone: make(chan struct{}), host: &HostCapabilities{}}
	r.baselineConfig()
	qr := &queueRunner{r: r, q: cfg.Queues[0], workspace: "Scout", bound: cfg, boundSet: true}
	r.qrs = []*queueRunner{qr}
	if err := os.WriteFile(path, []byte(strings.Replace(base, "agent_kind = \"claude\"\n", "agent_kind = \"claude\"\nparallel = 2\n", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	r.checkConfigChange()
	if qr.q.Parallel != 0 || !qr.claimsPaused.Load() {
		t.Fatalf("checker wrote the live queue (parallel=%d paused=%v)", qr.q.Parallel, qr.claimsPaused.Load())
	}
	if _, err := qr.applyConfigChange(); err != nil {
		t.Fatal(err)
	}
	if qr.q.Parallel != 2 || qr.claimsPaused.Load() {
		t.Fatalf("loop did not install parallel=2 (parallel=%d paused=%v)", qr.q.Parallel, qr.claimsPaused.Load())
	}
}

// A queue whose token arrives after the file is tried again on the next
// check, without a further edit to the file.
func TestAQueueThatFailedToStartIsTriedAgain(t *testing.T) {
	const base = "workspace = \"Scout\"\n\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\n"
	path := t.TempDir() + "/config.toml"
	if err := os.WriteFile(path, []byte(base), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	store := keyring.NewFileStore(filepath.Join(home, keyring.FileName))
	var started atomic.Int32
	r := &Runner{opts: Options{
		UnderService: true, ConfigPath: path, Config: cfg, Version: "v1", Out: io.Discard, Store: store,
		NewClient: func(url, token string) (*elk.Client, error) { return elk.New("http://127.0.0.1:1", token) },
	}, upgradeDone: make(chan struct{}), host: &HostCapabilities{}, serveCtx: context.Background(),
		serveAdded: func(*queueRunner, context.Context) { started.Add(1) }}
	r.baselineConfig()
	r.checkConfigChange()
	if len(r.qrs) != 0 {
		t.Fatal("a queue with no token started")
	}
	r.upgradeMu.Lock()
	set := r.cfgHashSet
	r.upgradeMu.Unlock()
	if !set {
		t.Fatal("a failed start forgot the config hash, so later checks would not run")
	}
	if err := store.Set("Scout", "mac-claude", "tok"); err != nil {
		t.Fatal(err)
	}
	r.checkConfigChange()
	r.qrsMu.Lock()
	n := len(r.qrs)
	r.qrsMu.Unlock()
	if n != 1 {
		t.Fatalf("started %d queues once the token was stored, want 1", n)
	}
	r.extraWG.Wait()
	if started.Load() != 1 {
		t.Fatalf("serve started %d times, want 1", started.Load())
	}
}
