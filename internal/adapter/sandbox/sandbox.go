// Package sandbox starts an agent under macOS's sandbox-exec with a write
// boundary: a build on autonomy auto (Nathanael, 2026-12-07). Reads, the
// network and IPC stay open; writes are allowed only inside the build's
// worktree, the git storage a commit needs, the temp dirs, and the caches and
// agent state the adapter names.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/worktree"
)

// Exe is macOS's sandbox launcher.
const Exe = "/usr/bin/sandbox-exec"

// CacheDir is Rein's own shared package cache for sandboxed builds,
// <rein home>/caches: a build writes there, never into the person's own
// caches (~/.npm, ~/Library/Caches, ~/go/pkg/mod), which their unsandboxed
// tools read.
func CacheDir() (string, error) {
	d, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "caches"), nil
}

// CacheEnv points a build's package managers and build caches at cache.
func CacheEnv(cache string) map[string]string {
	env := map[string]string{}
	for k, sub := range map[string]string{"npm_config_cache": "npm", "npm_config_store_dir": "pnpm",
		"CARGO_HOME": "cargo", "GOMODCACHE": "go-mod", "GOCACHE": "go-build", "BUN_INSTALL_CACHE_DIR": "bun",
		"PIP_CACHE_DIR": "pip", "UV_CACHE_DIR": "uv", "XDG_CACHE_HOME": "xdg"} {
		env[k] = filepath.Join(cache, sub)
	}
	return env
}

// Profile is the SBPL for an agent working in wt: every write denied
// but those allowed, the worktree's own .git and .claude denied again, and
// deny last, so it wins (Seatbelt takes the last rule that matches). Paths
// are resolved through symlinks (/tmp, /var); a path not there yet is taken
// as given, resolved as far as it exists.
func Profile(ctx context.Context, wt string, allow, deny []string) (string, error) {
	// The worktree, and its .git and .claude, which are denied by path: a
	// link there would carry the deny somewhere else.
	for _, p := range []string{wt, filepath.Join(wt, ".git"), filepath.Join(wt, ".claude")} {
		if err := notLink(p); err != nil {
			return "", err
		}
	}
	// Every root, before git is asked anything: a linked one writes no
	// profile, whatever state the repository is in.
	for _, p := range allow {
		if err := notLink(strings.TrimSuffix(p, "*")); err != nil {
			return "", err
		}
	}
	work, err := filepath.EvalSymlinks(wt)
	if err != nil {
		return "", err
	}
	git, err := GitWritePaths(ctx, work)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n")
	// A path ending in * is every path it starts (~/.claude.json and the
	// files Claude Code writes beside it); any other, the path and all
	// under it.
	rule := func(verb, path string) error {
		prefix := strings.HasSuffix(path, "*")
		path = resolve(strings.TrimSuffix(path, "*"))
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\n\"\\") {
			return fmt.Errorf("sandbox: cannot write a rule for %q", path)
		}
		if prefix {
			fmt.Fprintf(&b, "(%s file-write* (regex #\"^%s\"))\n", verb, regexp.QuoteMeta(path))
		} else {
			fmt.Fprintf(&b, "(%s file-write* (subpath %s))\n", verb, strconv.Quote(path))
		}
		return nil
	}
	temps := []string{"/private/tmp", os.TempDir()}
	roots := append(append([]string{work}, git...), allow...)
	for _, p := range append(roots, temps...) {
		if err := rule("allow", p); err != nil {
			return "", err
		}
	}
	if len(git) > 0 {
		// A commit, and deleting a branch, lock and rewrite packed-refs:
		// exactly these three names, never resolved (a link planted there
		// must not move the rule), under the common dir, already resolved.
		common := filepath.Dir(git[0])
		if strings.ContainsAny(common, "\n\"\\") {
			return "", fmt.Errorf("sandbox: cannot write a rule for %q", common)
		}
		fmt.Fprintf(&b, "(allow file-write* (regex #\"^%s/packed-refs(\\.lock|\\.new)?$\"))\n", regexp.QuoteMeta(common))
	}
	// Each root itself stays put: what is under it is writable, but the root
	// cannot be moved, removed or swapped for a link that the next profile
	// would resolve through (the re-check of rein#129).
	for _, p := range roots {
		if strings.HasSuffix(p, "*") {
			continue
		}
		if err := notLink(p); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "(deny file-write* (literal %s))\n", strconv.Quote(resolve(p)))
	}
	// The per-user temp and cache dirs, whatever TMPDIR says; the devices
	// a shell and node open for writing.
	b.WriteString("(allow file-write* (regex #\"^/private/var/folders/[^/]+/[^/]+/[TC]/\")\n" +
		"  (literal \"/dev/null\") (literal \"/dev/zero\") (literal \"/dev/dtracehelper\") (literal \"/dev/ptmx\")\n" +
		"  (regex #\"^/dev/tty\") (subpath \"/dev/fd\"))\n")
	for _, p := range append([]string{filepath.Join(work, ".git"), filepath.Join(work, ".claude")}, deny...) {
		if err := rule("deny", p); err != nil {
			return "", err
		}
	}
	// Rein's own temp dirs (a session's settings and MCP config, snapshot
	// profiles), this build's and every other's.
	for _, t := range temps {
		fmt.Fprintf(&b, "(deny file-write* (regex #\"^%s/rein-\"))\n", regexp.QuoteMeta(resolve(t)))
	}
	// No AppleEvents: a sandboxed agent cannot script other apps (Terminal,
	// Finder, System Events) into doing what it may not.
	b.WriteString("(deny appleevent-send)\n(deny mach-lookup (global-name \"com.apple.coreservices.appleevents\"))\n")
	return b.String(), nil
}

