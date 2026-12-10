package worktree

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const SalvageLimit int64 = 200 * 1024 * 1024

// Salvage saves uncommitted work without creating a commit or ref. A failed
// save must prevent cleanup. Repeated saves retain earlier snapshots.
func (m *Manager) Salvage(ctx context.Context, wt *Worktree, dest string) (string, error) {
	return m.salvage(ctx, wt, dest, SalvageLimit)
}

func (m *Manager) salvage(ctx context.Context, wt *Worktree, dest string, limit int64) (string, error) {
	if wt == nil || wt.Dir == "" {
		return "", nil
	}
	if _, err := os.Stat(wt.Dir); os.IsNotExist(err) {
		return "", nil
	}
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, m.git(), SafeGit(append([]string{"-C", wt.Dir}, args...)...)...)
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("salvage git %s: %w", args[0], err)
		}
		return out, nil
	}
	patch, err := git("diff", "--binary", "--no-ext-diff", "--no-textconv", "HEAD", "--")
	if err != nil {
		return "", err
	}
	untracked, err := git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	var paths []string
	for _, p := range strings.Split(string(untracked), "\x00") {
		if p == "" {
			continue
		}
		// Rein's work-record links are not agent work, and must never be followed.
		if filepath.Base(p) == ArkDir {
			continue
		}
		paths = append(paths, p)
	}
	if len(patch) == 0 && len(paths) == 0 {
		return "", nil
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".salvage-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	for name, data := range map[string][]byte{"changes.patch": patch, "HEAD": head} {
		if err := os.WriteFile(filepath.Join(tmp, name), data, 0o600); err != nil {
			return "", err
		}
	}
	root, err := os.OpenRoot(wt.Dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	var skipped bytes.Buffer
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		info, err := root.Lstat(p)
		if err != nil {
			return "", err
		}
		target := filepath.Join(tmp, "untracked", p)
		if !filepath.IsLocal(p) {
			return "", fmt.Errorf("non-local untracked path %q", p)
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			fmt.Fprintf(&skipped, "%q: unsupported file type\n", p)
			continue
		}
		if info.Size() > limit {
			fmt.Fprintf(&skipped, "%q: exceeds remaining untracked copy limit\n", p)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := root.Readlink(p)
			if err != nil {
				return "", err
			}
			if err := os.Symlink(link, target); err != nil {
				return "", err
			}
			limit -= int64(len(link))
			continue
		}
		src, err := root.Open(p)
		if err != nil {
			return "", err
		}
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600|info.Mode().Perm()&0o100)
		if err != nil {
			src.Close()
			return "", err
		}
		n, copyErr := io.Copy(dst, io.LimitReader(src, limit+1))
		src.Close()
		closeErr := dst.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if n > limit {
			if err := os.Remove(target); err != nil {
				return "", err
			}
			fmt.Fprintf(&skipped, "%q: grew beyond remaining untracked copy limit\n", p)
			continue
		}
		limit -= n
	}
	if skipped.Len() > 0 {
		if err := os.WriteFile(filepath.Join(tmp, "skipped.txt"), skipped.Bytes(), 0o600); err != nil {
			return "", err
		}
	}
	// Never overwrite a prior snapshot: a review or deferred reap may have
	// changed the worktree since the report was sent.
	if _, err := os.Lstat(dest); err == nil {
		dest = filepath.Join(dest, filepath.Base(tmp))
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return "", err
	}
	return dest, nil
}
