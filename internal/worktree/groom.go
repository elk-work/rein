package worktree

import (
	"encoding/json"
	"html"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Groom deletes the build output of run worktrees Rein has already reaped,
// and nothing else (the Elk app's "Clean up build files"). A piece of build
// output belongs to a run only by the path recorded inside it:
//
//   - an Xcode DerivedData folder, by its info.plist WorkspacePath;
//   - a dev-build wrapper cache entry (this Mac's DeveloperGroom tool, not on
//     customer machines), by its owner.json source, retired through the
//     tool's own `dev-storage retire <path> --apply` so its locks hold.
//
// It is eligible only when that path is inside the work root and no longer
// exists: a live run always has its worktree, and a person's own checkout is
// never under the work root. Names and ages are never consulted. Shared
// package caches, archives and simulators are never looked at.
//
// A nil *Groom on the [Manager] does nothing.
type Groom struct {
	DerivedData string // e.g. ~/Library/Developer/Xcode/DerivedData; "" skips
	DevEntries  string // e.g. ~/Library/Caches/DeveloperGroom/entries; "" skips
	DevStorage  string // the dev-storage program; "" skips those entries
	StatsPath   string // where the bytes freed are recorded; "" skips
	Enabled     func() bool
	Logf        func(string, ...any)

	mu sync.Mutex
}

// DefaultGroom is the groom for this user's home: Xcode's default
// DerivedData, and the dev-build wrapper's caches when its tool is installed.
func DefaultGroom(statsPath string) *Groom {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	g := &Groom{
		DerivedData: filepath.Join(home, "Library", "Developer", "Xcode", "DerivedData"),
		StatsPath:   statsPath,
	}
	if tool := filepath.Join(home, ".local", "bin", "dev-storage"); exists(tool) {
		g.DevStorage = tool
		g.DevEntries = filepath.Join(home, "Library", "Caches", "DeveloperGroom", "entries")
	}
	return g
}

// GroomStats is the JSON at [Groom.StatsPath], read by the Elk app.
type GroomStats struct {
	LastFreedBytes  int64     `json:"last_freed_bytes"`
	LastFreedAt     time.Time `json:"last_freed_at"`
	TotalFreedBytes int64     `json:"total_freed_bytes"`
}

// Sweep deletes every eligible piece of build output under root. A sweep
// already running makes this one a no-op.
func (g *Groom) Sweep(root string) int64 {
	if g == nil || (g.Enabled != nil && !g.Enabled()) || !g.mu.TryLock() {
		return 0
	}
	defer g.mu.Unlock()
	var freed int64
	for _, dir := range reapedDerivedData(root, g.DerivedData) {
		n := treeSize(dir)
		if err := os.RemoveAll(dir); err != nil {
			g.logf("groom: %v", err)
			continue
		}
		freed += n
	}
	if g.DevStorage != "" {
		for entry, source := range reapedDevEntries(root, g.DevEntries) {
			n := treeSize(entry)
			if out, err := exec.Command(g.DevStorage, "retire", source, "--apply").CombinedOutput(); err != nil {
				g.logf("groom: dev-storage retire %s: %v: %s", source, err, strings.TrimSpace(string(out)))
			}
			if !exists(entry) { // the tool defers while a build runs, and says so with exit 0
				freed += n
			}
		}
	}
	if freed > 0 {
		g.logf("groom: cleared %d bytes of build output from reaped worktrees", freed)
		g.record(freed)
	}
	return freed
}

func (g *Groom) record(freed int64) {
	if g.StatsPath == "" {
		return
	}
	var s GroomStats
	if b, err := os.ReadFile(g.StatsPath); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	s.LastFreedBytes, s.LastFreedAt, s.TotalFreedBytes = freed, time.Now().UTC(), s.TotalFreedBytes+freed
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := g.StatsPath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(g.StatsPath), 0o700); err == nil && os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, g.StatsPath)
	}
}

func (g *Groom) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
	}
}

// reaped reports whether a recorded path belonged to a run worktree that is
// gone: inside root (lexically, against root as given and as resolved), and
// the run's directory, root's child that holds it, absent from disk. A root
// that is empty, relative or "/" owns nothing.
func reaped(path, root string) bool {
	if path == "" || !filepath.IsAbs(path) || !filepath.IsAbs(root) || filepath.Clean(root) == string(filepath.Separator) {
		return false
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return false // an unmounted or missing work root would make every run look gone
	}
	roots := []string{root}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		roots = append(roots, r)
	}
	for _, r := range roots {
		rel, err := filepath.Rel(filepath.Clean(r), filepath.Clean(path))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		run := filepath.Join(r, strings.Split(rel, string(filepath.Separator))[0])
		_, err = os.Lstat(run)
		return os.IsNotExist(err)
	}
	return false
}

var workspacePathRe = regexp.MustCompile(`<key>WorkspacePath</key>\s*<string>([^<]*)</string>`)

// reapedDerivedData lists the DerivedData folders whose WorkspacePath is a
// reaped worktree's.
func reapedDerivedData(root, derivedData string) []string {
	if derivedData == "" {
		return nil
	}
	entries, err := os.ReadDir(derivedData)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(derivedData, e.Name())
		if reaped(plistWorkspacePath(filepath.Join(dir, "info.plist")), root) {
			out = append(out, dir)
		}
	}
	return out
}

func plistWorkspacePath(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(string(b), "bplist") {
		if b, err = exec.Command("plutil", "-convert", "xml1", "-o", "-", path).Output(); err != nil {
			return ""
		}
	}
	m := workspacePathRe.FindSubmatch(b)
	if m == nil {
		return ""
	}
	return html.UnescapeString(string(m[1]))
}

// reapedDevEntries maps each dev-build cache entry whose owner.json source is
// a reaped worktree to that source.
func reapedDevEntries(root, entries string) map[string]string {
	out := map[string]string{}
	if entries == "" {
		return out
	}
	list, err := os.ReadDir(entries)
	if err != nil {
		return out
	}
	for _, e := range list {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		entry := filepath.Join(entries, e.Name())
		var owner struct {
			Source string `json:"source"`
		}
		b, err := os.ReadFile(filepath.Join(entry, "owner.json"))
		if err != nil || json.Unmarshal(b, &owner) != nil {
			continue
		}
		if reaped(owner.Source, root) {
			out[entry] = owner.Source
		}
	}
	return out
}

func treeSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
