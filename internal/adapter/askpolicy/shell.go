package askpolicy

import (
	"os/exec"
	"strings"
)

// TrackedAt reports every file tracked at base, and every directory one lies
// under. With no base, or one git cannot read, everything counts as existing,
// so every delete asks.
func TrackedAt(worktree, base string) func(string) bool {
	all := func(string) bool { return true }
	if base == "" {
		return all
	}
	out, err := exec.Command("git", "-C", worktree, "ls-tree", "-r", "-z", "--name-only", base).Output()
	if err != nil {
		return all
	}
	// Folded on macOS, whose file names ignore case (foldCase).
	set := map[string]bool{}
	for _, p := range strings.Split(foldCase(string(out)), "\x00") {
		for p != "" && !set[p] {
			set[p] = true
			i := strings.LastIndexByte(p, '/')
			if i < 0 {
				break
			}
			p = p[:i]
		}
	}
	return func(p string) bool { return set[foldCase(p)] }
}

// ShellAsk is a live build's ask policy for one shell command, for another
// runtime whose shell tool runs a command line in a directory (opencode): the
// ask kind (install, network, push, delete, outside), or "" when it runs free.
// dir is the command's working directory, relative to the worktree or
// absolute; empty is the worktree.
//
// A directory outside the worktree is an outside ask, whatever the command.
func ShellAsk(worktree, baseSHA, dir, command string) string {
	p := New(worktree, TrackedAt(worktree, baseSHA))
	cwd, in := p.cwdInside(dir)
	if !in {
		return Outside
	}
	p.cwd = cwd
	kind, _ := p.command(command)
	return kind
}

// ShellUnattended reports whether a shell command ShellAsk asks about may be
// answered without the person on autonomy auto: the strict allowlist
// (unattended.go), never the ask kind alone.
func ShellUnattended(worktree, dir, command string) bool {
	p := New(worktree, func(string) bool { return true })
	cwd, in := p.cwdInside(dir)
	return in && p.unattendedCommand(cwd, command)
}

// ShellLeaves reports whether a shell command may send work or data off this
// Mac: a push or an upload in any part of it, or a word that reads as one
// in a line the policy cannot read (mayLeave); a fetch that sends only to
// this Mac does not count. A sandboxed build on auto asks the person only
// for these.
func ShellLeaves(worktree, dir, command string) bool {
	p := New(worktree, func(string) bool { return true })
	p.cwd, _ = p.cwdInside(dir)
	kind, _ := p.command(command)
	return p.sends || mayLeave(command, kind != Unknown)
}

// SendsAs is what a command that sends does, for its card: "push" when it
// pushes, else "upload"; "" when sends is false.
func SendsAs(sends bool, command string) string {
	if !sends {
		return ""
	}
	words := shellWords(proseless(command)) // a label only: a message saying push is not one
	for i, w := range words {
		if w == "push" && (i == 0 || words[i-1] != "stash") {
			return "push"
		}
	}
	return "upload"
}
