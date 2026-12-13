// Package askpolicy is a live build's ask policy: which tool calls run free
// and which ask the person first, and of those which may run unasked on
// autonomy auto. Claude Code and OpenCode sessions both answer through it.
package askpolicy

import (
	"encoding/json"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"
)

// The ask policy for a live session (an Elk V2 build), in the spec's words:
// "Elk works freely inside the build's folder and asks only before something
// leaves it: installs, network calls, pushes, and deletes of files that
// existed before the build."
//
// It fails closed. A short list of local commands that read, build or test
// inside the worktree runs free; edits and writes inside it run free; every
// other call asks, with the kind that fits best and `unknown` when none
// does. `network` and `install` are only what the policy positively read as
// one (a build on autonomy auto lets those run unasked), never its default. Known gap: go and swift builds may fetch modules they have not
// cached, which is network the policy lets through as a build. A shell command the policy cannot read (a nested shell, a
// substitution, a group, a wrapper, a redirect to a file, more than one line)
// asks.

// Ask kinds, PermissionRequest.Kind.
const (
	Install = "install"
	Network = "network"
	// Unknown is what the policy cannot read or place: it always asks.
	Unknown = "unknown"
	// Upload sends data from this Mac to a server: never run unasked.
	Upload  = "upload"
	Push    = "push"
	Delete  = "delete"
	Outside = "outside"
)

// freeTools never ask: they read, plan or keep track, and touch nothing.
var freeTools = map[string]bool{
	"Read": true, "Glob": true, "Grep": true, "LS": true, "NotebookRead": true,
	"TodoWrite": true, "Task": true, "Agent": true, "BashOutput": true, "KillShell": true,
	"KillBash": true, "ExitPlanMode": true, "Skill": true,
}

// buildElkTools are a build's Elk tools, through its own connector (the
// server named elk, allow-listed and stamped with the build's run): marking a
// task finished, handing work to the Assistant, saying which step the build
// is on, asking the person a question and the reads (search_elk, read_task,
// read_capture, read_wiki, suite_history, and list_actions on a v1 endpoint)
// leave nothing to ask about.
// run_checks starts CI, so it asks (and is not on a build's allow-list).
// Every other tool of that server, or of any other, still asks.
var buildElkTools = map[string]bool{"mcp__elk__finish_build_task": true, "mcp__elk__send_to_assistant": true,
	"mcp__elk__set_build_steps": true, "mcp__elk__ask_person": true,
	"mcp__elk__search_elk": true, "mcp__elk__read_task": true, "mcp__elk__read_capture": true,
	"mcp__elk__read_wiki": true, "mcp__elk__suite_history": true, "mcp__elk__list_actions": true,
	"mcp__elk__save_screenshot": true}

// FileTools write the file their input names.
var FileTools = map[string]string{
	"Edit": "file_path", "Write": "file_path", "MultiEdit": "file_path", "NotebookEdit": "notebook_path",
}

// Policy is one session's policy. It keeps the Bash tool's working
// directory, which carries from one call to the next.
type Policy struct {
	worktree string // resolved through symlinks
	cwd      string
	// atBase reports whether a worktree-relative, slash-separated path was
	// tracked at the build's base commit, or is a directory something
	// tracked there lies under.
	atBase func(string) bool
	// uncertainCwd: a cd this policy cannot follow has run in the session,
	// so cwd may not be the shell's; nothing is unattended after it.
	uncertainCwd bool
	// gitRemotes are the worktree's remotes, nil until read.
	gitRemotes map[string]bool
	// sends: the last call classified may send work or data off this Mac,
	// a push or an upload in any part of it (mayLeave). A sandboxed build on
	// auto asks the person for these alone; the rank keeps only the top kind.
	sends bool
}

// New is one session's policy for the worktree; atBase is [TrackedAt]'s.
func New(worktree string, atBase func(string) bool) *Policy {
	wt := resolvePath(filepath.Clean(worktree))
	return &Policy{worktree: wt, cwd: wt, atBase: atBase}
}

// classify is one call against a fresh policy, for a session's first call
// and for tests.
func classify(tool string, input json.RawMessage, worktree string, atBase func(string) bool) (kind string, ask bool) {
	kind, ask, _ = New(worktree, atBase).Classify(tool, input)
	return kind, ask
}

// Sends reports whether the last call classified may send work or data off
// this Mac.
func (p *Policy) Sends() bool { return p.sends }

// Classify says whether a tool call asks the builder first, and what kind of
// ask it is. A free Bash call moves the policy's directory at once; an asked
// one returns the directory it would leave the shell in, for [Policy.Allowed]
// once the builder lets it run.
func (p *Policy) Classify(tool string, input json.RawMessage) (kind string, ask bool, after string) {
	p.sends = false
	switch {
	case freeTools[tool] || buildElkTools[tool]:
		return "", false, ""
	case tool == "WebFetch" || tool == "WebSearch":
		return Network, true, ""
	case FileTools[tool] != "":
		var in map[string]any
		_ = json.Unmarshal(input, &in)
		f, _ := in[FileTools[tool]].(string)
		if k := p.write(p.cwd, f); k != "" {
			return k, true, ""
		}
		return "", false, ""
	case tool == "Bash":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(input, &in)
		kind, after := p.command(in.Command)
		p.sends = p.sends || mayLeave(in.Command, kind != Unknown)
		if kind == "" {
			p.cwd = after
			return "", false, ""
		}
		return kind, true, after
	}
	return Unknown, true, ""
}

// Allowed applies an asked call's directory (from classify), now that the
// builder let it run.
func (p *Policy) Allowed(after string) {
	if after != "" {
		p.cwd = after
	}
}

// write is the policy for a file a call writes: free inside the worktree,
// except Claude Code's own settings, which decide what runs unasked.
func (p *Policy) write(cwd, f string) string {
	f, ok := unquote(f)
	if !ok || unplaceable(f) {
		return Outside
	}
	rel, in := p.inside(cwd, f)
	if !in || guarded(rel) {
		return Outside
	}
	return ""
}

