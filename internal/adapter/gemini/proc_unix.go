//go:build !windows

package gemini

import (
	"os/exec"
	"syscall"
)

// setProcAttr puts the child in its own process group.
//
// This is the lesson from Loom's sweep.md (elk docs/rein.md §4): a `gemini`
// session spawns children — MCP servers, hook commands, whatever the agent
// runs — and signalling only the parent leaves them behind. Signalling the
// group takes the whole tree.
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcess sends SIGKILL to the session's process group.
func killProcess(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
