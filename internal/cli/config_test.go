package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/runner"
)

// TestConfigCheck is the command a running service asks a newly installed
// binary before restarting into it (ark:rein#67): the report on stdout, and
// exit 1 when a queue would strand its runs.
func TestConfigCheck(t *testing.T) {
	const old = `workspace = "Elk Scout"
default_repo = "/dev/elk"
[repos]
"elk-work/scout" = "/dev/scout"
[[queues]]
name = "mac-codex"
agent_kind = "codex"
[[queues]]
name = "mac-claude"
agent_kind = "claude"
workspace = "Signal"
`
	half := strings.Replace(old, `agent_kind = "codex"`, "agent_kind = \"codex\"\nrepos = [\"elk-work/scout\"]", 1)
	for _, tc := range []struct {
		name, text string
		code       int
		mode       string
	}{
		{"compatibility", old, 0, "compatibility"},
		{"half scoped", half, 1, "scoped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			out, _, code := run(t, "config", "check", "--json", "--config", path)
			if code != tc.code {
				t.Fatalf("exit = %d, want %d\n%s", code, tc.code, out)
			}
			var rep runner.ConfigReport
			if err := json.Unmarshal([]byte(out), &rep); err != nil {
				t.Fatalf("not a report: %v\n%s", err, out)
			}
			if rep.Schema != runner.ConfigCheckSchema || rep.RepositoryMode != tc.mode || rep.Config != path || len(rep.Queues) != 2 {
				t.Errorf("report = %+v", rep)
			}
			human, _, _ := run(t, "config", "check", "--config", path)
			if tc.code == 0 && !strings.Contains(human, "WARNING: repository compatibility mode") {
				t.Errorf("the human report does not warn:\n%s", human)
			}
			if tc.code == 1 && !strings.Contains(human, "PROBLEM Signal/mac-claude") {
				t.Errorf("the human report does not name the stranded queue:\n%s", human)
			}
		})
	}
	// `parallel`, per queue: the value in the report and in the table, the
	// machine's slots where the file says nothing, and a warning above the
	// default ceiling.
	par := strings.Replace(old, `agent_kind = "codex"`, "agent_kind = \"codex\"\nparallel = 6", 1)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(par), 0o600); err != nil {
		t.Fatal(err)
	}
	js, _, _ := run(t, "config", "check", "--json", "--config", path)
	var rep runner.ConfigReport
	if err := json.Unmarshal([]byte(js), &rep); err != nil {
		t.Fatalf("not a report: %v\n%s", err, js)
	}
	if len(rep.Queues) != 2 || rep.Queues[0].Parallel != 6 || rep.Queues[0].ParallelUnset ||
		rep.Queues[1].Parallel != 0 || !rep.Queues[1].ParallelUnset {
		t.Errorf("parallel in the report = %+v, want 6 set and 0 unset", rep.Queues)
	}
	human, _, _ := run(t, "config", "check", "--config", path)
	for _, want := range []string{"PARALLEL", "6 (up to 6 runs at once)", "slots (as many as the machine allows)",
		"WARNING: queue Elk Scout/mac-codex says parallel = 6, more than the 4 runs"} {
		if !strings.Contains(human, want) {
			t.Errorf("config check does not say %q:\n%s", want, human)
		}
	}

	out, _, code := run(t, "config", "check", "--json", "--config", filepath.Join(t.TempDir(), "missing.toml"))
	if code != 1 || !strings.Contains(out, `"error"`) {
		t.Errorf("a missing config = exit %d\n%s", code, out)
	}
}

// TestConfigSet is what the Elk app calls to flip this computer's switches:
// both are on while config.toml leaves them out, and set writes one.
func TestConfigSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("workspace = \"Elk Scout\"\ndefault_repo = \"/dev/elk\"\n[[queues]]\nname = \"mac-claude\"\nagent_kind = \"claude\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.FreshSessionOn() || !cfg.GroomOn() {
		t.Fatal("both switches should default on")
	}
	if _, errOut, code := run(t, "config", "set", "groom_build_output", "false", "--config", path); code != 0 {
		t.Fatalf("set: exit %d: %s", code, errOut)
	}
	if cfg, err = config.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	if cfg.GroomOn() || !cfg.FreshSessionOn() {
		t.Fatalf("after set: groom %t fresh %t", cfg.GroomOn(), cfg.FreshSessionOn())
	}
	if _, _, code := run(t, "config", "set", "workspace", "true", "--config", path); code == 0 {
		t.Fatal("set accepted a key that is not a switch")
	}
}
