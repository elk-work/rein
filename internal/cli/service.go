package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/keyring"
	"github.com/elk-work/rein/internal/runner"
	"github.com/elk-work/rein/internal/service"
	"github.com/spf13/cobra"
)

// EnvServicePassword carries the Windows logon password for `rein service
// install` without putting it in `ps` or in a shell history. It is read once
// and never stored: the SCM keeps it, Rein does not.
const EnvServicePassword = "REIN_SERVICE_PASSWORD"

// newServiceCommand builds `rein service`: install, uninstall, start, stop,
// status. ark:rein#8 (01M17TTZP26D58Z0Y4FE3MADWV).
func newServiceCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Install and control Rein as a user service",
		Long: `Manage Rein's user service: launchd on macOS, a Windows service, or
systemd --user on Linux.

The service runs ` + "`rein run`" + ` — every configured queue, daemon mode, no
--once — as you, with your config file and your keychain. It has to be you:
the Elk tokens are in your keychain, the coding agents are logged in as you,
and the repositories it cuts worktrees from are under your home.

  rein service install     write the service definition and enable it at login
  rein service start       load and start it
  rein service status      installed? running? where are the logs?
  rein service stop        stop it, leave it installed
  rein service uninstall   stop it and remove the definition

docs/service.md has the whole picture, including what to do when a run cannot
read its token.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	cmd.AddCommand(
		newServiceInstallCommand(),
		newServiceUninstallCommand(),
		newServiceStartCommand(),
		newServiceStopCommand(),
		newServiceStatusCommand(),
	)
	return cmd
}

func newServiceInstallCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install Rein as a user service and enable it at login",
		Long: `Write the service definition for this platform and enable it at login.

The installing shell's PATH is captured into the definition. A launchd agent
otherwise inherits /usr/bin:/bin:/usr/sbin:/sbin, which holds none of the
coding-agent CLIs and no gh — so a service installed from a shell that cannot
see ` + "`claude`" + ` is a service that will fail preflight on every run. If you
install a tool somewhere new later, reinstall.

Installing does not start it: ` + "`rein service start`" + ` does.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runServiceInstall(cmd) },
	}
	f := cmd.Flags()
	f.String("executable", "", "the rein binary to install (default: this one)")
	f.String("service-user", "", "Windows only: the account the service logs on as (default: you)")
	f.String("password", "", "Windows only: that account's password — prefer "+EnvServicePassword)
	return cmd
}

func newServiceUninstallCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the user service",
		Long: `Stop the service if it is running and remove its definition.

Nothing else is touched: the config, the keychain tokens and any worktrees
under the work directory are left exactly as they are.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runServiceSimple(cmd, "uninstall") },
	}
}

func newServiceStartCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the installed service",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return runServiceSimple(cmd, "start") },
	}
}

func newServiceStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the installed service",
		Long: `Stop the service, leaving it installed and enabled at login.

