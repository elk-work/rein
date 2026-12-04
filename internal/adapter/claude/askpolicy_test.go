//go:build !windows

package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The ask policy (Elk V2 spec, verbatim): "Elk works freely inside the
// build's folder and asks only before something leaves it: installs, network
// calls, pushes, and deletes of files that existed before the build." It
// fails closed: a short list of local, read-or-build commands runs free, and
// everything else asks.

type policyRow struct {
	tool, input string
	kind        string
	ask         bool
}

func bashInput(cmd string) string  { return `{"command":` + quote(cmd) + `}` }
func fileInput(path string) string { return `{"file_path":` + quote(path) + `}` }

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// policyWorktree is a real folder, so symlinks and case resolve as on disk.
func policyWorktree(t *testing.T) string {
	t.Helper()
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func checkRows(t *testing.T, wt string, atBase func(string) bool, rows []policyRow) {
	t.Helper()
	for _, r := range rows {
		kind, ask := classify(r.tool, json.RawMessage(r.input), wt, atBase)
		if ask != r.ask || (r.ask && kind != r.kind) {
			t.Errorf("classify(%s %s) = (%q, %v), want (%q, %v)", r.tool, r.input, kind, ask, r.kind, r.ask)
		}
	}
}

// Tracked at the build's base commit: a.txt, README.md, src/main.go, and
// everything under build/.
func baseFiles(p string) bool {
	return p == "a.txt" || p == "README.md" || p == "src" || p == "src/main.go" ||
		p == "build" || strings.HasPrefix(p, "build/")
}

func TestClassify(t *testing.T) {
	wt := policyWorktree(t)
	var rows []policyRow
	free := func(tool, input string) { rows = append(rows, policyRow{tool, input, "", false}) }
	asks := func(kind string) func(string, string) {
		return func(tool, input string) { rows = append(rows, policyRow{tool, input, kind, true}) }
	}

	// Free: reading, planning, and the short list of local commands.
	free("Edit", fileInput(wt+"/src/a.ts"))
	free("Write", fileInput("src/relative.ts"))
	free("Read", `{"file_path":"/etc/hosts"}`)
	for _, c := range []string{"ls", "ls -la src", "cat a.txt", "head -5 a.txt", "grep -rn x .", "rg x",
		"find . -name '*.go'", "git status", "git diff", "git log --oneline", "git show HEAD", "git add .",
		"git commit -m x", "git branch", "git branch new", "git checkout -b feat", "git switch main", "git stash",
		"npm test", "npm run build", "npm run lint", "go build ./...", "go test ./...", "go vet ./...",
		"swift build", "swift test", "python -m pytest", "pytest", "make", "make test", "make build",
		"mkdir -p src/x", "touch src/b.ts", "cp a.txt src/a.txt", "mv src/b.ts src/c.ts",
		"rm b.txt", "rm -f new/thing.txt", "cd src && ls", "npm test 2>&1", "FOO=1 go test ./...",
		"git commit -m \"$(cat <<'EOF'\nAdd the toggle\n\nCo-Authored-By: x\nEOF\n)\""} {
		free("Bash", bashInput(c))
	}

	// Install.
	for _, c := range []string{"npm install stripe", "pnpm add x", "yarn add x", "pip install x",
		"python -m pip install requests", "brew install x", "cargo add x", "go get x", "npm i x", "npx create-thing"} {
		asks("install")("Bash", bashInput(c))
	}
	// Network, the default for whatever is not on the list.
	for _, c := range []string{"curl https://x", "wget x", "git fetch", "git pull", "git clone x", "ssh h",
		"python3 script.py", "node server.js", "make deploy", "ln -s /Users/someone h", "tee x",
		"bash -c x", "sh -c x", "eval x", "echo $(whoami)", "echo `whoami`", "npm test && curl x",
		"sudo ls", "env X=1 curl x", "timeout 5 npm test", "ls | xargs rm", "ls\ncurl x",
		"npm test & curl https://x", "(curl https://x)", "{ curl https://x; }", "if true; then ls; fi",
		"/usr/bin/curl https://x", "SomeUnknownCommand"} {
		asks("network")("Bash", bashInput(c))
	}
	asks("network")("WebFetch", `{"url":"https://x"}`)
	asks("network")("WebSearch", `{"query":"x"}`)
	asks("network")("mcp__github__create_issue", `{}`)
	asks("network")("SomeNewTool", `{}`)
	// Push.
	for _, c := range []string{"git push", "git push -u origin b", "gh pr create --fill", `"git" push`,
		`\git push`, "! git push", "npm publish", "docker push x"} {
		asks("push")("Bash", bashInput(c))
	}
	// Delete: only what existed before the build (answer 5).
	for _, c := range []string{"rm a.txt", `rm "a.txt"`, "rm 'a.txt'", "rm -rf build", "rm build/out.o",
		"git clean -fd", "git reset --hard", "git branch -D b", "find . -delete", "rm *.txt",
		"truncate -s0 README.md", "cd src && rm main.go", "git checkout -- a.txt", "git rm a.txt"} {
		asks("delete")("Bash", bashInput(c))
	}
	// Outside the worktree.
	asks("outside")("Edit", fileInput("/Users/x/other/a"))
	asks("outside")("Write", fileInput(wt+"/../a"))
	asks("outside")("Write", fileInput(wt+"/.claude/settings.json"))
	asks("outside")("Edit", fileInput(".claude/settings.local.json"))
	for _, c := range []string{"rm /Users/x/other/a", "cd .. && rm a.txt", `cd "../.." && rm -rf x`,
		"mv README.md /tmp/x", "cp README.md /Users/someone/.zshrc", "mkdir /tmp/x", "echo x > /etc/y"} {
		asks("outside")("Bash", bashInput(c))
	}
	checkRows(t, wt, baseFiles, rows)
}

// A symlink inside the worktree that points out of it is outside.
func TestClassifyResolvesSymlinks(t *testing.T) {
	wt := policyWorktree(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(wt, "escape")); err != nil {
		t.Fatal(err)
	}
	checkRows(t, wt, baseFiles, []policyRow{
		{"Write", fileInput(wt + "/escape/x"), "outside", true},
		{"Write", fileInput("escape/new/deeper.txt"), "outside", true},
		{"Bash", bashInput("rm escape/x"), "outside", true},
	})
}

// macOS file names are case-insensitive: readme.md is README.md.
func TestClassifyFoldsCaseOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("case folding is macOS's")
	}
	wt := policyWorktree(t)
	// The session's atBase folds case on macOS (trackedAtBase).
	p := newAskPolicy(wt, func(f string) bool { return strings.EqualFold(f, "README.md") })
	kind, ask := p.classify("Bash", json.RawMessage(bashInput("rm readme.md")))
	if !ask || kind != "delete" {
		t.Errorf("rm readme.md = (%q, %v), want a delete ask", kind, ask)
	}
	kind, ask = p.classify("Write", json.RawMessage(fileInput(strings.ToUpper(wt)+"/x")))
	if ask {
		t.Errorf("the worktree named in another case read as outside: %q", kind)
	}
}

