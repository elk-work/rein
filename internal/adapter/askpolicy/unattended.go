package askpolicy

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/elk-work/rein/internal/worktree"
)

// What a build on autonomy auto answers without the person (Nathanael and
// the security review of rein#128, 2026-12-07). The ask policy's kinds say
// why a call asks; this says, separately and failing closed, whether an
// install or a network call is plain enough to run unasked. A command is
// unattended only if every one of these holds:
//
//   - every word matches safeWord: no quote, backslash, `$`, glob, redirect,
//     subshell or separator other than `&&`;
//   - it is one command, or an `&&` chain of commands that each qualify;
//   - the program and subcommand are on the list below, and every flag is on
//     that tool's list of harmless flags, with its value checked;
//   - the shell's directory is inside the worktree, and not in its .git or
//     .claude folder.
//
// Anything else keeps its kind and asks.
// A word may hold `=` but never start with it: zsh turns `=name` into the
// full path of the program called name.
var safeWord = regexp.MustCompile(`^[A-Za-z0-9@._:/+,%~^-][A-Za-z0-9@._:/=+,%~^-]*$`)

// tool is one program's unattended form: its subcommands (nil for none),
// its bare flags, and its flags that take a value, with the check on it.
type tool struct {
	subs  map[string]bool
	bare  map[string]bool
	value map[string]func(p *Policy, cwd, v string) bool
	// arg checks each operand: a package, a URL, a remote.
	arg func(p *Policy, cwd, v string) bool
	// writesCwd: with no output flag, it writes a file in its directory.
	writesCwd bool
}

var pkgFlags = set("--save-dev", "-D", "--save", "-S", "--no-audit", "--no-fund", "--legacy-peer-deps", "--silent", "--dev")

// unattendedTools are the programs and subcommands, by "<program> <sub>",
// "<program>" for one with no subcommand.
var unattendedTools = map[string]tool{
	"npm install": {bare: pkgFlags, arg: pkgName}, "npm i": {bare: pkgFlags, arg: pkgName},
	"npm add": {bare: pkgFlags, arg: pkgName}, "npm ci": {bare: pkgFlags, arg: pkgName},
	"pnpm install": {bare: pkgFlags, arg: pkgName}, "pnpm i": {bare: pkgFlags, arg: pkgName},
	"pnpm add": {bare: pkgFlags, arg: pkgName},
	// Bare yarn installs the project's own packages: it takes no operand.
	"yarn":         {bare: pkgFlags},
	"yarn add":     {bare: pkgFlags, arg: pkgName},
	"yarn install": {bare: pkgFlags, arg: pkgName},
	"bun install":  {bare: pkgFlags, arg: pkgName}, "bun add": {bare: pkgFlags, arg: pkgName},
	"pip install": pipTool, "pip3 install": pipTool,
	"cargo add":    {bare: set("--dev"), arg: pkgName},
	"go get":       {bare: set("-u", "-t"), arg: goModule},
	"gem install":  {arg: pkgName},
	"brew install": {arg: pkgName},
	"curl": {bare: set("-s", "-S", "-L", "-f", "-I", "-sS", "-sSL", "-fsSL", "-fsS", "--silent", "--show-error",
		"--location", "--fail", "--head", "--compressed"),
		value: map[string]func(*Policy, string, string) bool{
			"--max-time": number, "-m": number, "--retry": number, "-H": header, "--header": header,
			"-o": insideFile, "--output": insideFile},
		arg: httpURL},
	"wget": {bare: set("-q", "--quiet"),
		value: map[string]func(*Policy, string, string) bool{"-O": insideFile, "--output-document": insideFile},
		arg:   httpURL, writesCwd: true},
	"git fetch": gitTool, "git pull": gitTool, "git ls-remote": gitTool,
}

var pipTool = tool{bare: set("-U", "--upgrade", "-q", "--quiet"),
	value: map[string]func(*Policy, string, string) bool{"-r": insideFile}, arg: pkgName}

var gitTool = tool{bare: set("--all", "--prune", "--tags", "-q"), arg: gitRef}

