package claude

import (
	"encoding/json"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// The ask policy for a live session (an Elk V2 build), in the spec's words:
// "Elk works freely inside the build's folder and asks only before something
// leaves it: installs, network calls, pushes, and deletes of files that
// existed before the build."
//
// It fails closed. A short list of local commands that read, build or test
// inside the worktree runs free; edits and writes inside it run free; every
// other call asks, with the kind that fits best and `network` when none
// does. A shell command the policy cannot read (a nested shell, a
// substitution, a group, a wrapper, a redirect to a file, more than one line)
// asks.

// Ask kinds, PermissionRequest.Kind.
const (
	askInstall = "install"
	askNetwork = "network"
	askPush    = "push"
	askDelete  = "delete"
	askOutside = "outside"
)

// freeTools never ask: they read, plan or keep track, and touch nothing.
var freeTools = map[string]bool{
	"Read": true, "Glob": true, "Grep": true, "LS": true, "NotebookRead": true,
	"TodoWrite": true, "Task": true, "Agent": true, "BashOutput": true, "KillShell": true,
	"KillBash": true, "ExitPlanMode": true, "Skill": true,
}

// fileTools write the file their input names.
var fileTools = map[string]string{
	"Edit": "file_path", "Write": "file_path", "MultiEdit": "file_path", "NotebookEdit": "notebook_path",
}

// askPolicy is one session's policy. It keeps the Bash tool's working
// directory, which carries from one call to the next.
type askPolicy struct {
	worktree string // resolved through symlinks
	cwd      string
	// pending is the directory an asked command would leave the shell in,
	// taken once it is allowed.
	pending string
	// atBase reports whether a worktree-relative, slash-separated path was
	// tracked at the build's base commit, or is a directory something
	// tracked there lies under.
	atBase func(string) bool
}

func newAskPolicy(worktree string, atBase func(string) bool) *askPolicy {
	wt := resolvePath(filepath.Clean(worktree))
	return &askPolicy{worktree: wt, cwd: wt, atBase: atBase}
}

// classify is one call against a fresh policy, for a session's first call
// and for tests.
func classify(tool string, input json.RawMessage, worktree string, atBase func(string) bool) (kind string, ask bool) {
	return newAskPolicy(worktree, atBase).classify(tool, input)
}

// classify says whether a tool call asks the builder first, and what kind of
// ask it is.
func (p *askPolicy) classify(tool string, input json.RawMessage) (kind string, ask bool) {
	p.pending = ""
	switch {
	case freeTools[tool]:
		return "", false
	case fileTools[tool] != "":
		var in map[string]any
		_ = json.Unmarshal(input, &in)
		f, _ := in[fileTools[tool]].(string)
		rel, ok := p.inside(p.cwd, f)
		if !ok || isClaudeSettings(rel) {
			// Claude Code's own settings decide what runs unasked.
			return askOutside, true
		}
		return "", false
	case tool == "Bash":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(input, &in)
		kind, after := p.command(in.Command)
		if kind == "" {
			p.cwd = after
			return "", false
		}
		p.pending = after
		return kind, true
	}
	return askNetwork, true
}

// allowed applies what the last asked call does to the shell, now that the
// builder let it run.
func (p *askPolicy) allowed() {
	if p.pending != "" {
		p.cwd, p.pending = p.pending, ""
	}
}

func isClaudeSettings(rel string) bool {
	rel = foldCase(rel)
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
func (p *askPolicy) inside(cwd, f string) (string, bool) {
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
var askRank = map[string]int{askPush: 5, askDelete: 4, askOutside: 3, askInstall: 2, askNetwork: 1}

// command applies the policy to a shell command, segment by segment (split on
// &&, ||, ;, | and &). Any segment that asks makes the whole command ask. It
// also returns the directory the shell is left in.
func (p *askPolicy) command(cmd string) (kind, cwd string) {
	cwd = p.cwd
	cmd = strings.TrimSpace(stripQuotedHeredocs(cmd))
	if cmd == "" {
		return "", cwd
	}
	if strings.ContainsAny(cmd, "`\n(){}") || strings.Contains(cmd, "$(") {
		return askNetwork, cwd
	}
	// Redirects that go nowhere are harmless; anything else writes or reads
	// a file the policy cannot place.
	for _, ok := range []string{"2>&1", ">/dev/null", "> /dev/null", "2>/dev/null", "2> /dev/null"} {
		cmd = strings.ReplaceAll(cmd, ok, " ")
	}
	if strings.ContainsAny(cmd, "<>") {
		return askOutside, cwd
	}
	for _, sep := range []string{"&&", "||", ";", "|", "&"} {
		cmd = strings.ReplaceAll(cmd, sep, "\x00")
	}
	best := ""
	for _, seg := range strings.Split(cmd, "\x00") {
		k := p.segment(seg, &cwd)
		if askRank[k] > askRank[best] {
			best = k
		}
	}
	return best, cwd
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

// commandName is the program a word names: unquoted, unescaped, its base
// name (`"git"`, `\git` and `/usr/bin/git` are all git).
func commandName(w string) string {
	w, _ = unquote(strings.TrimPrefix(w, `\`))
	return path.Base(strings.TrimPrefix(w, `\`))
}

// readOnly read and print, inside or out: reading is free.
var readOnly = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "grep": true, "rg": true, "wc": true,
	"echo": true, "pwd": true, "which": true, "diff": true, "sort": true, "uniq": true, "file": true,
	"stat": true, "tree": true, "printf": true, "true": true, "false": true, "date": true,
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

var networkCommands = map[string]bool{
	"curl": true, "wget": true, "ssh": true, "scp": true, "rsync": true, "nc": true, "ftp": true, "telnet": true,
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

func (p *askPolicy) segment(seg string, cwd *string) string {
	words := strings.Fields(seg)
	if len(words) > 0 && words[0] == "!" {
		words = words[1:]
	}
	// Leading VAR=value assignments are the command's environment.
	for len(words) > 0 && strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "=") {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	name, args := commandName(words[0]), words[1:]
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch {
	case unreadable[name]:
		return askNetwork
	case readOnly[name]:
		return ""
	case name == "npx" || name == "pnpx" || name == "bunx":
		return askInstall
	case installCommands[name] != nil && installCommands[name][sub]:
		return askInstall
	case networkCommands[name]:
		return askNetwork
	case name == "cd":
		return p.cd(args, cwd)
	case name == "git":
		return classifyGit(args)
	case name == "gh":
		if sub == "pr" && len(args) > 1 && args[1] == "create" {
			return askPush
		}
		return askNetwork
	case name == "docker" && sub == "push":
		return askPush
	case (name == "npm" || name == "pnpm" || name == "yarn" || name == "bun") && sub == "publish":
		return askPush
	case name == "npm" || name == "pnpm" || name == "yarn" || name == "bun":
		// The package's own test and scripts: code in the worktree.
		if sub == "test" || sub == "t" || sub == "run" {
			return ""
		}
	case name == "go":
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
					return askInstall
				}
			}
		}
	case name == "make":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") && !freeTargets[a] {
				return askNetwork
			}
		}
		return ""
	case name == "find":
		for _, a := range args {
			switch a {
			case "-delete":
				return askDelete
			case "-exec", "-execdir", "-ok", "-okdir":
				return askNetwork
			}
		}
		return ""
	case name == "mkdir" || name == "touch" || name == "cp" || name == "mv":
		return p.allInside(args, *cwd)
	case name == "rm" || name == "rmdir" || name == "unlink" || name == "truncate":
		return p.remove(args, *cwd)
	}
	return askNetwork
}

// cd moves the shell, asking when it leaves the worktree.
func (p *askPolicy) cd(args []string, cwd *string) string {
	dir := "~"
	if len(args) > 0 {
		dir = args[0]
	}
	dir, ok := unquote(dir)
	if !ok || strings.HasPrefix(dir, "~") || strings.HasPrefix(dir, "$") || dir == "-" {
		return askOutside
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(*cwd, dir)
	}
	*cwd = filepath.Clean(dir)
	if _, inside := p.inside(*cwd, "."); !inside {
		return askOutside
	}
	return ""
}

// allInside runs free when every path a command names is inside the
// worktree.
func (p *askPolicy) allInside(args []string, cwd string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		a, ok := unquote(a)
		if !ok || strings.ContainsAny(a, "*?[{~$") {
			return askOutside
		}
		if _, in := p.inside(cwd, a); !in {
			return askOutside
		}
	}
	return ""
}

// remove asks for a delete of anything that existed before the build, and
// for anything it cannot place.
func (p *askPolicy) remove(args []string, cwd string) string {
	paths := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		paths++
		a, ok := unquote(a)
		if !ok || strings.ContainsAny(a, "*?[{~$") {
			return askDelete
		}
		rel, in := p.inside(cwd, a)
		if !in {
			return askOutside
		}
		if rel == "." || p.atBase(rel) {
			return askDelete
		}
	}
	if paths == 0 {
		return askDelete
	}
	return ""
}

func classifyGit(args []string) string {
	// Skip git's own options to reach the subcommand; -C and -c point it
	// somewhere the policy cannot read.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "-C" || args[0] == "-c" {
			return askNetwork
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
	case "status", "diff", "log", "show", "add", "commit", "stash", "switch", "rev-parse", "ls-files",
		"blame", "grep", "shortlog", "describe", "tag":
		return ""
	case "branch":
		if has("-D", "-d", "--delete") {
			return askDelete
		}
		return ""
	case "checkout":
		if has("--", ".", "-f", "--force") {
			return askDelete
		}
		return ""
	case "reset":
		if has("--hard") {
			return askDelete
		}
		return ""
	case "push":
		return askPush
	case "clean", "rm", "restore":
		return askDelete
	}
	return askNetwork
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
		end := "\n" + rest[:j] + "\n)"
		k := strings.Index(rest[j+1:], end)
		if k < 0 {
			return cmd
		}
		cmd = cmd[:i] + "HEREDOC" + rest[j+1+k+len(end):]
	}
}
