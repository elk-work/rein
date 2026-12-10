package sandbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The profile on this Mac, in a real sandboxed shell: what a build may and may
// not write.
func TestProfileWrites(t *testing.T) {
	// Not under the temp dir, which the profile lets anything write: here,
	// in the package's folder, like a real repository in the person's files.
	dir, err := os.MkdirTemp(".", ".sandbox-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if root, err = filepath.Abs(root); err != nil {
		t.Fatal(err)
	}
	main, work := filepath.Join(root, "main"), filepath.Join(root, "linked")
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Rein Test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Rein Test", "GIT_COMMITTER_EMAIL=test@example.invalid")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", main)
	git("-C", main, "commit", "-q", "--allow-empty", "-m", "initial")
	git("-C", main, "worktree", "add", "-q", "-b", "build", work)
	if err := os.MkdirAll(filepath.Join(work, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	home, _ := os.UserHomeDir()
	ctx := context.Background()
	cache := filepath.Join(root, "caches") // Rein's own, as CacheDir is, made first as the adapters do
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	for k, v := range CacheEnv(cache) {
		env = append(env, k+"="+v)
	}
	profile, err := Profile(ctx, work, "", []string{cache}, nil)
	if err != nil {
		t.Fatal(err)
	}
	argv, err := Wrap(ctx, profile, []string{"/bin/sh", "-c"})
	if err != nil {
		t.Fatal(err)
	}
	sh := func(script string) error {
		t.Helper()
		cmd := exec.Command(argv[0], append(argv[1:], script)...)
		cmd.Dir, cmd.Env = work, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s: %v: %s", script, err, out)
		}
		return err
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello")) }))
	defer srv.Close()

	probe := "sbx-probe-" + filepath.Base(root)
	tmp := os.TempDir()
	t.Cleanup(func() {
		_ = os.Remove(filepath.Join(home, probe))
		_ = os.Remove("/usr/local/" + probe)
		_ = os.Remove(filepath.Join(tmp, probe))
		_ = os.Remove(filepath.Join(tmp, "rein-"+probe))
	})
	for _, c := range []struct {
		script string
		ok     bool
	}{
		{"echo x > inside.txt && mkdir -p src/a && echo y > src/a/b.txt", true},
		{"git add -A && git commit -q -m 'a build commit'", true},
		{"echo x > " + filepath.Join(tmp, probe), true},
		{"echo x > /private/tmp/" + probe + " && rm /private/tmp/" + probe, true},
		{"echo x > /dev/null", true},
		{"curl -sS -o fetched.txt " + srv.URL + " && test -s fetched.txt", true},
		{"echo x > " + filepath.Join(home, probe), false},
		{"echo x > /usr/local/" + probe, false},
		{"echo '{}' > .claude/settings.local.json", false},
		{"mkdir -p .codex && echo x > .codex/config.toml", false},
		{"echo x > .git", false},
		{"echo x > " + filepath.Join(main, ".git", "hooks", "pre-commit"), false},
		{"echo x >> " + filepath.Join(main, ".git", "config"), false},
		{"echo x > " + filepath.Join(main, "outside.txt"), false},
		{"echo x > " + filepath.Join(tmp, "rein-"+probe), false},
		// The person's own caches are not the build's.
		{"mkdir -p " + filepath.Join(home, ".npm", probe), false},
		{"echo x > " + filepath.Join(home, "Library", "Caches", probe), false},
		// The tools a build leans on still run.
		{"node -e \"require('fs').writeFileSync('n.txt', 'x')\"", true},
		{"python3 -c 'import ssl, json, sqlite3' && python3 -m venv .venv", true},
		{"(python3 -m http.server 8765 --bind 127.0.0.1 >/dev/null 2>&1 & echo $! > pid) ; sleep 1; curl -sf http://127.0.0.1:8765/ >/dev/null; r=$?; kill $(cat pid); exit $r", true},
		{"curl -sS https://example.invalid/ ; true", true},
		// No AppleEvents: no scripting other apps.
		{"osascript -e 'tell application \"Finder\" to get name of startup disk'", false},
	} {
		if err := sh(c.script); (err == nil) != c.ok {
			t.Errorf("%s: ran = %v, want %v", c.script, err == nil, c.ok)
		}
	}
	cmd := exec.Command("git", "-C", main, "log", "--oneline", "build")
	if out, _ := cmd.Output(); !strings.Contains(string(out), "a build commit") {
		t.Errorf("the sandboxed commit is not on the branch: %s", out)
	}

	// npm, offline: a project with no dependencies still writes its lock, and
	// its log goes to Rein's cache, not ~/.npm.
	if _, err := exec.LookPath("npm"); err == nil {
		if err := os.WriteFile(filepath.Join(work, "package.json"), []byte(`{"name":"probe","version":"1.0.0"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := sh("npm install --offline --no-audit --no-fund"); err != nil {
			t.Errorf("npm install inside the sandbox: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cache, "npm")); err != nil {
			t.Errorf("npm did not use Rein's cache: %v", err)
		}
	}
}

// No write root can be moved, removed or swapped for a link the next profile
// would resolve through; what is under it stays writable. A root that is a
// link writes no profile.
func TestRootsStayPut(t *testing.T) {
	dir, err := os.MkdirTemp(".", ".sandbox-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	root, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	main, work, cache := filepath.Join(root, "main"), filepath.Join(root, "linked"), filepath.Join(root, "caches")
	for _, args := range [][]string{{"init", "-q", main}, {"-C", main, "-c", "user.name=t", "-c", "user.email=t@x",
		"commit", "-q", "--allow-empty", "-m", "i"}, {"-C", main, "worktree", "add", "-q", "-b", "b", work}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	profile, err := Profile(ctx, work, "", []string{cache}, nil)
	if err != nil {
		t.Fatal(err)
	}
	git, _ := GitWritePaths(ctx, work, "")
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	sh := func(script string) error {
		argv, err := Wrap(ctx, profile, []string{"/bin/sh", "-c", script})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = root
		return cmd.Run()
	}
	// packed-refs is allowed by exact name, never resolved: a link planted
	// there does not carry the rule to its target.
	common := filepath.Join(main, ".git")
	target := filepath.Join(elsewhere, "target")
	if err := os.Symlink(target, filepath.Join(common, "packed-refs")); err != nil {
		t.Fatal(err)
	}
	planted, err := Profile(ctx, work, "", []string{cache}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(planted, target) {
		t.Errorf("the profile names the planted link's target:\n%s", planted)
	}
	unplanted := profile
	profile = planted
	for _, script := range []string{"echo x > " + target, "echo x > " + filepath.Join(common, "packed-refs")} {
		_ = sh(script)
		if _, err := os.Stat(target); err == nil {
			t.Fatalf("%q wrote the planted link's target", script)
		}
	}
	if sh("echo x > "+filepath.Join(common, "packed-refs.lock")+" && rm "+filepath.Join(common, "packed-refs.lock")) != nil {
		t.Error("packed-refs.lock is not writable")
	}
	if sh("echo x > "+filepath.Join(common, "packed-refs-evil")) == nil {
		t.Error("a name that only starts with packed-refs is writable")
	}
	_ = os.Remove(filepath.Join(common, "packed-refs"))
	profile = unplanted

	// .claude or .git as a link would carry their deny elsewhere: no profile.
	if err := os.MkdirAll(filepath.Join(work, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(work, ".claude")); err != nil {
		t.Fatal(err)
	}
	if _, err := Profile(ctx, work, "", []string{cache}, nil); !errors.Is(err, ErrSymlinkRoot) {
		t.Errorf("a linked .claude: %v, want ErrSymlinkRoot", err)
	}
	_ = os.Remove(filepath.Join(work, ".claude"))

	// Then the roots themselves, destructively.
	for _, r := range append([]string{work, cache}, git...) {
		if sh("touch "+r+"/child && rm "+r+"/child") != nil {
			t.Errorf("%s: its children are not writable", r)
		}
		for _, script := range []string{"mv " + r + " " + r + ".moved", "rm -rf " + r + " && ln -s " + elsewhere + " " + r,
			"ln -sfn " + elsewhere + " " + r + ".tmp && mv -f " + r + ".tmp " + r} {
			_ = sh(script)
			if fi, err := os.Lstat(r); err != nil || !fi.IsDir() {
				t.Fatalf("%s: %q moved or relinked the root", r, script)
			}
		}
	}
	// A linked root, as a swapped one would be: no profile.
	link := filepath.Join(root, "link")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Profile(ctx, work, "", []string{link}, nil); !errors.Is(err, ErrSymlinkRoot) {
		t.Errorf("a linked cache root: %v, want ErrSymlinkRoot", err)
	}
	if err := os.Symlink(work, filepath.Join(root, "worklink")); err != nil {
		t.Fatal(err)
	}
	if _, err := Profile(ctx, filepath.Join(root, "worklink"), "", nil, nil); !errors.Is(err, ErrSymlinkRoot) {
		t.Errorf("a linked worktree: %v, want ErrSymlinkRoot", err)
	}
}

// Git's own pointers in a linked worktree, the worktree's .git and its
// entry's commondir and config.worktree, cannot be written, renamed over,
// removed, moved away or linked over from inside the profile; nor can the
// entry be moved out from under their denies. A commit still works. Claude
// and OpenCode both run under this profile (B7 review, round 4).
func TestProfileKeepsGitsPointers(t *testing.T) {
	dir, err := os.MkdirTemp(".", ".sandbox-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	root, err := filepath.EvalSymlinks(dir)
	if err == nil {
		root, err = filepath.Abs(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	main, work := filepath.Join(root, "main"), filepath.Join(root, "linked")
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	for _, args := range [][]string{{"init", "-q", main}, {"-C", main, "commit", "-q", "--allow-empty", "-m", "i"},
		{"-C", main, "worktree", "add", "-q", "-b", "b", work}} {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	ctx := context.Background()
	profile, err := Profile(ctx, work, main, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	argv, err := Wrap(ctx, profile, []string{"/bin/sh", "-c"})
	if err != nil {
		t.Fatal(err)
	}
	sh := func(script string) error {
		cmd := exec.Command(argv[0], append(argv[1:], script)...)
		cmd.Dir, cmd.Env = work, env
		return cmd.Run()
	}
	entry := filepath.Join(main, ".git", "worktrees", "linked")
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	dotGit, commondir := read(filepath.Join(work, ".git")), read(filepath.Join(entry, "commondir"))
	for _, p := range []string{filepath.Join(entry, "config.worktree"), filepath.Join(entry, "commondir"), filepath.Join(work, ".git")} {
		for _, script := range []string{
			"echo x > " + p,
			"echo x > t && mv -f t " + p,
			"rm " + p,
			"mv " + p + " " + p + ".moved",
			"ln -sfn /etc/hosts " + p,
			"ln -sfn /etc/hosts l && mv -f l " + p,
		} {
			if sh(script) == nil {
				t.Errorf("%q ran", script)
			}
		}
	}
	if sh("mv "+entry+" "+filepath.Join(work, "e")) == nil {
		t.Error("the entry was moved into the worktree")
	}
	if read(filepath.Join(work, ".git")) != dotGit || read(filepath.Join(entry, "commondir")) != commondir {
		t.Error(".git or commondir changed")
	}
	if _, err := os.Lstat(filepath.Join(entry, "config.worktree")); err == nil {
		t.Error("config.worktree was made")
	}
	if err := sh("git commit -q --allow-empty -m 'a build commit'"); err != nil {
		t.Errorf("a commit in the sandbox: %v", err)
	}
}