A run in flight is interrupted and nothing is submitted for it, so its claim
lapses and Elk hands it to whoever asks next — the same contract as Ctrl-C on
` + "`rein run`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runServiceSimple(cmd, "stop") },
	}
}

func newServiceStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Report whether the service is installed and running",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return runServiceStatus(cmd) },
	}
}

// serviceManager builds the manager the way every subcommand needs it: the
// Rein home from the environment, and `--config` passed through only when it
// was given explicitly, so the service resolves the default itself and keeps
// working if the default ever moves.
func serviceManager(cmd *cobra.Command, cfg service.Config) (*service.Manager, error) {
	dir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	cfg.Home = dir
	cfg.ConfigPath, _ = cmd.Flags().GetString("config")
	return service.New(cfg)
}

func runServiceInstall(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	f := cmd.Flags()

	// Refuse to install a service that has nothing to serve. A launchd agent
	// that starts, fails to find a queue and exits is a restart loop with a
	// legible reason nobody reads, and the reason is always the same one.
	path, err := resolveConfigPath(cmd)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(path)
	if errors.Is(err, config.ErrNotExist) {
		return fmt.Errorf("no config at %s — run `rein enrol` before installing the service", path)
	}
	if err != nil {
		return err
	}
	if len(cfg.Queues) == 0 {
		return fmt.Errorf("%s has no queues — run `rein enrol` before installing the service", path)
	}

	exe, _ := f.GetString("executable")
	svcUser, _ := f.GetString("service-user")
	password, _ := f.GetString("password")
	if password == "" {
		password = os.Getenv(EnvServicePassword)
	}
	if runtime.GOOS == "windows" && password == "" {
		// No password: register a task that starts at this person's sign-in
		// with their own token instead of a service that would need one
		// (ark:scout#4306). Same restart-on-upgrade behaviour, via
		// `rein run --at-login`.
		return installLogonTask(cmd, cfg, exe)
	}
	if runtime.GOOS == "windows" {
		// Credential Manager is per-user. A service logging on as LocalSystem
		// starts, heartbeats, claims a run and then cannot read the token
		// `rein enrol` stored — a failure three steps away from its cause.
		if svcUser == "" {
			u, err := user.Current()
			if err != nil {
				return fmt.Errorf("cannot determine the current user for the service logon: %w", err)
			}
			svcUser = u.Username
		}
		if password == "" {
			return fmt.Errorf("a Windows service that logs on as %s needs that account's password: set %s (preferred) or pass --password",
				svcUser, EnvServicePassword)
		}
	}

	m, err := serviceManager(cmd, service.Config{
		Executable: exe,
		UserName:   svcUser,
		Password:   password,
	})
	if err != nil {
		return err
	}
	if err := m.Install(); err != nil {
		return err
	}

	fmt.Fprintf(out, "installed %s (%s)\n", m.Name(), m.Platform())
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if p := m.DefinitionPath(); p != "" {
		fmt.Fprintf(w, "  definition\t%s\n", p)
	}
	fmt.Fprintf(w, "  command\t%s\n", m.Command())
	fmt.Fprintf(w, "  logs\t%s\n", m.LogDir())
	fmt.Fprintf(w, "  queues\t%s\n", strings.Join(queueNames(cfg), ", "))
	for _, e := range m.Environment() {
		fmt.Fprintf(w, "  env\t%s\n", e)
	}
	w.Flush()

	if warn := temporaryPathWarning(m.Executable()); warn != "" {
		fmt.Fprintln(out, warn)
	}
	// One line, and no download: Rein fetches its own Chrome only when the
	// person opts in (ark:rein#87).
	fmt.Fprintf(out, "  browser: runs get %s\n", runner.ResolveChrome(cfg).Why)
	fmt.Fprintf(out, "\nstart it with `rein service start`, then `rein service status`.\n")
	return nil
}

// temporaryPathWarning catches the install that will stop working at the next
// reboot: a binary under a temp or build directory, which is what
// `go run ./cmd/rein service install` produces.
func temporaryPathWarning(exe string) string {
	tmp := filepath.Clean(os.TempDir())
	if tmp != "" && tmp != "." && strings.HasPrefix(filepath.Clean(exe), tmp+string(filepath.Separator)) {
		return "\nwarning: " + exe + " is under the temporary directory, so this service will\n" +
			"break the moment that file is cleaned up. Install a released binary from a\n" +
			"stable path instead."
	}
	return ""
}

func queueNames(cfg config.Config) []string {
	names := make([]string, 0, len(cfg.Queues))
	for _, q := range cfg.Queues {
		names = append(names, q.Name+" ("+q.AgentKind+")")
	}
	return names
}

func runServiceSimple(cmd *cobra.Command, action string) error {
	if installed, _ := service.LogonTaskInstalled(); installed {
		return logonTaskSimple(cmd, action)
	}
	m, err := serviceManager(cmd, service.Config{})
	if err != nil {
		return err
	}
	switch action {
	case "uninstall":
		if err := m.Uninstall(); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "uninstalled %s\n", m.Name())
	case "start":
		if err := m.Start(); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "started %s — `rein service status` to confirm, logs in %s\n",
			m.Name(), m.LogDir())
	case "stop":
		if err := m.Stop(); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "stopped %s\n", m.Name())
	default:
		return fmt.Errorf("service: unknown action %q", action)
	}
	return nil
}

func runServiceStatus(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	name, err := service.ResolvedName()
	if err != nil {
		return err
	}
	if installed, running := service.LogonTaskInstalled(); installed {
		state := "installed, not running"
		if running {
			state = "running"
		}
		fmt.Fprintf(out, "%s: %s (starts at sign-in, task %s)\n", name, state, service.LogonTaskName)
		if argv, err := service.LogonTaskCommand(); err == nil {
			this, _ := service.ThisExecutable()
			row, notice := serviceCommandReport(argv, nil, "", this)
			fmt.Fprintf(out, "  command  %s\n", row)
			if notice != "" {
				fmt.Fprintf(out, "\n%s\n", notice)
			}
		}
		return nil
	}
	m, err := serviceManager(cmd, service.Config{})
	if errors.Is(err, service.ErrNoManager) {
		fmt.Fprintf(out, "%s: service manager unavailable\n", name)
		return nil
	}
	if err != nil {
		return err
	}
	st, err := m.Status()
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "%s: %s\n", m.Name(), st)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  platform\t%s\n", m.Platform())
	if p := m.DefinitionPath(); p != "" {
		fmt.Fprintf(w, "  definition\t%s%s\n", p, existsSuffix(p))
	}
	installed, defErr := m.InstalledCommand()
	row, notice := serviceCommandReport(installed, defErr, m.Command(), m.Executable())
	fmt.Fprintf(w, "  command\t%s\n", row)
	for i, p := range m.LogPaths() {
		label := "logs"
		if i > 0 {
			label = ""
		}
		fmt.Fprintf(w, "  %s\t%s%s\n", label, p, existsSuffix(p))
	}
	if store, err := keyring.Open(m.Home()); err == nil {
		fmt.Fprintf(w, "  token store\t%s\n", store.Name())
	}
	w.Flush()

	if notice != "" {
		fmt.Fprintf(out, "\n%s\n", notice)
	}
	if !st.Installed && !st.Unavailable && notice == "" {
		fmt.Fprintln(out, "\nnothing installed — `rein service install`.")
	}
	return nil
}

// serviceCommandReport is the `command` row of `rein service status` and the
// line under the table, if any.
//
// The row is the installed definition's own command line (installed, as
// [service.Manager.InstalledCommand] read it), never the one this binary
// would install: the two differ whenever another copy of Rein installed the
// service, and printing ours sent someone to upgrade a copy the service never
// runs (ark:rein#241). With nothing installed the row is wouldInstall, which
// is honest then: it is what `rein service install` would write. A definition
// that is there and cannot be read says so on the row.
//
// The notice is [service.UpgradeNotice]: empty when the service runs thisExe.
func serviceCommandReport(installed []string, defErr error, wouldInstall, thisExe string) (row, notice string) {
	switch {
	case defErr == nil && len(installed) > 0:
		return strings.Join(installed, " "), service.UpgradeNotice(installed[0], thisExe)
	case defErr == nil || errors.Is(defErr, service.ErrNoDefinition):
		return wouldInstall, ""
	default:
		return fmt.Sprintf("%s  (this copy's; the installed definition could not be read: %v)", wouldInstall, defErr), ""
	}
}

// existsSuffix annotates a path with whether it is there, because half of
// reading this table is working out which file to open.
func existsSuffix(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "  (not yet)"
	}
	if info.IsDir() {
		return ""
	}
	return fmt.Sprintf("  (%d bytes, %s)", info.Size(), info.ModTime().Format("15:04:05"))
}

// logWriter opens the run loop's log file for `rein run --log-file`, creating
// its directory. Appending rather than truncating: a KeepAlive restart must not
// erase the reason for the last one.
func logWriter(path string) (io.WriteCloser, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return f, nil
}

// installLogonTask registers Windows' sign-in task for this person.
func installLogonTask(cmd *cobra.Command, cfg config.Config, exe string) error {
	out := cmd.OutOrStdout()
	m, err := serviceManager(cmd, service.Config{Executable: exe})
	if err != nil {
		return err
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("cannot determine who to start Rein for: %w", err)
	}
	if err := os.MkdirAll(m.LogDir(), 0o700); err != nil {
		return err
	}
	configPath, _ := cmd.Flags().GetString("config")
	args, err := service.LogonTaskArgs(configPath, m.LogDir())
	if err != nil {
		return err
	}
	if err := service.InstallLogonTask(m.Executable(), args, u.Username); err != nil {
		return err
	}
	fmt.Fprintf(out, "installed %s as a task that starts when %s signs in (no password needed)\n", service.LogonTaskName, u.Username)
	fmt.Fprintf(out, "  queues\t%s\n  logs\t%s\n", strings.Join(queueNames(cfg), ", "), m.LogDir())
	fmt.Fprintln(out, "\nstart it now with `rein service start`.")
	return nil
}

func logonTaskSimple(cmd *cobra.Command, action string) error {
	out := cmd.OutOrStdout()
	switch action {
	case "uninstall":
		if err := service.UninstallLogonTask(); err != nil {
			return err
		}
		fmt.Fprintf(out, "removed the sign-in task %s\n", service.LogonTaskName)
	case "start":
		if err := service.StartLogonTask(); err != nil {
			return err
		}
		fmt.Fprintf(out, "started %s\n", service.LogonTaskName)
	case "stop":
		if err := service.StopLogonTask(); err != nil {
			return err
		}
		fmt.Fprintf(out, "stopped %s; it starts again at the next sign-in\n", service.LogonTaskName)
	default:
		return fmt.Errorf("service: unknown action %q", action)
	}
	return nil
}
