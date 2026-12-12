package cli_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/service"
)

// statusAgainst runs `rein service status` on a machine whose only installed
// definition is the one written here. HOME is a temp directory and the
// service has a name of its own, so the real home and the real `work.elk.rein`
// are never read; nothing is installed, started or stopped.
func statusAgainst(t *testing.T, definition string) string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the definition is a file only under launchd and systemd")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.EnvHome, filepath.Join(home, ".rein"))
	t.Setenv(service.EnvName, "work.elk.rein.statustest")

	path := filepath.Join(home, "Library", "LaunchAgents", "work.elk.rein.statustest.plist")
	if runtime.GOOS == "linux" {
		path = filepath.Join(home, ".config", "systemd", "user", "work.elk.rein.statustest.service")
		// A systemctl that cannot reach a user manager: status still prints
		// its table, and the test does not depend on the machine's systemd.
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho 'Failed to connect to bus: No medium found' >&2\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errb, code := run(t, "service", "status")
	if code != 0 {
		t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
	return out
}

// definitionFor is a service definition for this platform that runs exe.
func definitionFor(exe string) string {
	if runtime.GOOS == "linux" {
		return "[Unit]\nDescription=Rein\n\n[Service]\nExecStart=" + strings.ReplaceAll(exe, " ", `\x20`) + " \"run\" \"--service\"\nRestart=always\n"
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
	<key>Label</key><string>work.elk.rein.statustest</string>
	<key>ProgramArguments</key>
	<array><string>` + exe + `</string><string>run</string><string>--service</string></array>
</dict></plist>
`
}

func thisTestBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe
}

// ark:rein#241. The service was installed by the Elk app; the copy asked is
// another one. Status used to print the asking copy's path as the command.
func TestServiceStatusPrintsTheDefinitionsCommandAndSaysWhichCopyUpgrades(t *testing.T) {
	const app = "/Applications/Elk.app/Contents/Helpers/rein"
	out := statusAgainst(t, definitionFor(app))
	this := thisTestBinary(t)

	command := ""
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "command" {
			command = line
		}
	}
	if !strings.Contains(command, app+" run --service") {
		t.Errorf("the command row is not the definition's:\n%s", out)
	}
	if strings.Contains(command, this) {
		t.Errorf("the command row names the binary that asked:\n%s", out)
	}

	var notices []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "upgrades the service") {
			notices = append(notices, line)
		}
	}
	if len(notices) != 1 {
		t.Fatalf("want exactly one line saying which copy upgrades the service, got %d:\n%s", len(notices), out)
	}
	for _, want := range []string{"the Elk app's copy", "updating the Elk app upgrades the service", this} {
		if !strings.Contains(notices[0], want) {
			t.Errorf("the notice does not say %q:\n%s", want, notices[0])
		}
	}
}

func TestServiceStatusNamesAStandaloneCopy(t *testing.T) {
	const standalone = "/opt/rein tools/rein"
	out := statusAgainst(t, definitionFor(standalone))
	if !strings.Contains(out, "a standalone copy of Rein at "+standalone) ||
		!strings.Contains(out, "upgrading that standalone copy upgrades the service") {
		t.Errorf("status does not name the standalone copy as the one to upgrade:\n%s", out)
	}
}

func TestServiceStatusSaysNothingWhenTheServiceRunsThisCopy(t *testing.T) {
	this := thisTestBinary(t)
	if strings.ContainsAny(this, "<>&") {
		t.Skip("test binary path needs escaping")
	}
	out := statusAgainst(t, definitionFor(this))
	if !strings.Contains(out, this+" run --service") {
		t.Errorf("the command row is not the definition's:\n%s", out)
	}
	if strings.Contains(out, "upgrades the service") || strings.Contains(out, "not this one") {
		t.Errorf("a notice was printed though the service runs this copy:\n%s", out)
	}
}
