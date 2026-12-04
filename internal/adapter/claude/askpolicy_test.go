//go:build !windows

package claude

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// The ask policy (Elk V2 spec, verbatim): "Elk works freely inside the
// build's folder and asks only before something leaves it: installs, network
// calls, pushes, and deletes of files that existed before the build."
func TestClassify(t *testing.T) {
	wt := filepath.FromSlash("/Users/x/wt")
	// Tracked at the build's base commit: a.txt and everything under build/.
	atBase := func(p string) bool {
		return p == "a.txt" || p == "build" || strings.HasPrefix(p, "build/")
	}
	bash := func(cmd string) (string, string) { return "Bash", `{"command":` + quote(cmd) + `}` }
	file := func(tool, path string) (string, string) { return tool, `{"file_path":` + quote(path) + `}` }

	rows := []struct {
		tool, input string
		kind        string
		ask         bool
	}{}
	add := func(tool, input, kind string, ask bool) {
		rows = append(rows, struct {
			tool, input string
			kind        string
			ask         bool
		}{tool, input, kind, ask})
	}
	free := func(tool, input string) { add(tool, input, "", false) }
	asks := func(kind string) func(string, string) {
		return func(tool, input string) { add(tool, input, kind, true) }
	}

	// Free.
	free(file("Edit", wt+"/src/a.ts"))
	free(file("Write", wt+"/src/a.ts"))
	free(file("Write", "src/relative.ts"))
	free("Read", `{"file_path":"/etc/hosts"}`)
	for _, c := range []string{"npm test", "ls", "git status", "git commit -m x", "go build ./...",
		"npm test 2>&1", "FOO=1 go test ./...", "rm b.txt", "rm -f new/thing.txt", "cd src && ls"} {
		free(bash(c))
	}
	// Install.
	for _, c := range []string{"npm install stripe", "pnpm add x", "yarn add x", "pip install x",
		"brew install x", "cargo add x", "go get x", "npm i x", "npx create-thing"} {
		asks("install")(bash(c))
	}
	// Network.
	for _, c := range []string{"curl https://x", "wget x", "git fetch", "git pull", "git clone x", "ssh h"} {
		asks("network")(bash(c))
	}
	asks("network")("WebFetch", `{"url":"https://x"}`)
	asks("network")("WebSearch", `{"query":"x"}`)
	asks("network")("mcp__github__create_issue", `{}`)
	// Push.
	for _, c := range []string{"git push", "git push -u origin b", "gh pr create --fill"} {
		asks("push")(bash(c))
	}
	// Delete: only what existed before the build (answer 5).
	for _, c := range []string{"rm a.txt", "rm -rf build", "rm build/out.o", "git clean -fd",
		"git reset --hard", "git branch -D b", "find . -delete", "rm *.txt"} {
		asks("delete")(bash(c))
	}
	// Outside the worktree.
	asks("outside")(file("Edit", "/Users/x/other/a"))
	asks("outside")(file("Write", wt+"/../a"))
	asks("outside")(bash("rm /Users/x/other/a"))
	asks("outside")(bash("cd .. && rm a.txt"))
	// Fail closed.
	for _, c := range []string{`bash -c "rm -rf /"`, "sh -c x", "eval x", "echo $(whoami)", "echo `whoami`",
		"npm test && curl x", "sudo ls", "env X=1 curl x", "ls | xargs rm", "ls\ncurl x", "echo x > /etc/y"} {
		k := "network"
		if strings.Contains(c, ">") {
			k = "outside"
		}
		asks(k)(bash(c))
	}
	asks("network")("SomeNewTool", `{}`)
	// Quotes, groups and the rest of the shell's grammar.
	asks("delete")(bash(`rm "a.txt"`))
	asks("delete")(bash(`rm 'a.txt'`))
	asks("outside")(bash(`cd "../.." && rm -rf x`))
	free(bash(`rm "b.txt"`))
	for _, c := range []string{"npm test & curl https://x", "(curl https://x)", "{ curl https://x; }",
		"if true; then curl https://x; fi", "for f in a.txt; do rm $f; done", "/usr/bin/curl https://x",
		`rm a\ b`, `rm "a"b'c'`} {
		k := "network"
		if strings.HasPrefix(c, "rm") && !strings.Contains(c, `\`) {
			k = "delete"
		}
		asks(k)(bash(c))
	}
	asks("network")(bash("timeout 5 npm install x"))
	// Claude Code's own commit recipe: a quoted heredoc read by cat is text.
	free(bash("git commit -m \"$(cat <<'EOF'\nAdd the toggle\n\nCo-Authored-By: x\nEOF\n)\""))
	asks("network")(bash("git commit -m \"$(cat <<'EOF'\nx\nEOF\n)\" && curl https://x"))
	asks("network")(bash("git commit -m \"$(cat <<EOF\n$(curl x)\nEOF\n)\""))

	for _, r := range rows {
		kind, ask := classify(r.tool, json.RawMessage(r.input), wt, atBase)
		if ask != r.ask || (r.ask && kind != r.kind) {
			t.Errorf("classify(%s %s) = (%q, %v), want (%q, %v)", r.tool, r.input, kind, ask, r.kind, r.ask)
		}
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
