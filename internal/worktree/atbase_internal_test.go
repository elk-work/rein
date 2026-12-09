package worktree

import "testing"

// --no-lazy-fetch goes only to a git that takes it (2.44+); an older one
// refuses it, and every base read would fail.
func TestGitAtLeast(t *testing.T) {
	for v, want := range map[string]bool{
		"git version 2.39.5":                 false, // Debian bookworm, the hosted image
		"git version 2.39.5 (Apple Git-154)": false,
		"git version 2.43.0":                 false,
		"git version 2.44.0":                 true,
		"git version 2.47.1.windows.1":       true,
		"git version 2.50.1 (Apple Git-155)": true,
		"git version 3.0.0":                  true,
		"":                                   false,
		"not git":                            false,
	} {
		if got := gitAtLeast(v, 2, 44); got != want {
			t.Errorf("gitAtLeast(%q) = %v, want %v", v, got, want)
		}
	}
}
