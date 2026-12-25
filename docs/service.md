# Running Rein as a service

Rein is meant to be *there*: enrolled once, and then claiming what Elk
dispatches whether or not anybody has a terminal open. `rein service` is how
that happens — a **user service** on each of the three platforms, installed and
controlled by five subcommands.

```
rein service install     write the service definition and enable it at login
rein service start       load and start it
rein service status      installed? running? where are the logs?
rein service stop        stop it, leaving it installed
rein service uninstall   stop it and remove the definition
```

The service runs one command:

```
rein run --service --log-file ~/.rein/log/rein.log
```

Every configured queue, daemon mode, **no `--once`**, the same
`~/.rein/config.toml` and the same keychain as the person who installed it.

Implemented by `ark:rein#8 (01M17TTZP26D58Z0Y4FE3MADWV)`. The takeover hatch,
`rein attach`, is a separate task — `ark:rein#26 (01M1895B4M85C301MB5N90AT96)`.

---

## Why a *user* service, and not a daemon

Everything Rein needs belongs to one person:

| | |
|---|---|
| the Elk queue tokens | that person's login keychain |
| `claude`, `codex`, `grok` | logged in as that person |
| `gh` | authenticated as that person |
| the repositories worktrees are cut from | under that person's home |

A LaunchDaemon or a LocalSystem service is a different user and loses all four.
So on macOS this is a **LaunchAgent** in `~/Library/LaunchAgents`, on Linux a
**`systemd --user`** unit, and on Windows a service that **logs on as you**
(Windows has no per-user services, which is why that one needs a password —
see below).

The library underneath is [`github.com/kardianos/service`], which is what elk's
[`docs/rein.md`] §5a named. `internal/service` wraps it; three of its defaults
were wrong for this job and are overridden.

[`github.com/kardianos/service`]: https://github.com/kardianos/service
[`docs/rein.md`]: https://github.com/elk-work/elk/blob/main/docs/rein.md

---

## macOS

```
rein service install
rein service start
rein service status
```

`install` writes `~/Library/LaunchAgents/work.elk.rein.plist` with `RunAtLoad`
and `KeepAlive` both true — it starts at login and comes back if it dies — and
creates `~/.rein/log/`. `start` is `launchctl load`; `stop` is
`launchctl unload`; `status` reads `launchctl list`.

### Does the keychain work from a LaunchAgent? Yes — verified

This is the question the whole design turns on, because a service that starts
and then cannot read a token is worse than one that does not start.

**It works, unmodified, on macOS 15.** Verified 2026-08-29 on a maintainer's Mac: the
service was installed, started, and its log showed all three queues resolving
their tokens —

```
20:01:27 mac-claude: serving claude in "Elk Scout", permission mode full
20:01:27 mac-codex: serving codex in "Elk Scout", permission mode full
20:01:27 mac-grok: serving grok in "Elk Scout", permission mode full
```

— which is a line the loop only reaches *after* `keyring.Get` has returned that
queue's token. No prompt appeared, and nothing was unlocked by hand.

It works for a reason worth writing down rather than by luck:

- go-keyring on darwin does not link against Security.framework. It shells out
  to **`/usr/bin/security`** (`keyring_darwin.go`), which is also what
  `rein enrol` used to *write* the item. The item's ACL therefore already
  trusts the exact binary doing the read, so there is nothing to prompt about.
- A LaunchAgent runs **inside the user's login session**, and the login
  keychain is unlocked at login. It is a daemon that would be outside it.

And it works only while one option stays off:

> **`SessionCreate` must stay `false`.** It asks launchd to start the job in a
> *new security session*, and a new security session has no login keychain.
> Turning it on is the exact way to produce a service that runs fine in a
> terminal and fails at its first token read. `internal/service` sets it to
> false explicitly, with a comment, so nobody enables it looking for isolation.

**If it ever does fail** — a locked keychain on a machine that boots to the
login window, a keychain reset, an item whose ACL was rebuilt by something
else — the log line is `no stored token … run rein enrol`. The remedy, in
order:

1. `security find-generic-password -s rein -a "Elk Scout/mac-claude" -w` in a
   terminal. If *that* prompts, the item's ACL is the problem, not launchd:
   re-run `rein enrol` for that queue, which rewrites the item through
   `/usr/bin/security` and restores the trust.
