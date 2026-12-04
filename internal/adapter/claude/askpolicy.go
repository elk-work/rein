package claude

import (
	"encoding/json"
	"path"
	"path/filepath"
	"strings"
)

// The ask policy for a live session (an Elk V2 build), in the spec's words:
// "Elk works freely inside the build's folder and asks only before something
// leaves it: installs, network calls, pushes, and deletes of files that
// existed before the build." Everything else is answered at once.
//
// It reads the call, not the agent's intent, and fails closed: a shell
// command it cannot read (a nested shell, a substitution, a wrapper, a
// redirect to a file, more than one line) asks.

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

// classify says whether a tool call asks the builder first, and what kind of
// ask it is. worktree is the build's folder; atBase reports whether a
// worktree-relative, slash-separated path was tracked at the build's base
// commit, or is a directory something tracked there lies under.
func classify(tool string, input json.RawMessage, worktree string, atBase func(string) bool) (kind string, ask bool) {
	switch {
	case freeTools[tool]:
		return "", false
	case tool == "WebFetch" || tool == "WebSearch" || strings.HasPrefix(tool, "mcp__"):
		return askNetwork, true
	case fileTools[tool] != "":
		var in map[string]any
		_ = json.Unmarshal(input, &in)
		p, _ := in[fileTools[tool]].(string)
		if _, ok := relInside(worktree, worktree, p); !ok {
			return askOutside, true
		}
		return "", false
	case tool == "Bash":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(input, &in)
		return classifyCommand(in.Command, worktree, atBase)
	}
	return askNetwork, true
}

// relInside resolves p against cwd and says whether it is inside worktree,
// with its worktree-relative, slash-separated path.
func relInside(worktree, cwd, p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	rel, err := filepath.Rel(worktree, filepath.Clean(p))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// Ask precedence when one command holds several: the kind a person most
// needs to hear about wins.
var askRank = map[string]int{askPush: 5, askDelete: 4, askOutside: 3, askInstall: 2, askNetwork: 1}

// classifyCommand applies the policy to a shell command, segment by segment
// (split on &&, ||, ; and |). Any segment that asks makes the whole command
// ask.
func classifyCommand(cmd, worktree string, atBase func(string) bool) (string, bool) {
	cmd = strings.TrimSpace(stripQuotedHeredocs(cmd))
	if cmd == "" {
		return "", false
	}
	// Substitutions, groups, subshells, escapes and more than one line are
	// shell grammar the split below cannot follow.
	if strings.ContainsAny(cmd, "`\n(){}\\") || strings.Contains(cmd, "$(") {
		return askNetwork, true
	}
	// Redirects that go nowhere are harmless; anything else writes a file
	// the policy cannot place.
	for _, ok := range []string{"2>&1", ">/dev/null", "> /dev/null", "2>/dev/null", "2> /dev/null"} {
		cmd = strings.ReplaceAll(cmd, ok, " ")
	}
	if strings.ContainsAny(cmd, "<>") {
		return askOutside, true
	}
	cwd := worktree
	best := ""
	for _, seg := range splitSegments(cmd) {
		kind := classifySegment(seg, worktree, &cwd, atBase)
		if askRank[kind] > askRank[best] {
			best = kind
		}
	}
	return best, best != ""
}

func splitSegments(cmd string) []string {
	for _, sep := range []string{"&&", "||", ";", "|", "&"} {
		cmd = strings.ReplaceAll(cmd, sep, "\x00")
	}
	return strings.Split(cmd, "\x00")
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

// unreadable are commands whose real work is another command the policy
// cannot see.
var unreadable = map[string]bool{
	"bash": true, "sh": true, "zsh": true, "fish": true, "eval": true, "source": true, ".": true,
	"sudo": true, "env": true, "xargs": true, "nohup": true, "exec": true, "command": true, "time": true,
	"doas": true, "su": true, "timeout": true, "nice": true, "caffeinate": true,
	// Shell keywords: a compound command, read as a whole or not at all.
	"if": true, "then": true, "else": true, "elif": true, "fi": true, "for": true, "while": true,
	"until": true, "do": true, "done": true, "case": true, "esac": true, "function": true, "select": true,
}

// unquote strips one pair of matching quotes around a whole word. ok is
// false for a word holding any other quote, which the policy cannot read.
func unquote(w string) (string, bool) {
	if len(w) >= 2 && (w[0] == '"' || w[0] == '\'') && w[len(w)-1] == w[0] {
		w = w[1 : len(w)-1]
	}
	return w, !strings.ContainsAny(w, `"'`)
}

func classifySegment(seg, worktree string, cwd *string, atBase func(string) bool) string {
	words := strings.Fields(seg)
	// Leading VAR=value assignments are the command's environment.
	for len(words) > 0 && strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "=") {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	name, sub := path.Base(words[0]), ""
	if len(words) > 1 {
		sub = words[1]
	}
	switch {
	case unreadable[name]:
		return askNetwork
	case name == "npx" || name == "pnpx" || name == "bunx":
		return askInstall
	case installCommands[name] != nil && installCommands[name][sub]:
		return askInstall
	case networkCommands[name]:
		return askNetwork
	case name == "cd":
		dir := "~"
		if len(words) > 1 {
			dir = words[1]
		}
		dir, ok := unquote(dir)
		if !ok || strings.HasPrefix(dir, "~") || strings.HasPrefix(dir, "$") {
			return askOutside
		}
		_, inside := relInside(worktree, *cwd, dir)
		if filepath.IsAbs(dir) {
			*cwd = dir
		} else {
			*cwd = filepath.Join(*cwd, dir)
		}
		if !inside {
			return askOutside
		}
		return ""
	case name == "git":
		return classifyGit(words[1:])
	case name == "gh":
		if sub == "pr" && len(words) > 2 && words[2] == "create" {
			return askPush
		}
		return askNetwork
	case name == "find":
		for _, w := range words[1:] {
			if w == "-delete" || w == "-exec" || w == "-execdir" {
				return askDelete
			}
		}
		return ""
	case name == "rm" || name == "rmdir" || name == "unlink":
		return classifyRemove(words[1:], worktree, *cwd, atBase)
	}
	return ""
}

func classifyGit(args []string) string {
	// Skip git's own options (-C dir, -c k=v) to reach the subcommand.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "-C" || args[0] == "-c" {
			return askNetwork // another directory or config: not readable here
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
	case "push":
		return askPush
	case "fetch", "pull", "clone", "ls-remote", "remote", "submodule":
		return askNetwork
	case "clean":
		return askDelete
	case "reset":
		if has("--hard") {
			return askDelete
		}
	case "branch":
		if has("-D", "-d", "--delete") {
			return askDelete
		}
	case "rm":
		return askDelete
	case "checkout", "restore":
		if has("--", ".") {
			return askDelete
		}
	}
	return ""
}

// classifyRemove asks for a delete of anything that existed before the
// build, and for anything it cannot place.
func classifyRemove(args []string, worktree, cwd string, atBase func(string) bool) string {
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
		rel, ok := relInside(worktree, cwd, a)
		if !ok {
			return askOutside
		}
		if rel == "." || atBase(rel) {
			return askDelete
		}
	}
	if paths == 0 {
		return askDelete
	}
	return ""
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
