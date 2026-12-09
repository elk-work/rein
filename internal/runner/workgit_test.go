//go:build !windows

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/worktree"
)

// marker is a script that leaves a file when it runs, and that file.
func marker(t *testing.T, dir string) (script, ran string) {
	t.Helper()
	script, ran = filepath.Join(dir, "agent.sh"), filepath.Join(dir, "agent-ran")
	writeMode(t, script, "#!/bin/sh\ntouch '"+ran+"'\ncat\n", 0o755)
	return script, ran
}

func ranIt(ran string) bool {
	_, err := os.Stat(ran)
	_ = os.Remove(ran)
	return err == nil
}

// The ship's status and a build's Changes run outside any sandbox. A clean
// filter the agent defines in a config it can reach from its worktree, the
// entry's config.worktree or a config behind a rewritten commondir, runs as
// the person under plain git; under Rein's it never runs (B7 review, round
// 4). Each route checks first that plain git does run it.
func TestShipAndChangesRunNoFilterTheAgentPlanted(t *testing.T) {
	for _, route := range []string{"config-worktree", "commondir"} {
		t.Run(route, func(t *testing.T) {
			r := newShipRig(t)
			wt := r.wt
			script, ran := marker(t, r.dir)
			entry := sh(t, wt.Dir, "rev-parse", "--path-format=absolute", "--git-dir")
			common := sh(t, r.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
			filter := "[filter \"x\"]\n\tclean = " + script + "\n"
			switch route {
			case "config-worktree":
				sh(t, r.repo, "config", "extensions.worktreeConfig", "true") // `git sparse-checkout` sets it
				writeMode(t, filepath.Join(entry, "config.worktree"), filter, 0o644)
			case "commondir":
				fake := filepath.Join(wt.Dir, "x")
				_ = os.MkdirAll(filepath.Join(fake, "objects", "info"), 0o755)
				writeMode(t, filepath.Join(fake, "objects", "info", "alternates"), filepath.Join(common, "objects")+"\n", 0o644)
				if out, err := exec.Command("cp", "-R", filepath.Join(common, "refs"), fake).CombinedOutput(); err != nil {
					t.Fatalf("cp: %v %s", err, out)
				}
				writeMode(t, filepath.Join(fake, "config"), "[core]\n\trepositoryformatversion = 0\n"+filter, 0o644)
				writeMode(t, filepath.Join(entry, "commondir"), fake+"\n", 0o644)
			}
			// The filter named for a tracked file, edited to the same size,
			// so git compares content.
			writeMode(t, filepath.Join(wt.Dir, ".gitattributes"), "*.css filter=x\n", 0o644)
			css := filepath.Join(wt.Dir, "dark.css")
			writeMode(t, css, "BODY{}\n", 0o644)
			later := time.Now().Add(time.Hour)
			_ = os.Chtimes(css, later, later)

			plain := exec.Command("git", worktree.SafeGit("--no-optional-locks", "status", "--porcelain")...)
			plain.Dir = wt.Dir
			_ = plain.Run()
			if !ranIt(ran) {
				t.Fatal("control: the old status did not run the filter, so the test proves nothing")
			}
			if got := r.ship(); got.PRURL != "" {
				t.Errorf("ship = %+v, want the uncommitted edit refused", got)
			}
			if ranIt(ran) {
				t.Error("the ship's status ran the agent's filter")
			}
			changes, err := buildChanges(context.Background(), wt, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ranIt(ran) {
				t.Error("reading the Changes ran the agent's filter")
			}
			if changeFor(changes, "dark.css") == nil {
				t.Errorf("Changes = %+v, want dark.css", changes)
			}
		})
	}
}

// A nested repository the agent adds as a submodule, with core.fsmonitor in
// its own config: the Changes' diff ran it as the person (no SafeGit).
func TestChangesRunNoSubmoduleMonitor(t *testing.T) {
	r := newShipRig(t)
	wt := r.wt
	script, ran := marker(t, r.dir)
	sub := filepath.Join(wt.Dir, "sub")
	sh(t, r.dir, "init", "-q", sub)
	writeMode(t, filepath.Join(sub, "s"), "s\n", 0o644)
	sh(t, sub, "add", "s")
	sh(t, sub, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-qm", "s")
	sh(t, sub, "config", "core.fsmonitor", script)
	sh(t, wt.Dir, "add", "sub")
	_ = ranIt(ran)
	writeMode(t, filepath.Join(sub, "s"), "dirty\n", 0o644)

	plain := exec.Command("git", "-C", wt.Dir, "-c", "core.quotepath=off", "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", wt.BaseSHA)
	_ = plain.Run()
	if !ranIt(ran) {
		t.Fatal("control: the old diff did not run the monitor, so the test proves nothing")
	}
	if _, err := buildChanges(context.Background(), wt, nil); err != nil {
		t.Fatal(err)
	}
	if ranIt(ran) {
		t.Error("reading the Changes ran the submodule's file monitor")
	}
}

// Rein's own git directory for a worktree read is gone once the read is, and
// a worktree whose .git names another repository's entry is refused.
func TestWorkGitCleansUpAndRefusesAForeignEntry(t *testing.T) {
	r := newShipRig(t)
	env, done, err := r.wt.WorkGit(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	tmp, _ := strings.CutPrefix(env[0], "GIT_DIR=")
	if !strings.HasPrefix(filepath.Base(tmp), "rein-") {
		t.Errorf("GIT_DIR %s is not in a rein- folder a sandbox cannot write", tmp)
	}
	done()
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("%s is still there: %v", tmp, err)
	}

	other := filepath.Join(r.dir, "other")
	sh(t, r.dir, "init", "-q", other)
	sh(t, other, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "i")
	sh(t, other, "worktree", "add", "-q", "-b", "o", filepath.Join(r.dir, "otherwt"))
	foreign := sh(t, filepath.Join(r.dir, "otherwt"), "rev-parse", "--path-format=absolute", "--git-dir")
	writeMode(t, filepath.Join(r.wt.Dir, ".git"), "gitdir: "+foreign+"\n", 0o644)
	if _, _, err := r.wt.WorkGit(context.Background(), ""); err == nil {
		t.Error("WorkGit took another repository's entry")
	}
}
