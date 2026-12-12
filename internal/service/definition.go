package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"
)

// This file reads the installed service definition back, which is the only
// honest answer to "which copy of Rein does the service run?".
//
// [Manager.Command] cannot answer it: it is built from the binary that is
// asking. On a Mac where the Elk app installed the service, a standalone
// `rein service status` used to print its own path as the service's command
// (ark:rein#241). Someone then upgraded that copy and waited for a daemon
// that watches the other one.

// ErrNoDefinition means there is no installed definition to read: nothing is
// installed, or this platform keeps none Rein knows how to read.
var ErrNoDefinition = errors.New("service: no installed definition")

// scQueryConfig asks the Windows service manager for a service's
// configuration. A variable so the tests can answer without a Windows machine.
var scQueryConfig = func(name string) ([]byte, error) {
	return exec.Command("sc.exe", "qc", name).CombinedOutput()
}

// InstalledCommand is the command line the installed definition runs, program
// first: the plist's ProgramArguments on macOS, the unit's ExecStart under
// systemd, the service's binary path on Windows. It is [ErrNoDefinition] when
// nothing is installed.
func (m *Manager) InstalledCommand() ([]string, error) {
	return m.installedCommand(runtime.GOOS)
}

func (m *Manager) installedCommand(goos string) ([]string, error) {
	switch goos {
	case "darwin", "linux":
		path := m.definitionPath()
		if path == "" {
			return nil, ErrNoDefinition
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoDefinition
		}
		if err != nil {
			return nil, fmt.Errorf("service: read %s: %w", path, err)
		}
		if goos == "darwin" {
			return ParseLaunchdPlist(data)
		}
		return ParseSystemdUnit(data)
	case "windows":
		out, err := scQueryConfig(m.name)
		if err != nil {
			// sc.exe exits non-zero for a service that does not exist (1060)
			// and for one it may not read. Either way there is nothing to
			// print.
			return nil, ErrNoDefinition
		}
		return ParseWindowsServiceConfig(out)
	default:
		return nil, ErrNoDefinition
	}
}

// LogonTaskCommand is the command line the Windows sign-in task runs
// ([LogonTaskName]), program first, with the `conhost.exe --headless` it is
// wrapped in taken off.
func LogonTaskCommand() ([]string, error) {
	if runtime.GOOS != "windows" {
		return nil, ErrNoDefinition
	}
	out, err := schtasks("/Query", "/TN", LogonTaskName, "/XML")
	if err != nil {
		return nil, ErrNoDefinition
	}
	return ParseLogonTaskXML(out)
}

// ParseLaunchdPlist reads the command line out of a launchd property list:
// `ProgramArguments`, or `Program` alone when the job has no arguments.
func ParseLaunchdPlist(data []byte) ([]string, error) {
	if bytes.HasPrefix(data, []byte("bplist")) {
		return nil, errors.New("service: the launchd plist is in binary form; `plutil -convert xml1` makes it readable")
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	depth := 0
	key := ""
	program := ""
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("service: read the launchd plist: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			// Only the job's own dictionary: <plist><dict><key>, depth 3. A
			// key of the same name nested deeper is somebody else's.
			if depth != 3 {
				continue
			}
			if t.Name.Local == "key" {
				if err := d.DecodeElement(&key, &t); err != nil {
					return nil, fmt.Errorf("service: read the launchd plist: %w", err)
				}
				key = strings.TrimSpace(key)
				depth--
				continue
			}
			switch {
			case key == "ProgramArguments" && t.Name.Local == "array":
				var arr struct {
					Strings []string `xml:"string"`
				}
				if err := d.DecodeElement(&arr, &t); err != nil {
					return nil, fmt.Errorf("service: read the launchd plist: %w", err)
				}
				depth--
				if len(arr.Strings) > 0 && arr.Strings[0] != "" {
					return arr.Strings, nil
				}
			case key == "Program" && t.Name.Local == "string":
				if err := d.DecodeElement(&program, &t); err != nil {
					return nil, fmt.Errorf("service: read the launchd plist: %w", err)
				}
				depth--
			}
			key = ""
		case xml.EndElement:
			depth--
		}
	}
	if program != "" {
		return []string{program}, nil
	}
	return nil, errors.New("service: the launchd plist names no program (no ProgramArguments)")
}

