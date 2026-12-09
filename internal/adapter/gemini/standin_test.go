package gemini

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A stand-in for Gemini CLI that runs on every platform Rein's CI
// covers, Windows included: the test binary itself, copied into a folder
// under the program's name. TestMain sees the name and plays the program
// instead of running the tests. What it does is in standin.json beside it, and
// what it saw it writes beside it too.

// standinConfig is what the stand-in replays.
type standinConfig struct {
	Fixture string `json:"fixture"` // a file of stream-json lines to print
	Exit    int    `json:"exit"`
	Stderr  string `json:"stderr"`  // printed before the fixture
	Hang    bool   `json:"hang"`    // after stderr, wait to be killed
	Version string `json:"version"` // what --version prints
	Rec     string `json:"rec"`     // where to record what it saw
}

// standinRecord is what the stand-in saw.
type standinRecord struct {
	Args  []string `json:"args"`
	Env   []string `json:"env"`
	Stdin string   `json:"stdin"`
	Dir   string   `json:"dir"`
}

func TestMain(m *testing.M) {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if name == Binary {
		os.Exit(runStandin())
	}
	if fix := os.Getenv("REIN_GEMINI_ACP_PLAY"); fix != "" {
		os.Exit(playACP(fix, os.Getenv("REIN_GEMINI_ACP_REC")))
	}
	if err := hidePersonsSetUp(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

// hidePersonsSetUp keeps the unit tests from ever reading the Gemini CLI set
// up on the machine running them: HOME (where ~/.gemini and its key live)
// becomes an empty folder for the whole test binary.
func hidePersonsSetUp() error {
	home, err := os.MkdirTemp("", "rein-gemini-test-home-")
	if err != nil {
		return err
	}
	for _, k := range []string{"HOME", "USERPROFILE"} {
		os.Setenv(k, home)
	}
	os.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	// Nor this machine's Gemini CLI system settings.
	systemSettingsPath = filepath.Join(home, "no-system-settings.json")
	return nil
}

func runStandin() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 90
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "standin.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 91
	}
	var c standinConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 92
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println(c.Version)
		appendFile(filepath.Join(c.Rec, "versions"), "asked\n")
		return 0
	}
	in, _ := io.ReadAll(os.Stdin)
	wd, _ := os.Getwd()
	rec, _ := json.Marshal(standinRecord{Args: os.Args[1:], Env: os.Environ(), Stdin: string(in), Dir: wd})
	_ = os.WriteFile(filepath.Join(c.Rec, "run.json"), rec, 0o600)
	if c.Stderr != "" {
		fmt.Fprintln(os.Stderr, c.Stderr)
	}
	if c.Hang {
		time.Sleep(60 * time.Second)
		return 0
	}
	if c.Fixture != "" {
		b, err := os.ReadFile(c.Fixture)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 93
		}
		_, _ = os.Stdout.Write(b)
	}
	return c.Exit
}

func appendFile(path, s string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(s)
}

// standin installs the stand-in as program (Binary) and returns
// its path and the folder it records into.
func standin(t *testing.T, program string, c standinConfig) (bin, rec string) {
	t.Helper()
	dir := t.TempDir()
	rec = filepath.Join(dir, "rec")
	must(t, os.MkdirAll(rec, 0o700))
	self, err := os.Executable()
	must(t, err)
	bin = filepath.Join(dir, program)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	b, err := os.ReadFile(self)
	must(t, err)
	must(t, os.WriteFile(bin, b, 0o755))
	if c.Fixture != "" && !filepath.IsAbs(c.Fixture) {
		c.Fixture, err = filepath.Abs(filepath.Join("testdata", c.Fixture))
		must(t, err)
	}
	if c.Version == "" {
		c.Version = "1.5.5"
	}
	c.Rec = rec
	blob, err := json.Marshal(c)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "standin.json"), blob, 0o600))
	return bin, rec
}

func readRecord(t *testing.T, rec string) standinRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(rec, "run.json"))
	if err != nil {
		t.Fatalf("the stand-in never ran: %v", err)
	}
	var r standinRecord
	must(t, json.Unmarshal(raw, &r))
	return r
}

func envValue(env []string, name string) (string, int) {
	var v string
	n := 0
	for _, kv := range env {
		k, val, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, name) {
			v = val
			n++
		}
	}
	return v, n
}

func readRecordErr(rec string) (standinRecord, error) {
	var r standinRecord
	raw, err := os.ReadFile(filepath.Join(rec, "run.json"))
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(raw, &r)
}

// playACP plays a recorded ACP session (testdata/acp-*.jsonl) as Gemini CLI,
// against whatever client is on stdin: each recorded client frame is waited
// for (by method; a reply by its having no method), and each agent frame
// after it is sent, its reply re-addressed to the id the client actually used.
// Every line the client sent is appended to rec/stdin.
func playACP(fixture, rec string) int {
	raw, err := os.ReadFile(fixture)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 94
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	ids := map[string]json.RawMessage{} // recorded id -> the client's
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var f struct {
			Dir   string
			Frame map[string]json.RawMessage
		}
		if json.Unmarshal([]byte(l), &f) != nil {
			return 95
		}
		if f.Dir == "out" {
			for {
				if !in.Scan() {
					return 0 // the client closed: it is done
				}
				appendFile(filepath.Join(rec, "stdin"), in.Text()+"\n")
				var m map[string]json.RawMessage
				_ = json.Unmarshal(in.Bytes(), &m)
				if string(m["method"]) == string(f.Frame["method"]) {
					if id, ok := f.Frame["id"]; ok && f.Frame["method"] != nil {
						ids[string(id)] = m["id"]
					}
					break
				}
			}
			continue
		}
		if id, ok := f.Frame["id"]; ok && f.Frame["method"] == nil {
			f.Frame["id"] = ids[string(id)]
		}
		b, _ := json.Marshal(f.Frame)
		fmt.Println(string(b))
	}
	for in.Scan() { // wait for the client to close
		appendFile(filepath.Join(rec, "stdin"), in.Text()+"\n")
	}
	return 0
}