2. If the terminal reads it but the service does not, check the plist for
   `SessionCreate` and for a `UserName` key. Either will do it.
3. As a last resort — a CI box, a machine with no GUI login —
   `REIN_KEYRING=file` puts the tokens in `~/.rein/tokens.json` at `0600`.
   That is plaintext on disk and it is a downgrade; it is documented in
   `internal/keyring` and it is not what a developer machine should use.

### The service is also a containment boundary

There is a second reason to run Rein this way, and it is not convenience.

macOS grants Screen Recording, Accessibility and Input Monitoring **per
responsible process**, and a terminal that holds those grants passes them to
everything it spawns. So `rein run` started by hand from a granted terminal
gives every coding agent it drives the ability to capture the screen and drive
other applications — which is the configuration in which, on 2026-08-29, a run
under permission mode `full` took screenshots of the developer's desktop while
he was using it.

A LaunchAgent is **its own responsible process with its own, empty TCC
record**. `screencapture` from it returns a black image and `osascript` aimed at
another app is refused, with no prompt, because a launchd agent has no way to
raise one. The prompt forbids capturing the person's screen, and anything the
run did not itself launch (`internal/runner/prompt.md`). A window of a process
the run launched is the exception, and only through `rein capture`, which
refuses every other window. A prompt is an instruction and the empty TCC
record is still the wall. `docs/run-loop.md` § *What the prompt cannot enforce*
has the whole argument.

Do not "fix" that by granting the Rein agent those permissions. `rein capture`
does not change this. From the service it sees no windows and refuses, which
is the wall working. Granting Screen Recording so a service run could
photograph an app it launched would also let that run call
`/usr/sbin/screencapture` on the person's desktop. Leave the grant off.

#### "rein was prevented from modifying apps"

**App Management belongs on the same list, and the answer to its notice is the
same: leave it off.** macOS may post a notification saying *"rein was prevented
from modifying apps"* and point at System Settings → Privacy & Security → App
Management to allow it. Do not.

It is triggered by an agent launching an **installed, self-updating
application** — in the case that produced it (2026-10-17, Rein v0.8.9), a run
that started `/Applications/Google Chrome.app` with `--headless --screenshot` to
check a deploy preview. Chrome's own updater touched its bundle at launch; TCC
holds that decision for the *responsible process*, which is the LaunchAgent, so
it was charged to Rein. Rein is a bare binary with an ad-hoc signature, so macOS
cannot show it an Allow/Deny prompt: it denies the write
(`kTCCServiceSystemPolicyAppBundles`) and posts the notice instead.

Nothing broke: the browser still rendered the page, and nothing Rein does needs
to write into an app bundle. Granting it would let every agent Rein runs, under
permission mode `full`, update or delete any application on the machine without
asking — and a grant to an ad-hoc-signed binary is probably tied to that exact
build, so it would likely lapse at the next upgrade and the notice would return
anyway. Runs now get a Chrome Rein manages instead (below), which removes the
trigger, and the prompt keeps them off every other installed application.

#### The Chrome runs get

