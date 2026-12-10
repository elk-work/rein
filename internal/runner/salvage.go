package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/runlog"
	"github.com/elk-work/rein/internal/worktree"
)

func (r *Runner) salvage(ctx context.Context, wt *worktree.Worktree) (string, error) {
	var dir string
	if r.opts.Logs != nil {
		dir = r.opts.Logs.Dir
	} else {
		home, err := config.Dir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, "log", runlog.DirName)
	}
	path, err := r.opts.Worktrees.Salvage(ctx, wt, filepath.Join(dir, wt.RunID+".salvage"))
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", nil
	}
	return fmt.Sprintf("Uncommitted work saved at %s.", path), nil
}

func (qr *queueRunner) salvage(wt *worktree.Worktree) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	note, err := qr.r.salvage(ctx, wt)
	if note != "" {
		qr.logf("%s", note)
		qr.log.Runner(runlog.KindNote, "%s", note)
	}
	return note, err
}

// Reports precede deferred cleanup. Save now so the report can name an
// existing snapshot; cleanup saves again in case anything changed meanwhile.
func (qr *queueRunner) salvageReport() string {
	m := qr.log.Meta()
	if m.Worktree == "" || qr.r.opts.KeepWorktrees {
		return ""
	}
	note, err := qr.salvage(&worktree.Worktree{Dir: m.Worktree, RunID: m.RunID})
	if err != nil {
		note = fmt.Sprintf("Could not save uncommitted work; cleanup will retry and keep the worktree if saving still fails: %v", err)
		qr.log.Runner(runlog.KindNote, "%s", note)
	}
	return note
}