// pkgName is a package by name: never a path, a URL, a git spec or a tap
// (`./x`, `/x`, `github:a/b`, `user/repo`), only `@scope/name` with a slash.
func pkgName(_ *Policy, _, v string) bool {
	if strings.ContainsAny(v[:1], "-./~") || strings.Contains(v, ":") {
		return false
	}
	// A file by its name: a tarball, a wheel, a formula.
	for _, ext := range []string{".rb", ".tgz", ".tar", ".tar.gz", ".gz", ".zip", ".whl", ".egg"} {
		if strings.HasSuffix(strings.ToLower(v), ext) {
			return false
		}
	}
	if n := strings.Count(v, "/"); n > 0 {
		return n == 1 && v[0] == '@'
	}
	return true
}

// goModule is a module path (example.com/x@v1): no scheme, never relative.
func goModule(_ *Policy, _, v string) bool {
	return !strings.ContainsAny(v[:1], "-./~") && !strings.Contains(v, ":")
}

// gitRef is a remote or branch by name: no refspec (`a:b`, `+a`), no URL or
// transport (`ext::`), no path.
func gitRef(_ *Policy, _, v string) bool {
	return !strings.ContainsAny(v[:1], "-./~+") && !strings.ContainsAny(v, ":+")
}

func number(_ *Policy, _, v string) bool { _, err := strconv.Atoi(v); return err == nil }

func header(_ *Policy, _, v string) bool { return !strings.HasPrefix(v, "@") }

func httpURL(_ *Policy, _, v string) bool { _, ok := urlHost(v); return ok }

// insideFile is a file inside the worktree, and not in its .git or .claude
// folder: what a download may write or a requirements file be.
func (p *Policy) insideFile(cwd, v string) bool { return p.fetchWrite(cwd, v) == "" }

func insideFile(p *Policy, cwd, v string) bool { return p.insideFile(cwd, v) }

// Unattended reports whether a tool call may be answered without the person
// on autonomy auto: only a Bash command the allowlist reads, run from the
// policy's current directory.
func (p *Policy) Unattended(toolName string, input json.RawMessage) bool {
	var in struct {
		Command string `json:"command"`
		URL     string `json:"url"`
	}
	_ = json.Unmarshal(input, &in)
	switch toolName {
	case "Bash":
		// Every call is read for a cd first: once the shell's folder is in
		// doubt, nothing in the session runs unasked.
		p.noteCd(in.Command)
		return !p.uncertainCwd && p.unattendedCommand(p.cwd, in.Command)
	case "WebFetch":
		return PlainURL(in.URL)
	case "WebSearch":
		return true // a search: read-only, like a GET
	}
	return false
}

// PlainURL is a read-only fetch's URL a build on auto may open unasked: http
// or https, a host, and no user or password in it. A GET can carry data in
// its path; that is the accepted limit curl's GETs share.
func PlainURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil &&
		!strings.ContainsAny(raw, " \t\n")
}

func (p *Policy) unattendedCommand(cwd, cmd string) bool {
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return false
	}
	if _, in := p.inside(cwd, "."); !in || p.fetchWrite(cwd, "x") != "" {
		return false
	}
	cmd = strings.Trim(cmd, " ")
	if cmd == "" || oddSpace(cmd) || strings.Contains(cmd, "\t") {
		return false // words are split on the ASCII space alone
	}
	for _, part := range strings.Split(cmd, "&&") {
		var words []string
		for _, w := range strings.Split(part, " ") {
			if w != "" {
				words = append(words, w)
			}
		}
		if len(words) == 0 {
			return false
		}
		for _, w := range words {
			if !safeWord.MatchString(w) {
				return false
			}
		}
		if !p.unattendedWords(cwd, words) {
			return false
		}
	}
	return true
}