**Every run gets one Chrome, with a fresh profile per launch and never a
window** (`internal/browser`, ark:rein#87). Two rulings (2026-10-17) set it: a
Chrome Rein manages, never the person's own signed-in profile; and Rein
downloads its own copy only when the person opts in.

| | |
|---|---|
| **Rein's copy** | Chrome for Testing — Google's build for automation, with no updater — pinned in the source (`browser.Version`) and moving with Rein releases. `rein browser install` downloads it into `~/.rein/browsers/<version>/` (about 190 MB from `storage.googleapis.com`; add that host to an egress allow-list), is idempotent, removes older versions and sets no quarantine attribute. `browser = "rein"` in `config.toml` asks for the same at start-up. |
| **Otherwise** | The installed Chrome at the platform's standard path (`/Applications/Google Chrome.app` on macOS), launched the same way, with its updater switched off — see below. |
| **Not wanted** | `browser = "none"` gives runs no Chrome. |

`rein service install` downloads nothing; it prints one line saying which
Chrome runs will get and how to opt in. `rein status` and `rein browser` say
the same, and the machine declares the host capability `browser` to Elk only
when runs get one, so Pace can route web-checking work to it.

A run gets it as a **`chrome` command on its PATH**, which always adds
`--headless=new` (the service lives in the person's GUI session, so a window
would open on their screen), a new `--user-data-dir` under the run's own
profiles folder outside its worktree, `--use-mock-keychain` (a fresh profile can
otherwise raise a Keychain dialog), `--no-first-run
--no-default-browser-check`, and `--disable-updater-scheduler
--disable-background-networking --disable-component-update` (below), and
`--no-sandbox` only when it is already inside a macOS sandbox, where Chrome
cannot start its own (`docs/adapter-opencode.md`). The wrapper sits in
`$TMPDIR/rein-chrome-*`, which no build's write sandbox can write; the
profiles go in a second folder, `$TMPDIR/elk-chrome-*`, which a sandboxed
Chrome can. Both are removed when the run ends. **`REIN_CHROME`**, `CHROME_PATH` and
`PUPPETEER_EXECUTABLE_PATH` name the binary, so Puppeteer, Lighthouse and
chrome-launcher find it without being told; those libraries pass their own
profile and flags, and both Puppeteer (puppeteer-core 25.14) and Playwright
(playwright-core 1.64) pass `--use-mock-keychain` in their default arguments.

**The installed Chrome's updater is what asks for App Management, so the
wrapper keeps it asleep.** Measured under the LaunchAgent on 2026-10-17, with
throwaway pages and `about:blank`:

| Launch | Launches | TCC requests charged to `rein` | `kTCCServiceSystemPolicyAppBundles ... preflight=no` |
|---|---|---|---|
| Chrome for Testing 155.0.8059.84, the wrapper | 7 | 0 | 0 |
| installed Google Chrome 155, fresh profile, first four flags only | 3 | 3 | **1** — the notice above; its notification helper also started |
| installed Google Chrome 155, the wrapper with the updater switches | 20 | 0 | 0 |

`--disable-updater-scheduler`, `--disable-background-networking` and
`--disable-component-update` are switches the installed Chrome recognises, and
Playwright passes all three by default. **Puppeteer passes only
`--disable-background-networking`**: a run that points Puppeteer at the
installed Chrome should add the other two to `args`, or use `chrome`. Twenty
clean launches against one write in three is strong evidence, not proof; Rein's
own copy, which has no updater at all, is the answer that does not depend on it.

**Never make Chrome its own responsible process** — `open -a`, a
responsibility disclaim — to get around the notice. A self-responsible Chrome
brings the person's own Chrome grants (camera, microphone, screen) into an
agent run, which breaks the containment this section relies on.

(`codesign --verify --deep` reports Chrome for Testing's macOS bundle as "code
has no resources but signature indicates they must be present". That is
Google's archive as shipped — `ditto` unpacks the same result — and it launches
normally without a quarantine attribute.)

### PATH is captured at install time

A LaunchAgent inherits `PATH=/usr/bin:/bin:/usr/sbin:/sbin` and nothing else,
which contains **none** of `claude`, `codex`, `grok` or `gh`. A service
installed without help would start, heartbeat, claim a run, and fail preflight
on every one of them.

So `rein service install` copies the **installing shell's PATH** into the
plist's `EnvironmentVariables`, along with `HOME` and any of `REIN_HOME`,
`REIN_KEYRING`, `REIN_HOST_CAPABILITIES` that are set. The install prints
exactly what it captured.

The cost is that the captured PATH is a snapshot. **Install a tool somewhere
new, and reinstall the service** — `rein service uninstall && rein service
install` — or it will not be found.

Nothing else is copied. The environment list is closed on purpose: a plist is
world-readable, so a token that reached it would stop being a secret.

### A run in flight keeps the Mac from idle sleep

While a run is in flight, from its claim to its end, `rein run` holds
`caffeinate -i -w <rein's pid>`: the PreventUserIdleSystemSleep assertion,
tied to Rein's own process so that a crash or a `rein service stop` lets go of
it too. `pmset -g assertions` lists it under `caffeinate`. It keeps an open or
docked Mac awake for the run. It does not keep a Mac awake once its lid is
closed (IOPMLib.h: the system "may still sleep for lid close"); for that case
every clock a run is measured on counts awake time, and the run renews its
lease the moment the Mac wakes. `docs/run-loop.md`, *When the machine sleeps*, has the whole
account (`ark:rein#90 (01M5RM05Y6KVVVA5ZAM2BC6MXV)`).

### What the service does *not* get

`SSH_AUTH_SOCK` is not captured, because on macOS it is a per-login-session
path that changes. launchd sets it for agents in the user session, so
SSH-remote pushes work — but if a run reports "Permission denied (publickey)",
that is the first thing to check. HTTPS remotes with `gh` as the credential
helper are unaffected.

---

## Linux

```
rein service install && rein service start
```

Writes `~/.config/systemd/user/work.elk.rein.service` and enables it.

Two things the library gets wrong for a *user* unit, one fixed here and one
you have to do yourself:

- **Fixed:** kardianos writes `WantedBy=multi-user.target`, which is a *system*
  manager target. A user manager has no `multi-user.target`, so the unit would
  be installed, enabled, and never started. `internal/service/fixup_linux.go`
  rewrites that line to `default.target` and re-enables.
- **Yours:** a user manager only runs while that user has a session. For a
  runner on a headless box, `sudo loginctl enable-linger <user>`.

Logs go to `~/.rein/log/rein.log`, plus `journalctl --user -u work.elk.rein`.

---

## Windows

```
rein service install         # from an elevated prompt
rein service start
```

Windows has no user services in this library, so `install` creates a **system
service that logs on as you**. That is not a preference: **Credential Manager
is per-user**, and a service running as `LocalSystem` starts, heartbeats,
claims a run, and then cannot read the token `rein enrol` stored — a failure
three steps from its cause.

Which means the install needs two things a Mac's does not:

- **An elevated prompt.** Creating a service is an administrator action.
- **Your password**, for the SCM to create a service that logs on as you.
  Set `REIN_SERVICE_PASSWORD` rather than passing `--password`, which puts it
  in the process list and your shell history. Rein reads it once and hands it
  to the SCM; it is never written to the config or the log.

```
set REIN_SERVICE_PASSWORD=...
rein service install
```

`--service-user` overrides the account if it is not the current one. The
account also needs the **Log on as a service** right, which the SCM grants on
creation in most configurations and a domain policy can take away.

Windows Phase 1, `ark:rein#10`, is retired (2026-12-03): Codex and Claude Code
queues ran accepted work on a Windows 11 machine, but neither this service nor
the sign-in task below was ever confirmed serving them there. Anything found on
a Windows box now belongs in a new task.

---

## Concurrency: a ceiling, not a number

The service serves **every** configured queue at once, so how many runs may be
in flight is a real question rather than a theoretical one.

The answer is not a constant. It is the smaller of two numbers, recomputed
every time a queue is about to claim:

| | |
|---|---|
| the **ceiling** | `--max-concurrent`, default **4** |
| what the machine can **afford** | free RAM ÷ 4 GiB, and free disk under `work_dir` ÷ 10 GiB |

That is the machine's limit, shared by every queue. How many of those runs
*one queue* may drive is a separate setting, `parallel` in the queue's
`config.toml` block. Left unset, the queue takes as many as the machine's
slots allow. A number is an optional cap below that, never more than the
ceiling, and never a way round what the machine can afford. See
`docs/run-loop.md`, *A queue that drives several runs at once*. The ceiling
stays 4: Rein does not measure processor load. A Mac read a load of 157 just
after a restart, and treating that as "no room" would have stopped the machine
from working.

Four is elk's standing cap for a Mac, and it comes from the 2026-08-20 incident
where four concurrent agents took a machine's memory out and froze it. But four
is wrong in both directions on the same machine — timid on a 64 GB desktop,
still too many on a laptop with a simulator and two browsers open — so it is
the ceiling and the measurement decides the rest.

A run is budgeted **4 GiB of memory** and **10 GiB of disk under the work
directory**. So the ruling's thresholds fall out of the arithmetic: under 4 GiB
free and the memory term is zero; under 10 GiB free and the disk term is. The
floor is **one slot**, never zero — a runner that claimed nothing would be a
queue that silently stopped draining, which is worse than a run that is short of
memory and says so.

The slot count is logged **whenever it changes**, with the reason:

```
20:01:28 concurrency: 1 slot — held down by 5.0 GiB RAM free, budgeting 4.0 GiB of RAM a run (cap 4)
```

That line matters because a throttled runner and an idle one look identical
from outside. So does the one a waiting queue sends Elk on its beat,
`session.waiting_on`, which names the limit, who holds each slot and who is
next in line — a Wrangler queue's claim, ahead of every build. `docs/run-loop.md`
(*Who gets the next slot*) has the order.

How each half is measured, and why not the obvious way:

- **macOS** — `/usr/bin/vm_stat`, summing free + inactive + speculative +
  purgeable. Not `vm.page_free_count`: macOS keeps free memory near zero on
  purpose, so a 24 GB Mac with 5 GB genuinely spare reads under 100 MB there
  and every Mac would clamp itself to one slot forever. Not the Mach
  `host_statistics64` call either — that needs cgo, which `release.yml`
  disables so the darwin binaries cross-build.
- **Linux** — `MemAvailable` from `/proc/meminfo`, the kernel's own estimate,
  falling back to free + buffers + cached on a kernel older than 3.14.
- **Windows** — `GlobalMemoryStatusEx`'s `ullAvailPhys`.
- **Disk**, everywhere — the space available *to this user* (`Bavail`,
  `freeBytesAvailableToCaller`), on the filesystem holding `work_dir`, not `/`.

A platform that cannot measure a half does **not** constrain on it. Not knowing
is not the same as knowing there is nothing spare, and a runner that refused
work because it could not read `/proc` would be failing in the expensive
direction.

---

## Logs

Everything is under `~/.rein/log/`:

| | |
|---|---|
| `rein.log` | the run loop's own log — the one to read |
| `work.elk.rein.out.log` | whatever the process wrote to stdout: panics, mostly |
| `work.elk.rein.err.log` | and to stderr |
| `runs/<run id>.jsonl` | one run's whole event stream — what `rein tail` reads |
| `runs/<run id>.meta.json` | that run's queue, direction, status, worktree, branch |

`rein.log` answers "is the daemon alive and what did it claim"; `runs/` answers
"what did the agent actually do", which is the question `rein.log` was never
going to answer. `rein tail <run id>` renders one; `rein tail` with no argument
is the live view over all of them. See [`tail.md`](tail.md), including how they
are pruned (`log_keep_runs`, newest 50).

The service also listens for a takeover on `~/.rein/run/control.sock` (a named
pipe on Windows), which is what `rein attach` connects to — a startup line says
so, and says why not when the endpoint is already held by another `rein run`.
The runner keeps serving its queues either way; the hatch is not a
prerequisite. See [`attach.md`](attach.md).

`rein.log` is **appended**, not truncated, so a `KeepAlive` restart does not
erase the reason for the last one. `rein service status` prints all three with
their sizes and modification times, which is usually enough to tell which one
has the answer.

A healthy idle log looks like this — the queues coming up, the slot count, and
then a line per queue whenever the depth changes and otherwise once a lease:

```
20:01:27 mac-claude: serving claude in "Elk Scout", permission mode full
20:01:27 mac-claude: host capabilities: claude (claude on PATH), …
20:01:28 concurrency: 1 slot — held down by 5.0 GiB RAM free, budgeting 4.0 GiB of RAM a run (cap 4)
20:01:29 mac-claude: online — 0 waiting
```

Nothing rotates them. They are small — an idle queue writes four lines an hour
— but a machine that has been running for a year should be looked at.

---

## Stopping, and what a stop costs

`rein service stop` cancels the loop's context, which interrupts any session in
flight and **hands its run back to Elk at once**, as interrupted: a line on the
run saying a restart cut it off, and a stop Elk restarts on a ready agent
without asking anyone. The run is never reported finished or failed, because an
outcome that did not happen is worse than no outcome. That is the same contract
as Ctrl-C on `rein run`. A Rein that is killed outright hands its runs back on
its next start. [`run-loop.md`](run-loop.md) has the calls, under *Stopping
hands each interrupted run back*.

`uninstall` stops it and removes the definition. It touches nothing else — the
config, the keychain tokens and any worktrees under `work_dir` are left exactly
as they are.

---

## Upgrading

Replace the binary at the installed path. That is the path on the `command`
row of `rein service status`, which is read from the installed definition
(the plist's `ProgramArguments`, the unit's `ExecStart`, the Windows service's
binary path or the sign-in task's action), not from the copy of Rein you ran
`status` with. When the two differ, status adds one line saying which copy
upgrades the service: the Elk app's (update the Elk app) or a standalone one
(upgrade the copy at the path it names). Upgrading any other copy changes
nothing the service runs.

Released services check that path every
60 seconds. When its version changes, every queue stops claiming, heartbeats
continue, and active runs finish, including their Elk review waits. There is no
drain timeout. Rein exits with code 75 once idle; the service manager launches
the new binary. Reinstalling the same version does not restart it. A missing
binary or a failed version probe leaves the daemon running.

Before it drains, the daemon asks the new binary how it reads the live config —
`<new binary> config check --json --config <config.toml>` — and compares that
with its own reading of the same file (`ark:rein#67`). If the new version would
fail to load the file, drop a queue, take a repository away from a queue, or
leave a queue with no default where it has one now, the upgrade is refused:
the daemon keeps serving on the running version, logs `upgrade: NOT restarting
into …` with each queue affected, and every queue's heartbeat carries the
reason as `session.waiting_on` when it has nothing more pressing to say. This
is the check v0.8.4 needed: it stranded every run on multi-workspace machines
whose configs had no `repos` lists, and nothing looked before restarting into
it.

A refusal is not sticky. Fix `config.toml` — `rein config check`, run with the
new binary, shows how it reads the file — and the daemon checks again when the
file changes and restarts into the new version once nothing is stranded.
Restarting the service by hand takes the new version as it is, because the
binary on disk already is the new one; so does any other restart, a reboot
included. A queue that is already broken on the running version does not hold
an upgrade: only what the upgrade itself would take away counts.

The check fails open. A binary with no `config check` (anything released before
it), one that does not answer within 15 seconds, or one whose report uses a
newer schema than the running version reads is restarted into unchecked, and
the log says so.

A change to `config.toml` is applied to the queues it actually changes
(`ark:rein#233`). The same 60-second check hashes the file. A comment-only
rewrite changes nothing. A queue whose settings changed stops claiming at
once, finishes the run it already holds on the old settings, and then takes
the new ones. Every other workspace keeps claiming. The process does not
exit. Enrolling or naming a queue therefore does not interrupt a live run
on another workspace. A binary upgrade still drains the whole process and
exits 75. The refusal applies here too: if this build cannot load the
changed file, or the change would drop every queue, take a repository from
one in a way that strands it, or rename a workspace out from under its
queues, the daemon keeps serving on the config it started with, logs
`config: NOT applying the changed config.toml` with each queue affected,
and checks again when the file changes again. An identical rewrite, or a
file that cannot be read, changes nothing.

To opt out, set `self_restart = false` at the top level of `config.toml` and
restart once to load that setting. Upgrades then require a manual
`rein service stop && rein service start`. Automatic restart, for a binary or a config change, defaults to on,
but interactive runs, `--once`, `--dry-run`, and `dev` builds never drain.

A daemon predating this feature needs one last manual restart to pick it up.

### This computer's switches

Two top-level keys, both on when `config.toml` leaves them out, are the Elk
app's Settings › Agents › This computer toggles. Set them with
`rein config set <key> true|false`; a service that rereads its config (above)
takes the change with no restart.

- `fresh_session_on_full`: when a build session's context passes 80% of its
  window at the end of a turn (no ask open, no stop or limit), Rein asks it to
  write `.elk/handoff.md` in the worktree, then ends that session; the next
  message starts a new one seeded with the work order and the handoff, and
  the build's chat says so. Only adapters that report a context reading
  (Claude today) do this. It is not asked again until a reading drops back
  under the threshold.
- `groom_build_output`: after each worktree removal, and whenever free disk
  falls under one run's share, Rein deletes the build output of run worktrees
  it has already reaped: Xcode DerivedData whose `info.plist` WorkspacePath
  is under `work_dir`, and, where the dev-build wrapper is installed, its
  cache entries for those paths (through `dev-storage retire`). A path counts
  only when its run directory under `work_dir` no longer exists. Bytes freed
  go to `~/.rein/state/groom.json` (`last_freed_bytes`, `last_freed_at`,
  `total_freed_bytes`).
Reinstall the service only if the executable path or PATH changed.

`rein service install` refuses if the binary it would install is under the
temporary directory, which is what `go run ./cmd/rein service install`
produces: that service would break the moment the file was cleaned up.

## When something is wrong

| Symptom | Look at |
|---|---|
| `status` says *not installed* after an install | the install printed a path — is the plist/unit there? |
| installed, not running | `~/.rein/log/work.elk.rein.err.log`, then `rein.log` |
| `no stored token … run rein enrol` | the keychain section above |
| every run goes `stuck` at preflight | PATH: `rein service status` prints the captured one |
| nothing in any log, ever | the binary path in `status` — has it moved? |
| the loop is up but claims nothing | `concurrency:` in `rein.log`, and `rein status --online` |

## Windows without a password: the sign-in task

`rein service install` on Windows with no password (no `--password`, no
`REIN_SERVICE_PASSWORD`) no longer refuses. It registers a Scheduled Task,
`\Elk\Rein`, that starts `rein run --at-login` when you sign in, with your own
sign-in token, so nothing asks for or stores your password (ark:scout#4306).
`rein setup` does this by itself. `rein service start | stop | status |
uninstall` act on the task when it is there.

The task captures absolute paths at installation: `--config` if supplied,
otherwise `$REIN_HOME/config.toml`, otherwise `~/.rein/config.toml`. It also
captures the Rein home (`REIN_HOME`, otherwise `~/.rein`) and restores it for
the runner and its restarts, so the keyring, state and work directories use
the same home as the installing command. Reinstall the task to change these
paths. `REIN_KEYRING` selects the keyring backend, not its home; there is no
CLI flag for it, so the task does not capture a shell-only backend override.

`--at-login` keeps one supervised runner going and starts it again after an
upgrade or a settings change (exit 75), or a crash, the job launchd and
systemd do elsewhere. It runs through `conhost.exe --headless`, so no console
window opens. The trade: it runs only while you are signed in, which is also
the only time Credential Manager, where Rein's Elk token lives, can be read.
Pass a password to get the Windows service instead.

## Settings chosen in the Elk app

A worker's landing policy and the secrets its tasks may use can be set in the
Elk app (scout migration 0599). Elk hands them over on the heartbeat; Rein
writes them into `config.toml` (`land`, and `[queues.secrets]` entries of the
form `NAME = "elk-secret/NAME"`) and restarts between tasks, as for any config
change. Entries a person wrote under any other keychain service are left
alone. Values never pass through Elk: the Elk app on the worker's own computer
stores them with `rein secret set NAME` (value on stdin) under keychain
service `elk-secret`.

## The vault broker's caller token

Elk's `vault-run` reads a secret through Scout's vault broker when the run's
environment carries a caller token, and otherwise logs `vault broker
no_connector; fell back to Management API` and reads it with the machine's
Management API key. A queue with no secrets map that keeps the vault
(`supabase-vault`) hands each run its own token, as `ELK_CONNECTOR_TOKEN`:

```sh
rein secret broker set --queue mac-claude   # the token on stdin
rein secret broker rm --queue mac-claude
```

It is one keychain item per queue, at service `rein-vault-broker` and account
`<workspace>/<queue>`, read fresh at the start of every run, so a new token
takes effect at the next run without a restart. It joins every redactor of the
run, as a mapped secret does, and the run's prompt names the variable and
never the value. It must not be the queue's own Elk token, which Rein claims
with and a run must never hold; Rein refuses that, a value shorter than eight
characters, and anything the broker would not accept as a token. With no item,
or one it refuses, the run goes ahead as before and the run log says why.
A secrets map can never name a `rein-vault-broker` item, so no queue's run
reaches another queue's token.

It is per queue rather than minted per run because Elk mints run-bound tokens
only for its cloud-hosted queues today; a machine has no call to mint one with.

On Linux without a systemd user manager (including containers without a user
bus), `rein service status` reports **service manager unavailable** and exits
successfully. This is distinct from **not installed**. Unexpected errors such
as permission denied still exit unsuccessfully.
