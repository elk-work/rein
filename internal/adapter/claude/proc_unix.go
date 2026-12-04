//go:build !windows

package claude

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// setProcAttr puts the child in its own process group.
//
// This is the lesson from Loom's sweep.md (elk docs/rein.md §4): a `claude -p`
// session spawns children — MCP servers, hook commands, whatever the agent
// runs — and signalling only the parent leaves them behind. Signalling the
// group takes the whole tree.
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// interruptProcess sends SIGINT to the session's process group.
func interruptProcess(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return errors.New("claude: the session has no process to interrupt")
	}
	// A negative pid addresses the process group, which is why Setpgid is set.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		// The group may already be gone; fall back to the process itself.
		return cmd.Process.Signal(os.Interrupt)
	}
	return nil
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

// reapGroupExceptLeader kills every process in the session's process group
// but its leader, claude itself: the tools and background tasks a stopped
// turn leaves behind (StopTurn).
func reapGroupExceptLeader(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	leader := cmd.Process.Pid
	out, err := exec.Command("ps", "-A", "-o", "pid=,pgid=").Output()
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		pgid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil && pgid == leader && pid != leader {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
