package worktree

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Build daemons a finished run leaves behind.
//
// A build tool's daemon is started by the agent's build, takes the worktree as
// its working directory and then outlives the session by hours, waiting for a
// next build that never comes. On 2026-11-20 one Gradle daemon kept a finished
// Android run's 835 MB worktree on fij-claude: every reap, and every retry of
// it, found "1 process(es) still working" there and left it (ark:rein#80).
//
// So before a reap decides whether a worktree is in use, the build daemons
// rooted in it are stopped. Only those: a process is stopped when its working
// directory is inside the worktree, it belongs to the user Rein runs as, and
// its command line is one of [buildDaemons]. Anything else found there — a
// background shell, a test still running, a helper agent — is work, and still
// stops the reap exactly as before.
//
// `./gradlew --stop` is deliberately not how: it stops every daemon of that
// Gradle version the user has, including the one a run in another worktree is
// building with right now. Signalling by process id reaches nothing outside
// this worktree.

// buildDaemons maps a marker in a process's command line to what to call it.
// Each is a main class no ordinary program carries, so a match is the daemon
// and nothing else.
var buildDaemons = []struct{ marker, name string }{
	{"org.gradle.launcher.daemon.bootstrap.GradleDaemon", "Gradle daemon"},
	{"org.gradle.process.internal.worker.GradleWorkerMain", "Gradle worker"},
	{"org.jetbrains.kotlin.daemon.KotlinCompileDaemon", "Kotlin compile daemon"},
}

// buildDaemonName names the build daemon a command line belongs to, or "".
func buildDaemonName(commandLine string) string {
	for _, d := range buildDaemons {
		if strings.Contains(commandLine, d.marker) {
			return d.name
		}
	}
	return ""
}

// daemonStopGrace is how long a daemon has to exit after being asked before
// it is killed. A Gradle daemon asked to stop exits in about a second.
const daemonStopGrace = 10 * time.Second

// stopBuildDaemons stops the build daemons whose working directory is inside
// dir and returns what it stopped, as "<name> (pid N)". It never fails a reap:
// whatever it could not stop is still there for [Manager.checkLive] to find.
func (m *Manager) stopBuildDaemons(dir string) []string {
	probe := m.LiveProcesses
	if probe == nil {
		probe = ProcessesIn
	}
	procs, err := probe(dir)
	if err != nil || len(procs) == 0 {
		return nil
	}
	var stopped []string
	for _, p := range procs {
		pid, err := strconv.Atoi(strings.SplitN(p, " ", 2)[0])
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		mine, commandLine, err := processOwnerAndCommand(pid)
		if err != nil || !mine {
			continue
		}
		name := buildDaemonName(commandLine)
		if name == "" {
			continue
		}
		if err := stopProcess(pid, daemonStopGrace); err != nil {
			m.log("worktree: could not stop the %s (pid %d) left in %s: %v", name, pid, dir, err)
			continue
		}
		m.log("worktree: stopped the %s (pid %d) a finished run left in %s", name, pid, dir)
		stopped = append(stopped, name+" (pid "+strconv.Itoa(pid)+")")
	}
	return stopped
}

// startSlack is how far a process's start, as ps reads it, may fall before
// the build's start and still be the build's. Linux derives it from the boot
// time, which drifts from the wall clock by seconds; the folder is the
// build's own, so nothing of the person's starts in it that close before.
var startSlack = 2 * time.Minute

// processStopGrace is how long a build's leftover processes have to exit
// before they are killed.
const processStopGrace = 5 * time.Second

// StopProcessesIn stops the processes the build started in dir: those of the
// user Rein runs as, with no controlling terminal, started at or after since
// (the build's start), except Rein itself. SIGTERM, up to five seconds, then
// SIGKILL. It returns what it stopped, as "<pid> <command>", for the log.
// The person's own (a shell, an editor, a server they ran from a terminal, or
// anything there before the build) is left, and then so is the folder:
// [Manager.Remove] refuses while anything works there.
//
// It is for a build's end (Drop, or its pull request merged), whose folder is
// going and whose dev server, started by the agent, would otherwise hold it
// for ever: [Manager.Remove] refuses while anything works there. A run's reap
// never calls it; there, what is still working is work.
func (m *Manager) StopProcessesIn(_ context.Context, dir string, since time.Time) []string {
	probe := m.LiveProcesses
	if probe == nil {
		probe = ProcessesIn
	}
	procs, err := probe(dir)
	if err != nil {
		m.log("worktree: could not list the processes in %s: %v", dir, err)
		return nil
	}
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		stopped []string
	)
	for _, p := range procs {
		pid, err := strconv.Atoi(strings.SplitN(p, " ", 2)[0])
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		if mine, _, err := processOwnerAndCommand(pid); err != nil || !mine {
			continue
		}
		tty, started, err := processTTYAndStart(pid)
		if err != nil || tty || since.IsZero() || started.Before(since.Truncate(time.Second).Add(-startSlack)) {
			m.log("worktree: left pid %d in %s: not the build's", pid, dir)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := stopProcess(pid, processStopGrace); err != nil {
				m.log("worktree: could not stop pid %d in %s: %v", pid, dir, err)
				return
			}
			mu.Lock()
			stopped = append(stopped, p)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return stopped
}