// ParseSystemdUnit reads the command line out of a systemd unit: the
// `ExecStart=` of its `[Service]` section, unquoted the way systemd does it.
func ParseSystemdUnit(data []byte) ([]string, error) {
	var (
		inService bool
		value     string
		found     bool
		cont      string
	)
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if cont != "" {
			line = cont + " " + line
			cont = ""
		} else if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasSuffix(line, `\`) {
			cont = strings.TrimSuffix(line, `\`)
			continue
		}
		if strings.HasPrefix(line, "[") {
			inService = line == "[Service]"
			continue
		}
		if !inService {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "ExecStart" {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			// An empty assignment resets the list: a drop-in's way of
			// replacing the command rather than adding one.
			found, value = false, ""
			continue
		}
		if !found {
			found, value = true, v
		}
	}
	if !found {
		return nil, errors.New("service: the systemd unit has no ExecStart")
	}
	// systemd's own prefixes: "-" ignore failure, "@" argv[0] override, and
	// the privilege ones. None is part of the path.
	value = strings.TrimLeft(value, "-@:+!")
	argv, err := splitSystemdCommand(value)
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("service: the systemd unit's ExecStart names no program")
	}
	return argv, nil
}

// splitSystemdCommand splits a command line the way systemd.service(5)
// describes: whitespace separates, single and double quotes group, and C
// escapes apply (`\x20` is how the installer writes a space in the path).
func splitSystemdCommand(s string) ([]string, error) {
	var (
		out   []string
		cur   strings.Builder
		open  bool // a word has started, even if it is empty ("")
		quote byte
	)
	flush := func() {
		if open {
			out = append(out, cur.String())
			cur.Reset()
			open = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && quote != '\'' && i+1 < len(s):
			open = true
			i++
			switch s[i] {
			case 'x':
				if i+2 < len(s) {
					if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
						cur.WriteByte(byte(n))
						i += 2
						continue
					}
				}
				cur.WriteString(`\x`)
			case 'n':
				cur.WriteByte('\n')
			case 't':
				cur.WriteByte('\t')
			case 's':
				cur.WriteByte(' ')
			default:
				// \\, \", \' and anything unrecognised: the character itself.
				cur.WriteByte(s[i])
			}
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote, open = c, true
		case c == ' ' || c == '\t':
			flush()
		default:
			open = true
			cur.WriteByte(c)
		}
	}
	if quote != 0 {
		return nil, errors.New("service: the systemd unit's ExecStart has an unclosed quote")
	}
	flush()
	return out, nil
}

// ParseWindowsServiceConfig reads the command line out of `sc.exe qc <name>`:
// its BINARY_PATH_NAME row, which is the service's image path and arguments.
func ParseWindowsServiceConfig(out []byte) ([]string, error) {
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(k) != "BINARY_PATH_NAME" {
			continue
		}
		argv := splitWindowsCommand(strings.TrimSpace(v))
		if len(argv) == 0 || argv[0] == "" {
			break
		}
		return argv, nil
	}
	return nil, errors.New("service: the Windows service configuration names no program (no BINARY_PATH_NAME)")
}

// ParseLogonTaskXML reads the command line out of a Scheduled Task's XML
// (`schtasks /Query /XML`): its first Exec action. Rein's own task runs
// through `conhost.exe --headless` ([LogonTaskXML]); that wrapper is taken
// off, because the question is which Rein runs, not which console host.
func ParseLogonTaskXML(data []byte) ([]string, error) {
	// A task exported to a file is UTF-16 with a byte-order mark; printed to
	// a console it is already single-byte, but still says UTF-16 in its
	// declaration.
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
		data = fromUTF16LE(data[2:])
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	var task struct {
		Actions struct {
			Exec []struct {
				Command   string `xml:"Command"`
				Arguments string `xml:"Arguments"`
			} `xml:"Exec"`
		} `xml:"Actions"`
	}
	if err := d.Decode(&task); err != nil {
		return nil, fmt.Errorf("service: read the sign-in task: %w", err)
	}
	if len(task.Actions.Exec) == 0 || strings.TrimSpace(task.Actions.Exec[0].Command) == "" {
		return nil, errors.New("service: the sign-in task runs no program")
	}
	action := task.Actions.Exec[0]
	command := strings.Trim(strings.TrimSpace(action.Command), `"`)
	args := splitWindowsCommand(action.Arguments)
	if strings.EqualFold(windowsBase(command), "conhost.exe") && len(args) >= 2 && args[0] == "--headless" {
		return args[1:], nil
	}
	return append([]string{command}, args...), nil
}

// splitWindowsCommand splits a Windows command line: spaces separate, double
// quotes group, `\"` is a quote. Backslashes are otherwise literal, because
// they are the path separator.
func splitWindowsCommand(s string) []string {
	var (
		out    []string
		cur    strings.Builder
		open   bool
		quoted bool
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && s[i+1] == '"':
			cur.WriteByte('"')
			open = true
			i++
		case c == '"':
			quoted = !quoted
			open = true
		case (c == ' ' || c == '\t') && !quoted:
			if open {
				out = append(out, cur.String())
				cur.Reset()
				open = false
			}
		default:
			cur.WriteByte(c)
			open = true
		}
	}
	if open {
		out = append(out, cur.String())
	}
	return out
}

