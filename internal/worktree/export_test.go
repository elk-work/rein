package worktree

import "time"

// StartSlack lets the external tests read process start times exactly.
var StartSlack = &startSlack

// ProcessStart is pid's start as ps reads it.
func ProcessStart(pid int) time.Time {
	_, started, _ := processTTYAndStart(pid)
	return started
}
