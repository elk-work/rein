package runner

import (
	"encoding/json"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
)

// A Codex patch names its first file, as Claude's Edit names its own.
func TestEditedPathReadsACodexPatch(t *testing.T) {
	patch := &adapter.ToolUse{Name: "apply_patch", Input: json.RawMessage(`[{"path":"README.md","kind":"update"},{"path":"b.txt"}]`)}
	if got := editedPath(patch); got != "README.md" {
		t.Errorf("patch: %q, want README.md", got)
	}
	edit := &adapter.ToolUse{Name: "Edit", Input: json.RawMessage(`{"file_path":"a.go"}`)}
	if got := editedPath(edit); got != "a.go" {
		t.Errorf("edit: %q, want a.go", got)
	}
	if got := editedPath(&adapter.ToolUse{Name: "apply_patch", Input: json.RawMessage(`[]`)}); got != "" {
		t.Errorf("empty patch: %q, want empty", got)
	}
}

// A card's heading and its second line never say the same thing.
func TestAnAsksTwoLinesDiffer(t *testing.T) {
	for _, k := range []string{"install", "network", "push", "upload", "delete", "outside", "unknown", ""} {
		h := askFallback(k)
		if w := askSecondLine(h, k); w != "" && w == h {
			t.Errorf("kind %q: both lines say %q", k, w)
		}
	}
	if got := askSecondLine("Run a command Elk can't check.", "unknown"); got != "Elk wants your OK before running this." {
		t.Errorf("unknown second line: %q", got)
	}
}