// The Bash tool keeps its working directory from one call to the next, so
// the policy does too.
func TestClassifyFollowsTheSessionsDirectory(t *testing.T) {
	wt := policyWorktree(t)
	if err := os.MkdirAll(filepath.Join(wt, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := newAskPolicy(wt, baseFiles)
	if _, ask := p.classify("Bash", json.RawMessage(bashInput("cd src"))); ask {
		t.Fatal("cd src asked")
	}
	if kind, ask := p.classify("Bash", json.RawMessage(bashInput("rm main.go"))); !ask || kind != "delete" {
		t.Errorf("rm main.go after cd src = (%q, %v), want a delete ask", kind, ask)
	}
	if _, ask := p.classify("Bash", json.RawMessage(bashInput("rm a.txt"))); ask {
		t.Error("rm a.txt in src (not tracked there) asked")
	}
	// An asked command moves the directory only once it is allowed.
	kind, ask := p.classify("Bash", json.RawMessage(bashInput("cd /tmp")))
	if !ask || kind != "outside" {
		t.Fatalf("cd /tmp = (%q, %v)", kind, ask)
	}
	if _, ask := p.classify("Bash", json.RawMessage(bashInput("rm a.txt"))); ask {
		t.Error("an unanswered cd moved the directory")
	}
	p.classify("Bash", json.RawMessage(bashInput("cd /tmp")))
	p.allowed()
	if kind, _ := p.classify("Bash", json.RawMessage(bashInput("rm a.txt"))); kind != "outside" {
		t.Errorf("after an allowed cd /tmp, rm a.txt = %q, want outside", kind)
	}
}