// guarded are the worktree's own files that decide what runs unasked:
// Claude Code's settings, Codex's project folder (its config, rules and
// hooks), and git's records (hooks, config).
func guarded(rel string) bool {
	// Case is folded on every system: a .GIT folder is the repository on a
	// Mac, and asking for one elsewhere costs nothing.
	r := strings.ToLower(rel)
	return isClaudeSettings(rel) || r == ".git" || strings.HasPrefix(r, ".git/") ||
		r == ".codex" || strings.HasPrefix(r, ".codex/")
}

func isClaudeSettings(rel string) bool {
	rel = strings.ToLower(rel)
	return strings.HasPrefix(rel, ".claude/settings") && strings.HasSuffix(rel, ".json")
}

// foldCase is a path as the file system compares it: case-insensitively on
// macOS.
func foldCase(p string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

// resolvePath follows symlinks in the part of p that exists, so a link that
// leads out of the worktree is seen for where it goes.
func resolvePath(p string) string {
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		if fi, err := os.Lstat(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			// A link whose target is not there: a write through it lands
			// wherever it points, so it is never inside.
			return string(filepath.Separator) + "\x00dangling-symlink"
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// inside resolves f against cwd and says whether it is inside the worktree,
// with its worktree-relative, slash-separated path.
func (p *Policy) inside(cwd, f string) (string, bool) {
	if f == "" {
		return "", false
	}
	if !filepath.IsAbs(f) {
		f = filepath.Join(cwd, f)
	}
	f = resolvePath(filepath.Clean(f))
	rel, err := filepath.Rel(foldCase(p.worktree), foldCase(f))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return ".", true
	}
	// The relative path in the case it was written, for atBase.
	return filepath.ToSlash(f[len(f)-len(rel):]), true
}

// Ask precedence when one command holds several: the kind a person most
// needs to hear about wins.
// Unknown outranks install and network, so `npm install && sudo x` still
// asks on autonomy auto.
var askRank = map[string]int{Push: 7, Delete: 6, Outside: 5, Unknown: 4, Upload: 3, Install: 2,
	Network: 1}

// command applies the policy to a shell command, segment by segment (split on
// &&, ||, ;, | and &). Any segment that asks makes the whole command ask. It
// also returns the directory the shell is left in: a cd counts for what
// follows only across && and ;, never from a pipe, the background or ||,
// where it runs in a subshell or may not have run.
func (p *Policy) command(cmd string) (kind, cwd string) {
	cwd = p.cwd
	cmd = strings.TrimSpace(stripQuotedHeredocs(cmd))
	if cmd == "" {
		return "", cwd
	}
	if strings.ContainsAny(cmd, "`\n(){}") || strings.Contains(cmd, "$(") || oddSpace(cmd) {
		return Unknown, cwd
	}
	// A stream sent to another stream writes no file. `&>` (both streams
	// to a file) is one write, read as `>`, before & splits the command.
	for _, dup := range []string{"2>&1", "1>&2", ">&2", ">&1"} {
		cmd = strings.ReplaceAll(cmd, dup, " ")
	}
	cmd = strings.ReplaceAll(strings.ReplaceAll(cmd, "&>", " >"), ">|", ">")
	best := ""
	for _, part := range splitCommand(cmd) {
		segCwd := cwd
		k := p.segment(part.text, &segCwd)
		if part.sep == ";" && segCwd != cwd {
			// A cd into a folder that is not there fails, and what follows
			// a `;` runs where the shell was, not where the policy would
			// place it (`cd ghost ; rm -rf src`).
			if fi, err := os.Stat(segCwd); err != nil || !fi.IsDir() {
				k = Unknown
			}
		}
		if part.sep == "" || part.sep == "&&" || part.sep == ";" {
			cwd = segCwd
		}
		if askRank[k] > askRank[best] {
			best = k
		}
		p.sends = p.sends || k == Push || k == Upload
	}
	return best, cwd
}

// commandPart is one segment of a command and the separator after it, ""
// for the last.
type commandPart struct{ text, sep string }

func splitCommand(cmd string) []commandPart {
	var out []commandPart
	start := 0
	for i := 0; i < len(cmd); i++ {
		sep := ""
		switch {
		case strings.HasPrefix(cmd[i:], "&&"), strings.HasPrefix(cmd[i:], "||"):
			sep = cmd[i : i+2]
		case cmd[i] == ';' || cmd[i] == '|' || cmd[i] == '&':
			sep = cmd[i : i+1]
		}
		if sep != "" {
			out = append(out, commandPart{cmd[start:i], sep})
			i += len(sep) - 1
			start = i + 1
		}
	}
	return append(out, commandPart{cmd[start:], ""})
}

// unquote strips one pair of matching quotes around a whole word. ok is
// false for a word still holding a quote or an escape, which the policy
// cannot read.
func unquote(w string) (string, bool) {
	if len(w) >= 2 && (w[0] == '"' || w[0] == '\'') && w[len(w)-1] == w[0] {
		w = w[1 : len(w)-1]
	}
	return w, !strings.ContainsAny(w, `"'\`)
}

// oddSpace reports whitespace or a control character other than a space or
// tab: the policy would split on it (NBSP, NEL) or a shell would read it
// otherwise (CR, VT, FF), so the two disagree on the words.
func oddSpace(cmd string) bool {
	for _, r := range cmd {
		if r != ' ' && r != '\t' && (unicode.IsSpace(r) || unicode.IsControl(r)) {
			return true
		}
	}
	return false
}

var quoteStripper = strings.NewReplacer(`"`, "", "'", "", `\`, "")

// clustered reports a short-option cluster that holds one of letters past
// its first (`sort -uo x`, `uniq -cf 1`): a value-taking option the policy
// cannot place.
func clustered(args []string, letters string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if len(a) > 2 && a[0] == '-' && a[1] != '-' && !strings.ContainsRune(letters, rune(a[1])) &&
			strings.ContainsAny(a[2:], letters) {
			return true
		}
	}
	return false
}

// systemDirs are where a program named by full path is still the program its
// base name says. Anywhere else (./ls, bin/ls) it is the repository's own.
var systemDirs = map[string]bool{"/bin": true, "/usr/bin": true, "/usr/local/bin": true, "/opt/homebrew/bin": true}

// commandName is the program a word names: unquoted and unescaped (`"git"`
// and `\git` are git), and its base name only in a system folder
// (`/usr/bin/git` is git; `./git` is not).
func commandName(w string) string {
	w, _ = unquote(strings.TrimPrefix(w, `\`))
	w = strings.TrimPrefix(w, `\`)
	if strings.Contains(w, "/") {
		if systemDirs[path.Dir(w)] {
			return path.Base(w)
		}
		return "\x00" + w // matches no list: asks
	}
	return w
}

// readOnly read and print, inside or out: reading is free.
var readOnly = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "grep": true, "wc": true,
	"echo": true, "pwd": true, "which": true, "diff": true, "file": true,
	"stat": true, "printf": true, "true": true, "false": true, "date": true,
	"basename": true, "dirname": true, "realpath": true, "jq": true,
}

var installCommands = map[string]map[string]bool{
	"npm":   {"install": true, "i": true, "add": true, "ci": true},
	"pnpm":  {"add": true, "install": true, "i": true},
	"yarn":  {"add": true, "install": true, "": true},
	"bun":   {"add": true, "install": true, "i": true},
	"pip":   {"install": true},
	"pip3":  {"install": true},
	"brew":  {"install": true},
	"cargo": {"add": true, "install": true},
	"go":    {"get": true, "install": true},
	"gem":   {"install": true},
}

// fetcher is a command that only fetches a URL, with every flag a build
// passes it listed. A flag not listed (a config file, a cookie jar, a proxy,
// a recursive download) may write or reach somewhere the policy cannot
// place, and asks. ssh, scp, rsync and the rest run commands or copy files
// somewhere else, and always ask.
type fetcher struct {
	bare   string          // short flags that take no value, as letters (`-sSL`)
	long   map[string]bool // long flags that take no value
	value  map[string]bool // flags whose value is data, a header, a method or a time
	out    map[string]bool // flags whose value is the file written
	send   map[string]bool // flags that send data to the server (an upload)
	dir    map[string]bool // flags whose value is the folder written into
	writes bool            // with no output flag, writes a file in its directory
}

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

var fetchers = map[string]fetcher{
	"curl": {bare: "sSfLiIvk",
		long: set("--silent", "--show-error", "--fail", "--location", "--include", "--head", "--verbose",
			"--insecure", "--compressed"),
		value: set("-X", "--request", "-H", "--header", "-m", "--max-time", "--connect-timeout", "-w", "--write-out",
			"-A", "--user-agent", "--retry", "-u", "--user", "-e", "--referer"),
		out: set("-o", "--output"),
		send: set("-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--json", "-F", "--form",
			"-T", "--upload-file")},
	"wget": {bare: "q", long: set("--quiet"), value: set("-T", "--timeout", "-t", "--tries"),
		out: set("-O", "--output-document"), send: set("--post-data", "--post-file", "--body-file"),
		dir: set("-P", "--directory-prefix"), writes: true},
}

// localHosts are this Mac: a request only to them is not network.
var localHosts = set("localhost", "127.0.0.1", "::1", "0.0.0.0")

// fetch is a fetcher's command: free when every URL is on this Mac, network
// when one is not (upload when it also sends data), and at least what its
// output file asks.
func (p *Policy) fetch(f fetcher, args []string, cwd string) string {
	kind, urls, wrote, sends, remote := "", 0, false, false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		flag, val, inline := strings.Cut(a, "=")
		switch {
		case f.out[flag] || f.value[flag] || f.send[flag] || f.dir[flag]:
			if !inline {
				if i+1 == len(args) {
					return Unknown
				}
				i++
				val = args[i]
			}
			switch {
			case f.out[flag]:
				kind, wrote = rankier(kind, p.fetchWrite(cwd, val)), true
			case f.dir[flag]:
				if filepath.IsAbs(val) {
					cwd = val
				} else {
					cwd = filepath.Join(cwd, val)
				}
			}
			// A header read from a file (`-H @file`, `-H "@-"`) sends it.
			sends = sends || f.send[flag] ||
				(flag == "-H" || flag == "--header") && strings.HasPrefix(quoteStripper.Replace(val), "@")
		case f.long[a]:
		case len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.Trim(a[1:], f.bare) == "":
		case strings.HasPrefix(a, "-"):
			return Unknown
		default:
			host, ok := urlHost(a)
			if !ok {
				return Unknown
			}
			urls++
			if !localHosts[host] {
				remote = true
			}
		}
	}
	if urls == 0 {
		return Unknown
	}
	switch {
	case remote && sends:
		kind = rankier(kind, Upload)
	case remote:
		kind = rankier(kind, Network)
	}
	if f.writes && !wrote {
		kind = rankier(kind, p.fetchWrite(cwd, "index.html"))
	}
	return kind
}

// fetchWrite is a download's file: a write like any other, and outside when
// it lands in a .claude or .git folder anywhere in the worktree, whose files decide what
// runs unasked.
func (p *Policy) fetchWrite(cwd, f string) string {
	if k := p.write(cwd, f); k != "" {
		return k
	}
	if rel, in := p.inside(cwd, f); in {
		for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/") {
			if part == ".claude" || part == ".git" {
				return Outside
			}
		}
	}
	return ""
}

// urlHost is the host an http(s) URL names, as curl reads one with no
// scheme. A URL it cannot read (a glob, a variable, another scheme) is not ok.
func urlHost(raw string) (string, bool) {
	raw, ok := unquote(raw)
	if !ok || strings.ContainsAny(raw, "{}$`*") {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", false
	}
	return strings.ToLower(u.Hostname()), true
}

// unreadable are commands whose real work is another command, and the
// shell's keywords: a compound command is read as a whole or not at all.
var unreadable = map[string]bool{
	"bash": true, "sh": true, "zsh": true, "fish": true, "eval": true, "source": true, ".": true,
	"sudo": true, "env": true, "xargs": true, "nohup": true, "exec": true, "command": true, "time": true,
	"doas": true, "su": true, "timeout": true, "nice": true, "caffeinate": true,
	"if": true, "then": true, "else": true, "elif": true, "fi": true, "for": true, "while": true,
	"until": true, "do": true, "done": true, "case": true, "esac": true, "function": true, "select": true,
}

// freeTargets are make targets that build or test.
var freeTargets = map[string]bool{"test": true, "build": true, "all": true, "check": true, "lint": true}

// freeScripts are package scripts that build, test or check.
var freeScripts = map[string]bool{"test": true, "build": true, "lint": true, "typecheck": true,
	"check": true, "format": true, "dev": true}

// flagValue is the value of an output flag in args: `-o X`, `--output X` or
// `--output=X` for any of names. ok is false when no such flag is there.
func flagValue(args []string, names ...string) (string, bool) {
	vals := flagValues(args, names...)
	if len(vals) == 0 {
		return "", false
	}
	return vals[0], true
}

// flagValues is every value args give one of names. A one-letter name
// (`-o`) is read as `-o X`, `-oX` and `-o=X`; a long one (`--output`) as
// `--output X`, `--output=X` and any abbreviation getopt and git take
// (`--outp=X`); any other (`-fprint`) only as itself. A flag with no value
// after it is the value "", which no write takes as inside.
func flagValues(args []string, names ...string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		for _, n := range names {
			name, val, inline := strings.Cut(a, "=")
			var hit bool
			switch {
			case strings.HasPrefix(n, "--"):
				hit = name == n || len(name) > 2 && strings.HasPrefix(n, name)
			case len(n) == 2:
				hit = strings.HasPrefix(a, n) && !strings.HasPrefix(a, "--")
				if hit && len(a) > 2 {
					val, inline = strings.TrimPrefix(a[2:], "="), true
				}
			default:
				hit = name == n
			}
			if !hit {
				continue
			}
			if !inline {
				if i+1 < len(args) {
					i++
					val = args[i]
				}
			}
			out = append(out, val)
			break
		}
	}
	return out
}

// writes is the worst of every write args make through names' values, and
// whether there was one.
func (p *Policy) writes(cwd string, args []string, names ...string) (string, bool) {
	vals := flagValues(args, names...)
	kind := ""
	for _, v := range vals {
		kind = rankier(kind, p.write(cwd, v))
	}
	return kind, len(vals) > 0
}

// redirectWord is a word that redirects: its stream, operator, and target
// when written as one word (`>out.txt`).
var redirectWord = regexp.MustCompile(`^(\d*)(>>|>|<<<|<<|<)(.*)$`)

// nullDevices take writes and keep nothing.
var nullDevices = map[string]bool{"/dev/null": true, "/dev/stdout": true, "/dev/stderr": true}

// redirects takes a segment's redirects out of its words. A write's target
// is a file like any other the command writes, resolved from cwd: inside the
// worktree it is free. Reads (`<`, here-strings, heredocs) are free. A `<` or
// `>` the policy cannot place asks.
func (p *Policy) redirects(words []string, cwd string) (rest []string, kind string) {
	for i := 0; i < len(words); i++ {
		m := redirectWord.FindStringSubmatch(words[i])
		if m == nil {
			if strings.ContainsAny(words[i], "<>") {
				kind = rankier(kind, Outside)
			}
			rest = append(rest, words[i])
			continue
		}
		target := m[3]
		if target == "" {
			if i+1 == len(words) {
				return rest, rankier(kind, Outside)
			}
			i++
			target = words[i]
		}
		if strings.ContainsAny(target, "<>&|") {
			// Chained redirects in one word (`>ok>/Users/x/.zshrc`): which
			// file each writes is not read here, so it asks.
			kind = rankier(kind, Outside)
			continue
		}
		if m[2][0] == '<' || nullDevices[target] {
			continue
		}
		kind = rankier(kind, p.write(cwd, target))
	}
	return rest, kind
}

func rankier(a, b string) string {
	if askRank[b] > askRank[a] {
		return b
	}
	return a
}

func (p *Policy) segment(seg string, cwd *string) string {
	words, redirected := p.redirects(strings.Fields(seg), *cwd)
	return rankier(p.words(words, cwd), redirected)
}

func (p *Policy) words(words []string, cwd *string) string {
	if len(words) > 0 && words[0] == "!" {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	// A leading VAR=value sets the command's environment, which can change
	// what any command does (PATH, NODE_OPTIONS, GIT_DIR).
	if strings.Contains(words[0], "=") {
		return Unknown
	}
	name, args := commandName(words[0]), words[1:]
	// A flag hidden in quotes or escapes (`sort '-o' x`, `curl "-d@f"`,
	// `git fetch --up""load-pack=x`) is not read as the flag it is.
	for _, a := range args {
		if strings.ContainsAny(a, `"'\`) && strings.HasPrefix(quoteStripper.Replace(a), "-") {
			return Unknown
		}
	}
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch {
	case unreadable[name]:
		return Unknown
	case readOnly[name]:
		return ""
	case name == "rg":
		for _, a := range args {
			if a == "--pre" || strings.HasPrefix(a, "--pre=") {
				return Unknown // runs a program on every file
			}
		}
		return ""
	case name == "sort" || name == "tree":
		if clustered(args, "o") {
			return Unknown
		}
		if k, ok := p.writes(*cwd, args, "-o", "--output"); ok {
			return k
		}
		return ""
	case name == "uniq" && clustered(args, "fsw"):
		return Unknown
	case name == "uniq" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--") && a != "--" }):
		// A long option may be an abbreviation of one taking a value
		// (`--s 1`, `--c`): not guessed.
		return Unknown
	case name == "uniq":
		// Operands, past the values of -f, -s and -w (`uniq -f 1 in out`).
		var operands []string
		for i := 0; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "-f" || a == "-s" || a == "-w":
				i++
			case !strings.HasPrefix(a, "-") || a == "-":
				operands = append(operands, a)
			}
		}
		if len(operands) > 1 {
			return p.write(*cwd, operands[1])
		}
		return ""
	case name == "npx" || name == "pnpx" || name == "bunx":
		// Runs any package's binary, or any command (`npx -c`): not an install.
		return Unknown
	case installCommands[name] != nil && installCommands[name][sub]:
		return Install
	case fetchers[name].bare != "":
		return p.fetch(fetchers[name], args, *cwd)
	case name == "cd":
		return p.cd(args, cwd)
	case name == "git":
		if k, _ := p.writes(*cwd, args, "--output"); k != "" {
			return k
		}
		return classifyGit(args)
	case name == "gh":
		if sub == "pr" && len(args) > 1 && args[1] == "create" {
			return Push
		}
		return Unknown
	case name == "docker" && sub == "push":
		return Push
	case (name == "npm" || name == "pnpm" || name == "yarn" || name == "bun") && sub == "publish":
		return Push
	case name == "npm" || name == "pnpm" || name == "yarn" || name == "bun":
		// The package's tests, and the scripts that build or check it.
		if sub == "test" || sub == "t" || sub == "run" && len(args) > 1 && freeScripts[args[1]] {
			return ""
		}
	case name == "go":
		if sub == "build" || sub == "test" {
			if k, ok := p.writes(*cwd, args, "-o", "--o"); ok {
				return k
			}
		}
		if sub == "build" || sub == "test" || sub == "vet" || sub == "fmt" {
			return ""
		}
	case name == "swift":
		if sub == "build" || sub == "test" {
			return ""
		}
	case name == "pytest":
		return ""
	case name == "python" || name == "python3":
		if sub == "-m" && len(args) > 1 {
			switch args[1] {
			case "pytest":
				return ""
			case "pip":
				if len(args) > 2 && args[2] == "install" {
					return Install
				}
			}
		}
	case name == "make":
		// Only named build and test targets: a bare make runs whatever the
		// first target is.
		targets := 0
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			if !freeTargets[a] {
				return Unknown
			}
			targets++
		}
		if targets == 0 {
			return Unknown
		}
		return ""
	case name == "find":
		for _, a := range args {
			switch a {
			case "-delete":
				return Delete
			case "-exec", "-execdir", "-ok", "-okdir":
				return Unknown
			}
		}
		if k, ok := p.writes(*cwd, args, "-fprint", "-fprint0", "-fls", "-fprintf"); ok {
			return k
		}
		return ""
	case name == "tee":
		return p.allInside(args, *cwd)
	case name == "mkdir" || name == "touch" || name == "cp" || name == "mv":
		if k, _ := p.writes(*cwd, args, "--target-directory"); k != "" {
			return k
		}
		return p.allInside(args, *cwd)
	case name == "rm" || name == "rmdir" || name == "unlink" || name == "truncate":
		return p.remove(args, *cwd)
	}
	return Unknown
}

// cd moves the shell, asking when it leaves the worktree.
func (p *Policy) cd(args []string, cwd *string) string {
	dir := "~"
	if len(args) > 0 {
		dir = args[0]
	}
	dir, ok := unquote(dir)
	if !ok || strings.HasPrefix(dir, "~") || strings.HasPrefix(dir, "$") || dir == "-" {
		return Outside
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(*cwd, dir)
	}
	*cwd = filepath.Clean(dir)
	if _, inside := p.inside(*cwd, "."); !inside {
		return Outside
	}
	return ""
}

// allInside runs free when every path a command names is inside the
// worktree.
func (p *Policy) allInside(args []string, cwd string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		a, ok := unquote(a)
		if !ok || unplaceable(a) {
			return Outside
		}
		if rel, in := p.inside(cwd, a); !in || guarded(rel) {
			return Outside
		}
	}
	return ""
}

// remove asks for a delete of anything that existed before the build, and
// for anything it cannot place.
func (p *Policy) remove(args []string, cwd string) string {
	paths := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		paths++
		a, ok := unquote(a)
		if !ok || unplaceable(a) {
			return Delete
		}
		rel, in := p.inside(cwd, a)
		if !in {
			return Outside
		}
		if rel == "." || p.atBase(rel) {
			return Delete
		}
	}
	if paths == 0 {
		return Delete
	}
	return ""
}

// gitSafeOptions are git's own options a build runs free.
var gitSafeOptions = set("--no-pager", "-P", "--paginate")

func classifyGit(args []string) string {
	// git's own options before the subcommand: only the pager switches.
	// The rest point it somewhere else or run a program (-C, -c,
	// --config-env, --exec-path, --git-dir).
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if !gitSafeOptions[args[0]] {
			return Unknown
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return ""
	}
	has := func(flags ...string) bool {
		for _, a := range args[1:] {
			for _, f := range flags {
				if a == f || strings.HasPrefix(a, f+"=") {
					return true
				}
			}
		}
		return false
	}
	switch args[0] {
	case "grep":
		// -O opens each match in a program it names.
		for _, a := range args[1:] {
			name, _, _ := strings.Cut(a, "=")
			if long := strings.HasPrefix(a, "--"); long && len(name) > 2 && strings.HasPrefix("--open-files-in-pager", name) ||
				!long && strings.HasPrefix(a, "-") && strings.Contains(a, "O") {
				return Unknown
			}
		}
		return ""
	case "status", "diff", "log", "show", "add", "commit", "rev-parse", "ls-files",
		"blame", "shortlog", "describe":
		return ""
	// Moving or dropping a ref loses work as surely as deleting a file.
	case "branch":
		if has("-D", "-d", "--delete", "-f", "--force", "-m", "-M", "--move", "-c", "-C", "--copy") {
			return Delete
		}
		return ""
	case "tag":
		if has("-d", "--delete", "-f", "--force") {
			return Delete
		}
		return ""
	case "stash":
		if len(args) > 1 && (args[1] == "clear" || args[1] == "drop") {
			return Delete
		}
		return ""
	case "switch":
		if has("-C", "--force-create", "-f", "--force", "--discard-changes") {
			return Delete
		}
		return ""
	case "checkout":
		if has("--", ".", "-f", "--force", "-B") {
			return Delete
		}
		return ""
	case "reset":
		if has("--hard") {
			return Delete
		}
		return ""
	case "push":
		return Push
	case "fetch", "pull", "ls-remote":
		// --upload-pack, -u and --exec run a program of the caller's choosing
		// (`git fetch --upload-pack='touch x' .`), in any spelling.
		kind := Network
		for _, a := range args[1:] {
			name, _, _ := strings.Cut(a, "=")
			long := strings.HasPrefix(a, "--")
			switch {
			case long && len(name) > 2 && (strings.HasPrefix("--upload-pack", name) || strings.HasPrefix("--exec", name)),
				!long && strings.HasPrefix(a, "-") && strings.Contains(a, "u"), // -u, -tu, -qu./p
				strings.Contains(a, "::"):                                      // a transport that runs a program (ext::)
				return Unknown
			case a == "-f" || long && len(name) > 2 && (strings.HasPrefix("--force", name) || strings.HasPrefix("--update-head-ok", name)),
				strings.HasPrefix(a, "+"):
				// A forced ref update loses work as surely as deleting a file.
				kind = Delete
			}
		}
		return kind
	case "clean", "rm", "restore":
		return Delete
	}
	return Unknown
}

// stripQuotedHeredocs replaces each `$(cat <<'TAG'` … `TAG` `)` with a plain
// word. A heredoc with a quoted delimiter expands nothing, so cat of it is
// only text: Claude Code's own commit recipe writes every commit message that
// way, and it must not ask. Any other substitution is left for the
// fail-closed check.
func stripQuotedHeredocs(cmd string) string {
	const open = "$(cat <<'"
	for {
		i := strings.Index(cmd, open)
		if i < 0 {
			return cmd
		}
		rest := cmd[i+len(open):]
		j := strings.Index(rest, "'\n")
		if j <= 0 || strings.ContainsAny(rest[:j], " '\"$") {
			return cmd
		}
		// The heredoc ends at the FIRST line holding only the tag. Unless a
		// ) closes the substitution right there, what follows is more
		// command, so nothing is stripped and the newline check asks.
		end := "\n" + rest[:j] + "\n"
		k := strings.Index(rest[j+1:], end)
		after := j + 1 + k + len(end)
		if k < 0 || after >= len(rest) || rest[after] != ')' {
			return cmd
		}
		cmd = cmd[:i] + "HEREDOC" + rest[after+1:]
	}
}

// unplaceable is a path the shell rewrites before the program sees it: a
// glob, a home or variable expansion, or zsh's `=name`, which becomes the
// full path of the program called name.
func unplaceable(path string) bool {
	return strings.ContainsAny(path, "*?[{~$") || strings.HasPrefix(path, "=")
}

// leaveWords are programs and subcommands that send work or data off this
// Mac, wherever they stand in a command line, read or not.
var leaveWords = set("push", "publish", "upload", "scp", "sftp", "ftp", "rsync", "ssh", "nc", "ncat", "netcat",
	"socat", "telnet", "gh", "rclone", "aws", "gsutil")

// sendFlags are a fetch's flags that send a body.
var sendFlags = set("-d", "--data", "--data-binary", "--data-raw", "--data-urlencode", "--json", "-F", "--form",
	"--form-string", "-T", "--upload-file", "-X", "--request", "--post-data", "--post-file", "--body-data",
	"--body-file", "--method")

// mayLeave is a word scan for a recognizable push or upload anywhere in a
// command line, quoted, in a subshell or not, directly or through a script
// or alias whose name says so (indirect): what a sandboxed build on auto
// still asks about. It errs toward asking.
// ponytail: a word list, not a parser; a nested interpreter (python -c,
// node -e) or a plainly named script that sends data is not seen, an
// accepted limit (Nathanael wants autopilot).
func mayLeave(cmd string, read bool) bool {
	if read {
		// Prose comes out only of a line the policy read (git commit -m,
		// the commit recipe's heredoc): in one it could not, a "message" may
		// be a shell's script (bash -cm "git push").
		cmd = proseless(cmd)
	}
	if indirect(cmd) {
		return true
	}
	words := shellWords(cmd)
	for i, w := range words {
		if leaveWords[path.Base(w)] && !(w == "push" && i > 0 && words[i-1] == "stash") {
			return true
		}
	}
	return fetchSends(cmd)
}

// fetchSends is a fetch that sends a body off this Mac, read over the whole
// line: a fetch named anywhere (quotes and backslashes taken out of each
// word first: "cur"l, c\url) and a send flag anywhere, unless every host is
// this Mac's. The one exemption is a send flag in a segment that a named
// local runner runs (`python3 -m http.server -d dist`), outside its quotes;
// a line with ${ or $' gets none, and quoted text is scanned again as a
// line of its own (`python3 -c "…curl -T f …"`). The reviewer's inverted
// rule, after a segment-first one missed `eval curl`, `{ curl …; }` and
// `$c -T`.
func fetchSends(cmd string) bool {
	plain := strings.NewReplacer(`"`, "", "'", "", `\`, "").Replace(cmd)
	fetch := false
	for _, w := range shellWords(plain) {
		if fetchWords[path.Base(w)] {
			fetch = true
		}
	}
	segs, quoted, ok := segments(cmd)
	exempt := ok && !strings.Contains(cmd, "${") && !strings.Contains(cmd, "$'")
	if !exempt {
		segs, quoted = []string{cmd}, nil
	}
	for _, q := range quoted {
		if mayLeave(q, false) {
			return true
		}
	}
	var rest []string // the segments a runner does not run: where hosts count
	flag := false
	for _, seg := range segs {
		if exempt && runnerSegment(seg) {
			continue // its flags and words are the runner's; its quoted text was scanned above
		}
		rest = append(rest, seg)
		flag = flag || hasSendFlag(seg)
	}
	return fetch && flag && !localOnly(strings.Join(rest, " ; "))
}

// hasSendFlag: a fetch's send flag in text. Short flags run together:
// -sSd, -XPOST.
func hasSendFlag(text string) bool {
	plain := strings.NewReplacer(`"`, "", "'", "", `\`, "").Replace(text)
	for _, w := range shellWords(plain) {
		if sendFlags[w] || len(w) > 1 && w[0] == '-' && w[1] != '-' && strings.ContainsAny(w[1:], "dFTX") {
			return true
		}
	}
	return false
}

// localRunners run a project's own code: a send-looking flag in a segment
// they run is theirs (`python3 -m http.server -d dist`), not a fetch's.
var localRunners = set("python", "python3", "node", "npm", "pnpm", "yarn", "bun", "deno", "ruby", "php")

// runnerSegment is a segment whose command, past env assignments and
// wrappers, is a local runner, or `go run`.
func runnerSegment(seg string) bool {
	words := strings.Fields(seg)
	for i, w := range words {
		switch {
		case envAssign.MatchString(w), wrappers[w], strings.HasPrefix(w, "-"), w[0] >= '0' && w[0] <= '9':
			continue
		case w == "go":
			return i+1 < len(words) && words[i+1] == "run"
		}
		return localRunners[path.Base(w)]
	}
	return false
}

var fetchWords = set("curl", "wget", "http", "xh")

// wrappers run the command after them: skipped to find a segment's command.
var wrappers = set("nohup", "sudo", "time", "env", "nice", "exec", "command", "builtin", "caffeinate", "timeout",
	"stdbuf", "xargs")

var envAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// segments cuts a command line at unquoted ; && || | & newlines, subshell
// parentheses and backticks, and returns the contents of its quoted strings
// too. ok is false when a quote does not close. A redirect's & (2>&1, &>)
// does not cut.
func segments(cmd string) (segs, quoted []string, ok bool) {
	var cur, q strings.Builder
	var quote rune
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			segs = append(segs, t)
		}
		cur.Reset()
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if r == '\\' && quote == '"' && i+1 < len(rs) {
				cur.WriteRune(r)
				q.WriteRune(r)
				i++
				cur.WriteRune(rs[i])
				q.WriteRune(rs[i])
				continue
			}
			if r == quote {
				quote = 0
				quoted = append(quoted, q.String())
				q.Reset()
			} else {
				q.WriteRune(r)
			}
			cur.WriteRune(r)
		case r == '\\' && i+1 < len(rs):
			cur.WriteRune(r)
			i++
			cur.WriteRune(rs[i])
		case r == '\'' || r == '"':
			quote = r
			cur.WriteRune(r)
		case r == '&' && (i > 0 && (rs[i-1] == '>' || rs[i-1] == '<') || i+1 < len(rs) && rs[i+1] == '>'):
			cur.WriteRune(r)
		case strings.ContainsRune(";&|()`\n", r):
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	if quote != 0 {
		return nil, nil, false
	}
	flush()
	return segs, quoted, true
}

// shellWords is a command line cut at whitespace and shell punctuation, for
// the word scans: no parse, so quotes and subshells do not hide a word.
func shellWords(cmd string) []string {
	return strings.FieldsFunc(cmd, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";&|()`'\"{}<>$=", r)
	})
}

// hostPort is a URL with no scheme: host:port, then a path or nothing.
var hostPort = regexp.MustCompile(`^(\[[^\]]*\]|[^:/\[]+):[0-9]+(/|$)`)

// loopback are the hosts that never leave this Mac.
var loopback = set("localhost", "127.0.0.1", "::1", "0.0.0.0")

// localOnly reports that a command names at least one host, a URL's or a
// host:port, and every one is this Mac: a fetch that sends a body to it
// sends nothing off the Mac (a preview server's POST). Pushes and the other
// leaveWords never count as local: `git push origin` names no host.
func localOnly(cmd string) bool {
	hosts := 0
	words := shellWords(cmd)
	for i, w := range words {
		var host string
		prev := ""
		if i > 0 {
			prev = words[i-1]
		}
		switch {
		case strings.Contains(w, "://"):
			u, err := url.Parse(w)
			if err != nil {
				return false
			}
			host = u.Hostname()
		case numericHost.MatchString(w):
			// 2130706433, 0x7f000001: an address with no dots, which curl
			// takes and this check cannot place.
			return false
		case strings.HasPrefix(w, "-"):
			continue
		case hostPort.MatchString(w):
			// host:port[/path] or [::1]:port, as curl takes it; a header
			// (Accept:json) has no port.
			host = strings.Trim(hostPort.FindStringSubmatch(w)[1], "[]")
			if i := strings.LastIndexByte(host, '@'); i >= 0 {
				host = host[i+1:]
			}
		case strings.Contains(w, ".") && !strings.HasPrefix(w, "@") && !hostValueFlags[prev]:
			// A host with no scheme or port (evil.example/x): curl takes it.
			// A file sent with @, a header and an output file are not hosts.
			host, _, _ = strings.Cut(w, "/")
		default:
			continue
		}
		if !loopback[strings.ToLower(host)] {
			return false
		}
		hosts++
	}
	return hosts > 0
}

// numericHost is an IPv4 address written as one number, decimal or hex.
var numericHost = regexp.MustCompile(`^([0-9]{8,}|0[xX][0-9a-fA-F]+)(:[0-9]+)?(/.*)?$`)

// hostValueFlags take a value that is not a host: a header, an output file.
var hostValueFlags = set("-H", "--header", "-o", "--output", "-O", "--output-document")

// leaveName is a script, target or file name that says it ships something.
var leaveName = regexp.MustCompile(`(?i)deploy|publish|release|ship|push|upload|sync|prod`)

// gitCommands are git's own subcommands; any other is an alias or an
// extension, which may run anything, so it asks.
var gitCommands = set("add", "am", "archive", "bisect", "branch", "bundle", "checkout", "cherry-pick", "clean",
	"clone", "commit", "describe", "diff", "fetch", "format-patch", "gc", "grep", "init", "log", "maintenance",
	"merge", "mv", "notes", "pull", "rebase", "reset", "restore", "revert", "rm", "shortlog", "show",
	"sparse-checkout", "stash", "status", "submodule", "switch", "tag", "worktree", "config", "mergetool",
	"pack-refs", "prune", "reflog", "remote", "repack", "replace", "annotate", "blame", "count-objects", "fsck",
	"help", "merge-tree", "rerere", "show-branch", "verify-commit", "verify-tag", "version", "whatchanged",
	"apply", "checkout-index", "commit-graph", "commit-tree", "hash-object", "index-pack", "merge-file",
	"mktag", "mktree", "read-tree", "symbolic-ref", "update-index", "update-ref", "write-tree", "cat-file",
	"cherry", "diff-files", "diff-index", "diff-tree", "for-each-ref", "ls-files", "ls-remote", "ls-tree",
	"merge-base", "name-rev", "rev-list", "rev-parse", "show-ref", "var", "check-attr", "check-ignore",
	"check-ref-format", "column", "interpret-trailers", "patch-id", "stripspace", "range-diff", "difftool",
	"lfs")

// indirect is a push or an upload behind a name: a package script or make
// target whose name says so, a script file whose name says so, or a git
// subcommand git does not have (an alias).
func indirect(cmd string) bool {
	words := strings.FieldsFunc(cmd, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";&|()`'\"{}<>$", r)
	})
	for i, w := range words {
		next := func(from int) string { // the first operand from words[from]
			for j := from; j < len(words); j++ {
				if !strings.HasPrefix(words[j], "-") && !strings.Contains(words[j], "=") {
					return words[j]
				}
			}
			return ""
		}
		switch b := path.Base(w); {
		case b == "npm" || b == "pnpm" || b == "yarn" || b == "bun":
			// `npm run x`, `npm run-script x`; yarn, pnpm and bun also run a
			// script by its bare name (`yarn deploy`).
			name := next(i + 1)
			if name == "run" || name == "run-script" {
				name = next(i + 2)
			} else if b == "npm" {
				name = ""
			}
			if leaveName.MatchString(name) {
				return true
			}
		case b == "make" || b == "gmake":
			for _, t := range words[i+1:] {
				if !strings.HasPrefix(t, "-") && leaveName.MatchString(t) {
					return true
				}
			}
		case b == "sh" || b == "bash" || b == "zsh":
			if leaveName.MatchString(path.Base(next(i + 1))) {
				return true
			}
		case strings.HasPrefix(w, "./") && leaveName.MatchString(b):
			return true
		case b == "git":
			// Past git's own options to its subcommand; -C and -c take a value.
			j := i + 1
			for j < len(words) && strings.HasPrefix(words[j], "-") {
				if words[j] == "-C" || words[j] == "-c" {
					j++
				}
				j++
			}
			if j < len(words) && !gitCommands[words[j]] {
				return true
			}
		}
	}
	return false
}

// messageFlag is a commit or tag message given on the command line: -m,
// -am, --message, with its value.
var messageFlag = regexp.MustCompile(`(^|\s)(-[A-Za-z]*m|--message)(=|\s+)("(?:[^"\\]|\\.)*"|'[^']*'|\S+)`)

// heredocStart is a heredoc's opening, `<<TAG`, `<<-'TAG'`, `<< "TAG"`.
var heredocStart = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)

// proseless is a command line with its prose taken out for the word scans:
// message flags' values and heredoc bodies, so "Add push notifications" in a
// commit message is not a push. A value or body that runs a command ($(...)
// or a backtick) stays.
func proseless(cmd string) string {
	runs := func(v string) bool { return strings.Contains(v, "$(") || strings.Contains(v, "`") }
	cmd = stripQuotedHeredocs(cmd) // the commit recipe's $(cat <<'EOF' … EOF)
	cmd = messageFlag.ReplaceAllStringFunc(cmd, func(m string) string {
		if runs(m) {
			return m
		}
		lead := ""
		if m != "" && (m[0] == ' ' || m[0] == '\t' || m[0] == '\n') {
			lead = m[:1]
		}
		return lead + "MESSAGE"
	})
	for from := 0; ; {
		loc := heredocStart.FindStringSubmatchIndex(cmd[from:])
		if loc == nil {
			return cmd
		}
		tag := cmd[from+loc[2] : from+loc[3]]
		bodyAt := strings.IndexByte(cmd[from+loc[1]:], '\n')
		if bodyAt < 0 {
			return cmd
		}
		body := from + loc[1] + bodyAt + 1
		end := strings.Index("\n"+cmd[body:], "\n"+tag+"\n")
		if end < 0 {
			if strings.HasSuffix("\n"+cmd[body:], "\n"+tag) {
				end = len(cmd[body:]) - len(tag)
			} else {
				return cmd
			}
		}
		if runs(cmd[body : body+end]) {
			from = body + end
			continue
		}
		cmd = cmd[:body] + cmd[body+end:]
		from = body
	}
}
