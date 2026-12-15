package worktree

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func derived(t *testing.T, dd, name, workspace string) string {
	t.Helper()
	dir := filepath.Join(dd, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>
	<key>LastAccessedDate</key><date>2026-12-01T00:00:00Z</date>
	<key>WorkspacePath</key>
	<string>` + workspace + `</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(dir, "info.plist"), []byte(plist), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blob"), make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestGroomSelectsOnlyReapedWorktreesOutput fails if the selector ever
// returns a live run's output or anything not tied to a reaped worktree
// under the work root.
func TestGroomSelectsOnlyReapedWorktreesOutput(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "work")
	live := filepath.Join(root, "run-10") // a live run: its worktree exists
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	dd := filepath.Join(tmp, "DerivedData")
	reapedDir := derived(t, dd, "App-reaped", filepath.Join(root, "run-1", "App.xcodeproj"))
	derived(t, dd, "App-live", filepath.Join(live, "App.xcodeproj"))
	derived(t, dd, "App-mine", filepath.Join(tmp, "my-checkout-gone", "App.xcodeproj")) // outside root
	derived(t, dd, "App-sibling", filepath.Join(tmp, "work-other", "run-1", "App.xcodeproj"))
	derived(t, dd, "App-root", root)
	derived(t, dd, "App-blank", "")

	got := reapedDerivedData(root, dd)
	if len(got) != 1 || got[0] != reapedDir {
		t.Fatalf("selected %v, want only %s", got, reapedDir)
	}
	derived(t, dd, "App-unmounted", filepath.Join(tmp, "missing-root", "run-3", "x.xcodeproj"))
	for _, bad := range []string{"", "relative/work", "/", filepath.Join(tmp, "missing-root")} {
		if got := reapedDerivedData(bad, dd); len(got) != 0 {
			t.Fatalf("root %q selected %v", bad, got)
		}
	}

	// The dev-build wrapper's entries follow the same rule.
	entries := filepath.Join(tmp, "entries")
	for name, src := range map[string]string{
		"a": filepath.Join(root, "run-1"),
		"b": live,
		"c": filepath.Join(tmp, "my-checkout-gone"),
	} {
		dir := filepath.Join(entries, name)
		_ = os.MkdirAll(dir, 0o700)
		b, _ := json.Marshal(map[string]any{"format": 1, "source": src})
		_ = os.WriteFile(filepath.Join(dir, "owner.json"), b, 0o600)
	}
	dev := reapedDevEntries(root, entries)
	if len(dev) != 1 || dev[filepath.Join(entries, "a")] != filepath.Join(root, "run-1") {
		t.Fatalf("dev entries %v", dev)
	}

	// A sweep deletes exactly the selection and records it.
	stats := filepath.Join(tmp, "state", "groom.json")
	g := &Groom{DerivedData: dd, StatsPath: stats}
	if freed := g.Sweep(root); freed <= 0 {
		t.Fatalf("freed %d", freed)
	}
	if exists(reapedDir) || !exists(filepath.Join(dd, "App-live")) || !exists(filepath.Join(dd, "App-mine")) {
		t.Fatal("sweep deleted the wrong folders")
	}
	b, err := os.ReadFile(stats)
	if err != nil || !strings.Contains(string(b), `"total_freed_bytes"`) {
		t.Fatalf("stats %s %v", b, err)
	}

	off := &Groom{DerivedData: dd, Enabled: func() bool { return false }}
	derived(t, dd, "App-reaped2", filepath.Join(root, "run-2", "x.xcodeproj"))
	if off.Sweep(root) != 0 || !exists(filepath.Join(dd, "App-reaped2")) {
		t.Fatal("a groom switched off deleted something")
	}
}