func (p *Policy) unattendedWords(cwd string, words []string) bool {
	name, args := words[0], words[1:]
	if (name == "python" || name == "python3") && len(args) >= 2 && args[0] == "-m" && args[1] == "pip" {
		name, args = "pip", args[2:]
	}
	t, ok := tool{}, false
	if len(args) > 0 {
		t, ok = unattendedTools[name+" "+args[0]]
		if ok {
			args = args[1:]
		}
	}
	if !ok {
		if t, ok = unattendedTools[name]; !ok {
			return false
		}
	}
	git := name == "git"
	if git && slices.Contains(args, "--tags") && slices.Contains(args, "--prune") {
		return false // prunes local tags
	}
	wrote, operands := false, 0
	var urls []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case t.bare[a]:
		case t.value[a] != nil:
			if i+1 == len(args) || strings.HasPrefix(args[i+1], "-") || !t.value[a](p, cwd, args[i+1]) {
				return false
			}
			wrote = wrote || a == "-o" || a == "--output" || a == "-O" || a == "--output-document"
			i++
		case strings.HasPrefix(a, "-"):
			return false
		default:
			if t.arg == nil || !t.arg(p, cwd, a) {
				return false
			}
			// git's first operand is the remote: one configured here.
			if operands++; git && operands == 1 && !p.remotes()[a] {
				return false
			}
			urls = append(urls, a)
		}
	}
	// With no -O, wget names its file after the URL's last part (`.git`).
	for _, u := range urls {
		if t.writesCwd && !wrote && !p.insideFile(cwd, downloadName(u)) {
			return false
		}
	}
	return true
}

// downloadName is the file wget writes a URL to with no -O: the URL path's
// last part, index.html when there is none.
func downloadName(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ".git" // unreadable: never inside
	}
	if name := path.Base(u.Path); name != "" && name != "/" && name != "." {
		return name
	}
	return "index.html"
}

// cwdInside is the shell directory a caller names, made absolute against the
// worktree, and whether it is inside it.
func (p *Policy) cwdInside(dir string) (string, bool) {
	if dir == "" {
		return p.cwd, true
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(p.worktree, dir)
	}
	dir = resolvePath(filepath.Clean(dir))
	_, in := p.inside(dir, ".")
	return dir, in
}

// remotes are the worktree's configured git remotes, read once per policy,
// with Rein's safe git options ([worktree.SafeGit]). The worktree's commondir
// that names the config is denied to a sandboxed agent (sandbox.Profile).
func (p *Policy) remotes() map[string]bool {
	if p.gitRemotes == nil {
		p.gitRemotes = map[string]bool{}
		out, _ := exec.Command("git", worktree.SafeGit("-C", p.worktree, "remote")...).Output()
		for _, r := range strings.Fields(string(out)) {
			p.gitRemotes[r] = true
		}
	}
	return p.gitRemotes
}

// cdWords are the commands that move the shell.
var cdWords = set("cd", "pushd", "popd", "chdir")

// noteCd marks the session's folder uncertain after any cd but a plain one:
// `cd <dir>` alone, or first in an `&&` chain, unquoted, into a folder that
// is there and inside the worktree. A cd that fails, is skipped (`false &&
// cd x`, `true || cd x`), runs in a pipe, or hides in quotes leaves the shell
// somewhere other than where the policy would place it.
func (p *Policy) noteCd(cmd string) {
	cds := 0
	for _, w := range strings.FieldsFunc(cmd, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";&|()`\"'\\", r)
	}) {
		if cdWords[w] {
			cds++
		}
	}
	if cds == 0 {
		return
	}
	first, _, _ := strings.Cut(cmd, "&&")
	words := strings.Split(strings.Trim(first, " "), " ")
	plain := cds == 1 && len(words) == 2 && words[0] == "cd" && !oddSpace(cmd) &&
		safeWord.MatchString(words[1]) && !strings.HasPrefix(words[1], "~") && readable(cmd)
	if plain {
		dir := words[1]
		if !filepath.IsAbs(dir) {
			dir = p.cwd + string(filepath.Separator) + dir // unjoined: `nodir/..` must fail as cd does
		}
		fi, err := os.Stat(dir)
		_, in := p.inside(dir, ".")
		plain = err == nil && fi.IsDir() && in
	}
	if !plain {
		p.uncertainCwd = true
	}
}

// readable is a command whose every `&&` part is non-empty and made only of
// plain words. A line the shell cannot parse (`cd sub && echo "x`) runs
// nothing, its cd included, so the policy must not follow that cd.
func readable(cmd string) bool {
	for _, part := range strings.Split(cmd, "&&") {
		words := strings.Fields(part)
		if len(words) == 0 {
			return false
		}
		for _, w := range words {
			if !safeWord.MatchString(w) {
				return false
			}
		}
	}
	return true
}
