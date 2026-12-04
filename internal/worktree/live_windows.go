//go:build windows

package worktree

// ProcessesIn is not implemented on Windows, where a directory in use cannot
// be removed anyway: the reap fails and says so.
func ProcessesIn(string) ([]string, error) { return nil, nil }