// windowsBase is the last element of a Windows path, whatever OS is reading
// it. filepath.Base on a Mac does not split on a backslash.
func windowsBase(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func fromUTF16LE(b []byte) []byte {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
	}
	return []byte(string(utf16.Decode(u)))
}

// IsElkAppCopy reports whether exe is the copy of Rein the Elk app carries
// inside its own bundle (`/Applications/Elk.app/Contents/Helpers/rein`). That
// copy is replaced by updating the app, never by installing Rein.
func IsElkAppCopy(exe string) bool {
	for _, part := range strings.FieldsFunc(exe, func(r rune) bool { return r == '/' || r == '\\' }) {
		if strings.EqualFold(part, "Elk.app") {
			return true
		}
	}
	return false
}

// SameExecutable reports whether two paths name one file: equal once cleaned
// and with links resolved, or the same file on disk. Windows paths compare
// without regard to case.
func SameExecutable(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, rb := resolvePath(a), resolvePath(b)
	if ra == rb || (runtime.GOOS == "windows" && strings.EqualFold(ra, rb)) {
		return true
	}
	ia, errA := os.Stat(ra)
	ib, errB := os.Stat(rb)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

func resolvePath(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// UpgradeNotice is the one line `rein service status` adds when the service
// runs a different copy of Rein from the one that was asked. It names the
// copy whose upgrade the service will actually take. Empty when they are the
// same copy.
func UpgradeNotice(serviceExe, thisExe string) string {
	if serviceExe == "" || thisExe == "" || SameExecutable(serviceExe, thisExe) {
		return ""
	}
	if IsElkAppCopy(serviceExe) {
		return fmt.Sprintf("the service runs the Elk app's copy of Rein, not this one (%s): updating the Elk app upgrades the service, upgrading this copy does not.", thisExe)
	}
	return fmt.Sprintf("the service runs a standalone copy of Rein at %s, not this one (%s): upgrading that standalone copy upgrades the service, upgrading this copy does not.", serviceExe, thisExe)
}

// ThisExecutable is the binary that is running now, with links resolved: the
// other half of [UpgradeNotice].
func ThisExecutable() (string, error) { return currentExecutable() }
