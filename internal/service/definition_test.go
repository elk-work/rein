package service

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// Everything here reads fixtures. Nothing asks launchd, systemd or the
// Windows service manager about the machine the tests run on.

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseLaunchdPlistReadsProgramArguments(t *testing.T) {
	got, err := ParseLaunchdPlist(fixture(t, "elk-app.plist"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/Applications/Elk.app/Contents/Helpers/rein", "run", "--service", "--log-file", "/Users/dev/.rein/log/rein.log"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("command = %q\nwant      %q", got, want)
	}
}

func TestParseLaunchdPlistEdges(t *testing.T) {
	const head = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>`
	const tail = `</dict></plist>`
	t.Run("Program alone", func(t *testing.T) {
		got, err := ParseLaunchdPlist([]byte(head + `<key>Label</key><string>x</string><key>Program</key><string>/opt/rein &amp; co/rein</string>` + tail))
		if err != nil || !reflect.DeepEqual(got, []string{"/opt/rein & co/rein"}) {
			t.Errorf("got %q, %v", got, err)
		}
	})
	t.Run("no program", func(t *testing.T) {
		if _, err := ParseLaunchdPlist([]byte(head + `<key>Label</key><string>x</string>` + tail)); err == nil {
			t.Error("a plist with no program parsed")
		}
	})
	t.Run("binary", func(t *testing.T) {
		_, err := ParseLaunchdPlist([]byte("bplist00\x00\x01"))
		if err == nil || !strings.Contains(err.Error(), "binary") {
			t.Errorf("err = %v, want one that says the plist is binary", err)
		}
	})
}

func TestParseSystemdUnitReadsExecStart(t *testing.T) {
	got, err := ParseSystemdUnit(fixture(t, "standalone.service"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/home/dev/my tools/rein", "run", "--service", "--log-file", "/home/dev/.rein/log/rein.log"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("command = %q\nwant      %q", got, want)
	}
}

func TestParseSystemdUnitEdges(t *testing.T) {
	for _, tc := range []struct {
		name, unit string
		want       []string
	}{
		{"prefix and single quotes", "[Service]\nExecStart=-/usr/bin/rein 'run' --service\n", []string{"/usr/bin/rein", "run", "--service"}},
		{"reset then set", "[Service]\nExecStart=/old/rein run\nExecStart=\nExecStart=/new/rein run\n", []string{"/new/rein", "run"}},
		{"another section's ExecStart", "[Other]\nExecStart=/wrong/rein\n[Service]\nExecStart=/right/rein\n", []string{"/right/rein"}},
		{"continuation", "[Service]\nExecStart=/usr/bin/rein \\\n  run --service\n", []string{"/usr/bin/rein", "run", "--service"}},
		{"escaped quote in an argument", "[Service]\nExecStart=/usr/bin/rein \"a \\\"b\\\"\" \"\"\n", []string{"/usr/bin/rein", `a "b"`, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSystemdUnit([]byte(tc.unit))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q, %v\nwant %q", got, err, tc.want)
			}
		})
	}
	if _, err := ParseSystemdUnit([]byte("[Service]\nRestart=always\n")); err == nil {
		t.Error("a unit with no ExecStart parsed")
	}
	if _, err := ParseSystemdUnit([]byte("[Service]\nExecStart=/usr/bin/rein \"run\n")); err == nil {
		t.Error("an unclosed quote parsed")
	}
}

func TestParseWindowsServiceConfigReadsBinaryPath(t *testing.T) {
	got, err := ParseWindowsServiceConfig(fixture(t, "sc-qc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`C:\Program Files\Rein\rein.exe`, "run", "--service", "--log-file", `C:\Users\dev\.rein\log\rein.log`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("command = %q\nwant      %q", got, want)
	}
	if _, err := ParseWindowsServiceConfig([]byte("[SC] OpenService FAILED 1060:\r\n\r\nThe specified service does not exist as an installed service.\r\n")); err == nil {
		t.Error("a failed query parsed")
	}
}

func TestParseLogonTaskXMLReadsWhatRuns(t *testing.T) {
	exe := `C:\Users\dev\App Data\rein\rein.exe`
	args := []string{"run", "--at-login", "--config", `C:\Users\dev\.rein\config.toml`}
	want := append([]string{exe}, args...)
	xml := LogonTaskXML(exe, args, `DESKTOP\dev`)

	t.Run("as schtasks prints it", func(t *testing.T) {
		got, err := ParseLogonTaskXML([]byte(xml))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, %v\nwant %q", got, err, want)
		}
	})
	t.Run("as a UTF-16 file", func(t *testing.T) {
		got, err := ParseLogonTaskXML(utf16LE(xml))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, %v\nwant %q", got, err, want)
		}
	})
	t.Run("a task with no console host in front", func(t *testing.T) {
		got, err := ParseLogonTaskXML([]byte(`<Task><Actions><Exec><Command>"C:\rein\rein.exe"</Command><Arguments>run --at-login</Arguments></Exec></Actions></Task>`))
		if err != nil || !reflect.DeepEqual(got, []string{`C:\rein\rein.exe`, "run", "--at-login"}) {
			t.Errorf("got %q, %v", got, err)
		}
	})
	t.Run("no action", func(t *testing.T) {
		if _, err := ParseLogonTaskXML([]byte(`<Task><Actions/></Task>`)); err == nil {
			t.Error("a task that runs nothing parsed")
		}
	})
}

// installedCommand reads the definition the platform keeps, and says there is
// none when there is none. HOME is a temp directory: the real one is not read.
func TestInstalledCommandReadsTheDefinitionFile(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the definition is a file only under launchd and systemd")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvName, "work.elk.rein.test")
	m, err := New(Config{Home: filepath.Join(home, ".rein"), Executable: "/somewhere/else/rein"})
	if errors.Is(err, ErrNoManager) {
		t.Skip("no service manager on this machine")
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.InstalledCommand(); !errors.Is(err, ErrNoDefinition) {
		t.Fatalf("with nothing installed: err = %v, want ErrNoDefinition", err)
	}

	name, want := "elk-app.plist", "/Applications/Elk.app/Contents/Helpers/rein"
	if runtime.GOOS == "linux" {
		name, want = "standalone.service", "/home/dev/my tools/rein"
	}
	path := m.DefinitionPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, fixture(t, name), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := m.InstalledCommand()
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != want {
		t.Errorf("program = %q, want the definition's %q", got[0], want)
	}
	if got[0] == m.Executable() {
		t.Error("the installed command is the asking binary's, not the definition's")
	}
}

func TestInstalledCommandOnWindowsAsksTheServiceManager(t *testing.T) {
	m := &Manager{name: "work.elk.rein.test"}
	old := scQueryConfig
	t.Cleanup(func() { scQueryConfig = old })

	var asked string
	scQueryConfig = func(name string) ([]byte, error) {
		asked = name
		return fixture(t, "sc-qc.txt"), nil
	}
	got, err := m.installedCommand("windows")
	if err != nil {
		t.Fatal(err)
	}
	if asked != "work.elk.rein.test" {
		t.Errorf("asked about %q, want this service's name", asked)
	}
	if got[0] != `C:\Program Files\Rein\rein.exe` {
		t.Errorf("program = %q", got[0])
	}

	scQueryConfig = func(string) ([]byte, error) { return []byte("FAILED 1060"), errors.New("exit status 1060") }
	if _, err := m.installedCommand("windows"); !errors.Is(err, ErrNoDefinition) {
		t.Errorf("for a service that does not exist: err = %v, want ErrNoDefinition", err)
	}
}

func TestUpgradeNoticeNamesTheCopyThatUpgradesTheService(t *testing.T) {
	const app = "/Applications/Elk.app/Contents/Helpers/rein"
	const standalone = "/Users/dev/.local/bin/rein"

	t.Run("same copy, no notice", func(t *testing.T) {
		if got := UpgradeNotice(standalone, standalone); got != "" {
			t.Errorf("notice = %q, want none", got)
		}
	})
	t.Run("the service runs the Elk app's copy", func(t *testing.T) {
		got := UpgradeNotice(app, standalone)
		for _, want := range []string{"the Elk app's copy", "updating the Elk app upgrades the service", standalone} {
			if !strings.Contains(got, want) {
				t.Errorf("notice %q does not say %q", got, want)
			}
		}
		if strings.Contains(got, "\n") {
			t.Errorf("notice is more than one line: %q", got)
		}
	})
	t.Run("the service runs a standalone copy", func(t *testing.T) {
		got := UpgradeNotice(standalone, app)
		for _, want := range []string{"a standalone copy of Rein at " + standalone, "upgrading that standalone copy upgrades the service"} {
			if !strings.Contains(got, want) {
				t.Errorf("notice %q does not say %q", got, want)
			}
		}
		if strings.Contains(got, "\n") {
			t.Errorf("notice is more than one line: %q", got)
		}
	})
	t.Run("a link to the same file is the same copy", func(t *testing.T) {
		dir := t.TempDir()
		real := filepath.Join(dir, "rein-real")
		if err := os.WriteFile(real, []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "rein")
		if err := os.Symlink(real, link); err != nil {
			t.Skip("no symlinks here:", err)
		}
		if got := UpgradeNotice(link, real); got != "" {
			t.Errorf("notice = %q, want none for a link to the same file", got)
		}
	})
}

func TestIsElkAppCopy(t *testing.T) {
	for path, want := range map[string]bool{
		"/Applications/Elk.app/Contents/Helpers/rein":     true,
		"/Users/dev/Applications/Elk.app/Contents/x/rein": true,
		"/Users/dev/.local/bin/rein":                      false,
		"/opt/Elk.application/rein":                       false,
		`C:\Program Files\Rein\rein.exe`:                  false,
	} {
		if got := IsElkAppCopy(path); got != want {
			t.Errorf("IsElkAppCopy(%q) = %v, want %v", path, got, want)
		}
	}
}