// ErrSymlinkRoot is a write root that is a symbolic link: the profile would
// allow wherever it points, so no profile is written. A build in a linked
// worktree does not start.
var ErrSymlinkRoot = errors.New("sandbox: a write root is a symbolic link")

// notLink fails when path itself is a symbolic link; a path not there yet,
// or one below a link (/tmp, /var), passes.
func notLink(path string) error {
	if fi, err := os.Lstat(filepath.Clean(path)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlinkRoot, path)
	}
	return nil
}

// Wrap is argv run under profile, once a trial run shows sandbox-exec is
// there and takes the profile. The profile goes on the command line, never
// in a file the agent could rewrite before a resume.
func Wrap(ctx context.Context, profile string, argv []string) ([]string, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("sandbox: not available on %s", runtime.GOOS)
	}
	if out, err := exec.CommandContext(ctx, Exe, "-p", profile, "/usr/bin/true").CombinedOutput(); err != nil {
		why := strings.Join(strings.Fields(string(out)), " ")
		if len(why) > 300 {
			why = why[:300] + "…"
		}
		return nil, fmt.Errorf("sandbox: %s does not start with the profile: %w: %s", Exe, err, why)
	}
	return append([]string{Exe, "-p", profile}, argv...), nil
}

// resolve is path with its symlinks resolved as far as it exists.
func resolve(path string) string {
	path = filepath.Clean(path)
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	if dir := filepath.Dir(path); dir != path {
		return filepath.Join(resolve(dir), filepath.Base(path))
	}
	return path
}

// GitWritePaths is the git storage a linked worktree's commits write: the
// shared objects, refs and ref logs, and the worktree's own git dir (its
// index and HEAD). Never the whole common dir: that would expose other
// worktrees' indexes and the repository's configuration and hooks.
func GitWritePaths(ctx context.Context, dir string) ([]string, error) {
	resolveGit := func(flag string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", worktree.SafeGit("rev-parse", "--path-format=absolute", flag)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.Output()
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok && strings.Contains(string(e.Stderr), "not a git repository") {
				return "", nil
			}
			return "", fmt.Errorf("sandbox: resolve worktree git metadata: %w", err)
		}
		path, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
		if err != nil {
			return "", err
		}
		if strings.ContainsAny(path, "*?[") || strings.TrimSpace(path) != path {
			return "", fmt.Errorf("sandbox: git path cannot be represented by sandbox: %q", path)
		}
		return path, nil
	}
	common, err := resolveGit("--git-common-dir")
	if err != nil {
		return nil, err
	}
	if common == "" {
		return []string{}, nil
	}
	gitDir, err := resolveGit("--git-dir")
	if err != nil {
		return nil, err
	}
	paths := []string{filepath.Join(common, "objects"), filepath.Join(common, "refs"), filepath.Join(common, "logs", "refs")}
	if gitDir != common {
		paths = append(paths, gitDir)
	}
	return paths, nil
}
