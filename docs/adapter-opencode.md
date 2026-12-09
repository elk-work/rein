# The opencode adapter: probe

**`ark:rein#168 (01M7F1RSFH8KXRH27RY1821F2R)`. Package `internal/adapter/opencode`. Agent kind `opencode`.**

What OpenCode does on the wire, recorded 2026-12-06 against `opencode v2.4.5`
(Homebrew `anomalyco/tap/opencode-v2`) on an OpenRouter key, before any
adapter code. Task 1 of the scout plan
`docs/superpowers/plans/2026-12-03-any-model-builds.md`; Tasks 2 to 4 read
the facts below. Recordings are in `internal/adapter/opencode/testdata/`,
made by `testdata/record.mjs` (keys blanked to `<KEY>`, local paths to
`<HOME>`, `<SCRATCH>`, `<CONFIGHOME>`). The six cases cost $0.26.

## Gate: passed

- **Live multi-turn with streamed steps:** yes (`plan-then-build`,
  `stop-continue`, `restart-load`).
- **A permission request before a tool runs:** yes, for every shell command
  under `"bash": "ask"` (`install-asks`, `shell-env`, `plan-then-build`).

## Transport: ACP over stdio

`opencode acp`, run with the worktree as its working directory. ACP protocol
version 1. It has everything a build needs, so `opencode serve` was not
tried:

- `loadSession: true`, plus `sessionCapabilities` close, delete, fork, list,
  resume and additionalDirectories;
- `_meta.steering.supported: true`: mid-turn steering is offered (not
  exercised yet);
- `mcpCapabilities.http: true` (`sse: false`), for the run connector.

## Version floor and launch

**2.4.5.** 2.x changed the wire from 1.x: 1.2.6 answered `session/new` with
`modes` and `models`; 2.4.5 answers with `configOptions` (`model`, `effort`,
`mode`) and takes `session/set_config_option`. Do not accept 1.x. Pin the
version Rein installs; a user's own copy can drift (this Mac had 1.2.6 from
Homebrew's plain `opencode` formula, which stops at 1.x).

Launch: `opencode acp`, env below, cwd = worktree.

## Models: plan and build agents

- Ids are `<provider>/<model>`: `openrouter/google/gemini-4-neon`,
  `openrouter/amazon/ergo-1.0`.
- The plan model and the do model go in the config as `agent.plan.model` and
  `agent.build.model`; `model` is the default.
- Switch per turn with `session/set_config_option {configId: "mode", value:
  "plan" | "build"}`. Confirmed from OpenCode's own session store: the plan
  turn ran on Gemini 4 Neon, the build turn on Amazon Ergo.
- Trap: the `model` config option keeps reporting the default `model` in
  either mode, and no update names the model a turn used. Rein reports the
  model from the mode it set, not from OpenCode's events.
- **Switching the model mid-session works** (2026-12-07, `model-switch`):
  `session/set_config_option {configId: "model"}` between prompts, and the
  next prompt runs on it, read from the session store. The set model then
  wins over `agent.build.model` for build turns. **A loaded session keeps the
  model it last ran on**, not the config's default: `session/load` reports
  it as the `model` option's `currentValue`, so the adapter sets the do model
  before a build prompt whenever OpenCode has another. A switch the builder
  makes in Elk (run_inbox's `build.do_model`) restarts the session between
  turns on a config that names the new model, with its output limit and its
  provider's key, then loads it and sets the model.
- Set an output limit per model:
  `provider.openrouter.models.<id>.limit.output`. Without it OpenCode asks
  for the model's whole allowance (65,536 and 131,072 tokens here), and
  OpenRouter reserves credit for it and refuses a low balance
  (`provider-refusal`). Its own system prompt is about 22,000 input tokens.

## Key, config home, and switches

- Key: `OPENROUTER_API_KEY` in the child's env.
- Config home: `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_STATE_HOME`,
  `XDG_CACHE_HOME` under the run's state directory, and `OPENCODE_CONFIG`
  naming the generated config file. Sessions live in
  `$XDG_DATA_HOME/opencode/opencode.db`.
- **`OPENCODE_DISABLE_PROJECT_CONFIG=1` ignores the repository's own
  `opencode.jsonc`.** Without it a repo config with `"bash": "allow"` ran
  `echo hi` with no ask, and its extra provider was offered
  (`repo-config-honored`); with it the command asked first and only
  OpenRouter was offered (`repo-config-ignored`).
- `"disabled_providers": ["opencode"]` removes OpenCode's own free models,
  which are otherwise the default when no key is set.
- Seen in the binary, not yet tested: `OPENCODE_DISABLE_AUTOUPDATE`,
  `OPENCODE_DISABLE_FREE_MODELS`, `OPENCODE_DISABLE_MODELS_FETCH`, and
  `OPENCODE_DISABLE_CLAUDE_CODE` (with `_PROMPT` and `_SKILLS`: OpenCode
  reads Claude Code's files by default). The adapter sets `_AUTOUPDATE` and
  `_CLAUDE_CODE` (an unknown variable costs nothing); `_FREE_MODELS` is
  covered by `disabled_providers`, and `_MODELS_FETCH` would hide the model
  catalogue.

## What the adapter does with it

- A build's first turn runs in mode `plan` on the plan model; when it ends
  `end_turn`, the adapter sends "Go ahead with that plan." in mode `build` on
  the do model, and the two are one turn to the run loop. A stop, a refused
  ask or a provider refusal in the plan step ends it there. Every later turn,
  and every resumed session, runs in `build`. No plan model, no plan step.
- A shell command asks over ACP (`"bash": "ask"`); the session answers it
  with Claude's live ask policy (`askpolicy.ShellAsk`), allowing what is free
  and raising the rest as an ask with its kind. Edits in the worktree run
  free; one outside it asks under `"external_directory": "ask"` as kind
  `edit`, read as an `outside` ask (`outside-edit`; refusing ends the turn
  and nothing is written).
- `session/load` of an unknown id answers `-32602 "Invalid params: session
  not found: <id>"` (`lost-session`), which the adapter returns as
  `ErrSessionNotFound`.
- `Timeouts.Idle`: a turn with no event from OpenCode for that long, with no
  ask open, is cancelled and the session ends timed out, as a Claude build's.
- A message sent mid-turn waits and runs as the next turn (steer `no`).
- The plan step's message says building starts automatically after it, and
  not to ask questions or mention modes or agents: OpenCode's own plan-mode
  text tells the agent to discuss the plan with the user and to ask them to
  switch agents before building. A plan step that calls `ask_person` is not followed
  by the go-ahead: the turn ends there, and the builder's answer runs as a
  build turn on the do model.
- A shell ask whose command OpenCode does not show, a fetch, or any other
  tool asks as `unknown`, `network` and `unknown`. On autonomy auto, in the
  write sandbox, everything but a push or an upload runs unasked; outside
  it, only what the ask policy reads as an install or a network call (see
  "The ask policy on autonomy auto" below).

## Goals: OpenCode's own `/goal` (2026-12-07)

OpenCode 2.4.5 offers `goal` in `available_commands_update` ("keep working
until an objective is met [pause|resume|clear]"). Probed against the real
binary (`goal`, `goal-stop-load`):

- `/goal <objective>` as a `session/prompt` answers `end_turn` at once, with
  no usage, and starts the work **in the background**: none of it streams to
  the client, and with no prompt open a shell ask hung until the process was
  killed. So the adapter sends `/goal <objective>` and at once a plain
  prompt ("Work toward the goal."), and the goal's work runs under that
  prompt, streamed, asks included. The first step's own asks arrive with no
  command (`rawInput` absent), so they reach the person as `unknown`.
- When the agent stops, a reviewer checks the conversation against the
  objective; if it is not met, OpenCode adds "Continue working toward the
  active goal" and the agent carries on, **inside the same prompt**, which
  returns only when the goal is met or the agent stops. The reviewer's notes
  never reach the client, so an OpenCode goal raises no goal checks: the run
  loop's two-hour cap and Stop bound it, never the 25-check cap.
- Bare `/goal` says where the goal stands, as JSON-RPC error `-32603`:
  `Goal achieved: …` (met), `Goal active: …` or `Goal paused: …` (open), or
  the usage line alone (no goal). The adapter asks after every turn while a
  goal is set.
- `session/cancel` pauses the goal (`Goal paused`); nothing carried on in
  the next 25 seconds. `session/load` of a session with a paused goal starts
  nothing. `/goal clear` clears it.

## Events

All on `session/update`, by `sessionUpdate`:

| kind | what it carries |
|---|---|
| `agent_message_chunk` | reply text |
| `agent_thought_chunk` | reasoning text |
| `tool_call`, `tool_call_update` | title, kind (`execute`, ...), `rawInput` (`command`, `workdir`), status, `rawOutput.metadata.exit` |
| `usage_update` | `used`, `size` (context), `cost {amount, currency}`, cumulative for the session |
| `config_option_update` | the current `mode` and `model` |
| `session_info_update`, `available_commands_update` | session title, slash commands (`goal`, `review`, `compact`, ...) |
| `user_message_chunk` | replayed history after `session/load` |

No `plan` update appeared, even in plan mode. Turn end is the
`session/prompt` result: `stopReason` (`end_turn`, `cancelled`) and `usage`
(`inputTokens`, `outputTokens`, `thoughtTokens`, `cachedReadTokens`,
`totalTokens`).

## Permission requests

`session/request_permission` with `toolCall` (`title`, `kind`, `rawInput`)
and options `allow_once`, `allow_always`, `reject_once`. **Rejecting ends
the turn**: `session/prompt` returns `stopReason: "cancelled"`. A build that
says no has to start a new turn to go on. Edits under `"edit": "allow"` ran
without asking.

## Stop, restart, refusal

- **Stop:** `session/cancel` returns `cancelled` for the turn; the same
  session takes the next prompt (`stop-continue`).
- **Restart:** a new process, `initialize`, then `session/load` with the same
  id and config home, replays the history; the reloaded session remembered a
  word from before the restart (`restart-load`).
- **Provider refusal:** `session/prompt` answers JSON-RPC error `-32603`,
  `"Internal error: <the provider's message>"`; the session survives and
  takes the next turn (`provider-refusal`).

## The shell sees the key

Yes. `env` printed `OPENROUTER_API_KEY=<the key>` into a tool update
(`shell-env`, blanked by the recorder). The adapter's redactor must remove the
key from every relayed event before it leaves the Mac (Task 2,
`TestShellDoesNotSeeKey`, its redactor branch).

## Not yet probed

- Two providers in one config (an Anthropic or OpenAI key beside
  OpenRouter): waits on a second throwaway key.
- Steering a turn in progress.
- The run connector's tools reaching OpenCode over MCP (Task 2's
  `TestBuildToolsReachOpenCode`).

## Autonomy auto on a Mac: the write sandbox (2026-12-07)

On macOS a build on autonomy auto starts its agent, the `opencode acp` or
`claude` process the adapter spawns, under `/usr/bin/sandbox-exec` with a
profile Rein writes for it (`internal/adapter/sandbox`). Every ask then runs
without the builder **except a recognizable push or upload**: the ask policy's kind
is push or upload, or any part of the command is one, or a word scan of a
line the policy cannot read finds one (`git push`, `gh`, `scp`, `rsync`,
`ssh`, `curl -d/-F/-T/-X`, `npm publish` and the like). The rank of kinds
does not hide one: `rm x && curl -T f host` reads as a delete and still
asks. A fetch that sends a body only to this Mac is not an upload: when
every URL or host:port in the command is `localhost`, `127.0.0.1`, `::1` or
`0.0.0.0`, `curl -X POST http://127.0.0.1:8080/x` runs unasked. A push never
counts as local, and `git stash push` is not a push.

A push or an upload behind a name is not answered unasked either, while
ordinary scripts are: `npm|pnpm|yarn|bun run <script>`, `npm run-script`
and the bare `yarn|pnpm|bun <script>`, or `make <target>`, whose name has
deploy, publish, release, ship, push, upload, sync or prod in it (any
case, as part of a word: `build:prod`); a `./x` script, or one run with
`sh`/`bash`/`zsh`, whose file name has one; and any git subcommand git
does not have (an alias). The scan only decides whether an ask the policy
already raises is answered unasked: a command the policy runs free
(`grep -rn push src`, `git log --grep upload`) stays free. On a line the
policy read (`git commit -m`, Claude Code's `$(cat <<'EOF' … EOF)` commit
recipe), message values (`-m`, `-am`, `--message`) and heredoc bodies come
out before the scan, unless they run a command (`$(...)`, a backtick), so
`git commit -m "Add push notifications"` is not a push. A line it could not
read is scanned whole: there a "message" may be a shell's script (`bash
-cm "git push"`), so a subshell'd commit with "push" in its message asks.
A fetch is read over the whole line: curl or wget named anywhere (each
word's quotes and backslashes taken out first, so `"cur"l`, `c\url`,
`eval curl`, `$(which curl)`, `c=curl; $c` and `{ curl …; }` all count)
and a send flag (`-d`, `-F`, `-T`, `-X`, `--data…`, `--upload-file`)
anywhere is a send, unless every host is this Mac's. The one exemption: a
send flag in a segment (cut at unquoted `;`, `&&`, `||`, `|`, `&`,
newlines, parentheses and backticks) whose command, past env assignments
and wrappers, is a named local runner (`python`, `python3`, `node`, `npm`,
`pnpm`, `yarn`, `bun`, `deno`, `ruby`, `php`, `go run`; not `npx`): the
preview `(nohup python3 -m http.server -d dist 8080 > log 2>&1 &) ; curl -s
http://127.0.0.1:8080/` runs free. Quoted text is scanned again as a line
of its own, so `python3 -c "…curl -T f https://x…"` asks. A line with `${`
or `$'`, or whose quotes do not close, gets no exemption. A word with a dot and no scheme
(`evil.example/x`) counts as a host for the local check, unless it starts
with `@` or follows `-H`/`-o`, and an address written as one number
(`2130706433`, `0x7f000001`) is never local. Accepted limit: a nested
interpreter (`python -c`, `node -e`) or a plainly named script that sends
data runs unasked. Network stays open: reads, fetches and installs reach
the internet as before.

The profile is `(allow default)`, then `(deny file-write*)`, then writes
allowed only to:

- the build's worktree;
- the git storage a commit needs: the shared `objects`, `refs`, `logs/refs`
  of the repository's common dir, and exactly its `packed-refs`,
  `packed-refs.lock` and `packed-refs.new` (by name, never resolved, so a
  link planted there does not move the rule), and the worktree's own
  git dir (`<common>/worktrees/<name>`: its index and HEAD), except that
  entry's `commondir` and `config.worktree` and the worktree's `.git`, which
  say where git's repository and config are (`sandbox.GitDenies`). Never the common dir's `config` or `hooks`, which
  Rein's own git and the person's read outside any sandbox. The common dir
  is never asked of the worktree, whose `commondir` names it: it is the
  entry's grandparent, and must be the source repository's own, asked of
  that repository, or no profile is written. Otherwise an agent that pointed
  `commondir` at another repository's `.git` got write access to that
  repository's objects and refs in the next profile (B7 review, round 3);
- the temp dirs: `$TMPDIR`, `/private/tmp`, and the per-user
  `/private/var/folders/<x>/<y>/T` and `C`;
- `/dev/null`, `/dev/zero`, `/dev/dtracehelper`, `/dev/ptmx`, `/dev/tty*`
  and `/dev/fd`;
- Rein's own shared package cache, `<REIN_HOME>/caches`, and none of the
  person's (`~/.npm`, `~/.cache`, `~/Library/Caches`, `~/go/pkg/mod`,
  `~/.cargo`, `~/.bun`), which their own tools read outside any sandbox.
  The agent's environment points every package manager there:
  `npm_config_cache` (`npm`), `npm_config_store_dir` (`pnpm`), `CARGO_HOME`
  (`cargo`), `GOMODCACHE` (`go-mod`), `GOCACHE` (`go-build`),
  `BUN_INSTALL_CACHE_DIR` (`bun`), `PIP_CACHE_DIR` (`pip`), `UV_CACHE_DIR`
  (`uv`), and for Claude Code `XDG_CACHE_HOME` (`xdg`; OpenCode keeps its
  own). git, curl, node and python (`venv`, `http.server`) need nothing in
  `~/Library/Caches`: checked with the sandbox's denial log;
- the agent's own state. OpenCode: its `data`, `state` and `cache` homes
  under Rein's OpenCode root, never its `config` home (Rein makes the empty
  `config/opencode` folder it wants at start) or `runs/`, which hold what it
  may do. Claude Code: only this worktree's transcripts,
  `~/.claude/projects/<the worktree's path, every non-alphanumeric
  character a dash>`, which a resume reads. Not `~/.claude.json` (it holds
  the person's MCP servers) and nothing else in `~/.claude` (settings,
  hooks, shell snapshots and memory their own sessions read outside any
  sandbox). Verified with 2.1.337: a session starts, runs Bash, commits, and
  a new process resumes it, with only that writable. `CLAUDE_CONFIG_DIR`
  would move all of Claude Code's state to a Rein folder, but a session
  started with it is "Not logged in": the login is in the keychain under the
  default folder.

Then denied again, last so they win: the worktree's own `.git` (a linked
worktree's pointer file) and `.claude`, and Rein's own temp dirs
(`$TMPDIR/rein-*`, `/private/tmp/rein-*`), which hold sessions' settings
and MCP configs. Every write root itself (the worktree, each git path,
Rein's cache, Claude Code's transcript folder, OpenCode's homes) is denied
as a literal path: what is under it is writable, but the root cannot be
moved, removed or swapped for a symbolic link that the next profile would
resolve through. Rein makes each root before the agent starts. A root
that is already a symbolic link writes no profile, nor does a worktree
whose `.git` or `.claude` is one (their denies would land on the target), and a sandboxed build
in a linked worktree does not start at all, rather than run unsandboxed.
AppleEvents are denied (`appleevent-send`, and the
`com.apple.coreservices.appleevents` service): a build cannot script
Finder, Terminal or System Events. `open` still launches apps and URLs
through LaunchServices. The profile goes on the command line
(`sandbox-exec -p`), never in a file the agent could rewrite before a
resume, and a Claude Code resume keeps it.

Verified on this Mac (`internal/adapter/sandbox/sandbox_darwin_test.go`,
`TestIntegrationSandboxed`): writes inside the worktree, `git commit`,
`git stash`, `curl -o` into the worktree and an offline `npm install` work;
writes to `$HOME`, `/usr/local`, the worktree's `.claude/settings.local.json`
and `.git`, the main checkout's `.git/config` and `.git/hooks`, and beside
the worktree fail. OpenCode 2.4.5 (`TestIntegrationSandboxed`) and Claude
Code 2.1.337 (`TestIntegrationSandboxedLiveSession`) run a real build turn
inside it through the adapters: they commit, and a write beside the
worktree fails.

If `sandbox-exec` is missing or does not start with the profile (a trial
run of `/usr/bin/true` under it, before the agent), the agent starts as
before, the session reports that it is not sandboxed and why
(`SandboxFailure`: sandbox-exec's own stderr, trimmed), the run loop logs
that in one line, and the strict allowlist below decides. Nothing is ever answered as
sandboxed unless the session really is. A build switched to ask keeps a
sandboxed session where it is (everything asks there); a build switched to
auto whose session is not sandboxed restarts it in the sandbox at the next
turn boundary, as a model switch does.

Limits: the sandbox bounds writes, not reads, the network or IPC. A command
the policy cannot read that sends data through a program the word scan
does not know (`python -c`, `node -e`) runs unasked. A tool that starts
its own sandbox (`swift build`, some browsers) may fail inside this one,
and so does anything that writes outside the list (a global install,
`brew install`, Go's `~/go/pkg/sumdb`, Gradle, Xcode's DerivedData): it
runs unasked and fails. The build's prompt says so: it works in a sandbox
where writes outside the project fail, installs and checks run unasked, a
recognizable push or upload is put to the person, and a global install or
system change goes through `ask_person`. One shared cache serves every
build on the Mac, so one build can leave a package in it for the next;
npm, Go and cargo check what they read against lock files and checksums.

### A browser and device screenshots in the sandbox (Task B3, 2026-12-08)

A build gets the Mac's Chrome as a run does (`giveChrome`): the `chrome`
wrapper on its PATH and `REIN_CHROME`. The wrapper sits in Rein's own
`$TMPDIR/rein-chrome-*`, which no build's write sandbox can write, because
that folder goes first on the run's PATH: a sandboxed build that could
write it could plant a `git` or a `node` there, run next by an unsandboxed
run (an ordinary run, an ask build) or by its own agent CLI. The profiles
each launch makes go in a second folder, `$TMPDIR/elk-chrome-*`, which is
writable from inside the sandbox and is on no PATH. Both are removed when
the run ends. The invariant: nothing on any run's PATH is writable from
inside a build sandbox; only the profile folder is.

Device screenshots the agent saves under `<worktree>/.elk/shots/` are posted
to the build at each turn end (`create_image_upload` with `snapshot` and
`source: "device"`, the PUT, `update_build` with the path) and deleted once
recorded. Elk's reply must echo `source: "device"`: an Elk that dropped the
field would file the shot as an ordinary Preview snapshot the builder's
teammates see, so a reply without the echo, or with another source, is a
refusal and nothing is uploaded. A refused shot stays in place, the refusal
is logged once, and the turn goes on. Rein makes `.elk/shots` at each start
and adds `.elk/` once to the source repository's `info/exclude` (resolved
through the source checkout, never the worktree, whose `.git` the agent can
rewrite; nothing when the build names no source repository), so nothing in
`.elk` (shots, an Xcode `-derivedDataPath .elk/dd`) reaches Changes or a
commit. Rein reads and deletes the shots through an `os.Root` at the
worktree, regular `.png` files only, opened without blocking (a pipe put in
a shot's place is refused, not read forever), at most 10 per turn end, each
a PNG of at most 5 MB, so a link the agent plants cannot make Rein read or
delete outside the worktree.

Nothing photographs the person's desktop, nor a simulator or device the
build did not start (`internal/runner/prompt.md`'s rule): the prompt tells
the agent to create and boot its own simulator (`xcrun simctl create`,
`xcrun simctl boot <udid>`), screenshot it by its udid, and shut it down and
delete it when done, never one it did not create; and for Android to start
its own emulator and screenshot it with `adb -s <its serial>`, never a
device it did not start. The screencapture gate stays on the build's PATH.

Probed on this Mac (Chrome 158, Xcode's `simctl`, macOS 26), each command
run under the profile a sandboxed build gets for its worktree:

- `chrome --screenshot=.elk/shots/x.png` with its profiles in
  `$TMPDIR/rein-chrome-*`: fails, `mktemp: mkdtemp failed on
  …/rein-chrome-…/profile.XXXXXX: Operation not permitted` (the profile
  denies `<temp>/rein-*`). Hence the profiles folder is `elk-chrome-*`, and
  the wrapper stays in `rein-chrome-*`.
- The layout as shipped, real Chrome, under the profile: `chrome
  --screenshot` writes the PNG (640x480); writing `git` into the wrapper's
  `rein-chrome-*` folder fails (`Operation not permitted`); writing into
  the `elk-chrome-*` profiles folder succeeds.
- With profiles in `elk-chrome-*` and Chrome's own sandbox on: Chrome starts, then every helper dies
  with `sandbox initialization failed: Operation not permitted` and Chrome
  exits on a trap (133). macOS applies no sandbox inside another, and
  `--no-sandbox` is the only fix; no write rule helps. With `--no-sandbox` it
  writes the PNG (800x600, checked by eye). So the wrapper asks
  `/usr/bin/sandbox-exec` for a trial sandbox at each launch and adds
  `--no-sandbox` whenever that fails, which is inside any macOS Seatbelt
  sandbox: a build's write sandbox, and an agent's own sandbox on an
  ordinary run (grok's, for one). A profile of `(allow default)` alone does
  not count: macOS nests that. The trade, accepted in review: inside such a
  sandbox, a page runs without Chrome's own sandbox, held only by the outer
  one (for a build, writes bounded; reads and the network open). The agent
  could pass `--no-sandbox` itself anyway; a run outside any sandbox keeps
  Chrome's.
- A simulator of the build's own, start to finish: `xcrun simctl create
  elk-b3-probe <iPhone 17> <iOS 26.3>`, `xcrun simctl boot <udid>`,
  `xcrun simctl bootstatus <udid> -b`, `xcrun simctl io <udid> screenshot
  .elk/shots/own.png` (a 1206x2622 PNG), `xcrun simctl shutdown <udid>` and
  `xcrun simctl delete <udid>`: every step exits 0, no rule needed (the
  CoreSimulator service writes the device, outside the sandbox). No
  existing device was touched, and the probe device is gone.
- `xcodebuild -derivedDataPath .elk/dd`: not probed (one-slot Mac). Expected
  to need, beyond `.elk/dd` in the worktree, `~/Library/Caches/com.apple.dt.xcodebuild`,
  `~/Library/Developer/Xcode/DerivedData` (`ModuleCache.noindex` when not
  under the derived data path), `~/Library/Caches/org.swift.swiftpm` and
  `~/Library/org.swift.swiftpm` for packages. None is allowed yet; add each
  only once a probe shows it is needed, never `~/Library` whole.
- `adb -s <serial> exec-out screencap -p`: not probed (no `adb` on this
  Mac). It writes through the shell's redirect into the worktree, which is
  allowed.

## Asks in plain words (2026-12-07)

An ask's body is `<sentence>\n\n<command or tool>`: the app shows the
first paragraph and puts the rest under Details. The sentence says what
and why in the builder's terms, never a command, path or flag: Claude
Code's own Bash `description`; for OpenCode, one call to
`anthropic/claude-haiku-5.5` on the build's own OpenRouter key with the
build's title and goal, 3-second timeout; otherwise a sentence by kind
("Run a command in this project."). A sentence that is not plain (a path,
a flag, a file name, too long) is not used.

Asks that leave this Mac or the project, or delete what was there (kinds
push, upload, outside and delete), always take the sentence by kind
("Sends your work to GitHub."), never the agent's or the model's, and their
body has no blank line: `<sentence>\n<command>`, so the app shows the
command on the card itself, whole (newlines shown as ` ⏎ `, no cut). An
ask of any other kind whose word scan says it sends (an unknown line, or a
`network` one that posts) is carded the same way, by its effect (push or
upload, the request's `sends`); an unknown one that does not takes
"Elk wants your OK before running this." with the command under Details.
Only install and network asks carry the agent's or the model's sentence.

## The ask policy on autonomy auto: what it guards, and its limits

Outside the write sandbox (any OS but macOS, or a sandbox that did not
start), this is what decides.

Two separate readings decide an ask. The ask policy
(`internal/adapter/askpolicy/askpolicy.go`, shared with Claude builds) says why
a call asks: install, network, upload, delete, outside, push or unknown. On
autonomy auto a call runs unasked only when its kind is install or network
**and** a strict allowlist (`internal/adapter/askpolicy/unattended.go`) reads
it as plain; anything else keeps its kind and asks. The allowlist fails
closed:

- every word matches `^[A-Za-z0-9@._:/=+,%~^-]+$`: no quote, backslash,
  `$`, glob, redirect, pipe or `;`; words are split on the ASCII space
  alone, and any other whitespace or control character (tab, NBSP, CR, VT,
  NEL, newline) means it asks;
- on Claude Code builds, the session's folder is certain: after any `cd`,
  `pushd` or `popd` but a plain, unquoted `cd <folder that exists inside the
  worktree>` alone or first in an `&&` chain, nothing in the session runs
  unasked;
- one command, or an `&&` chain whose every part qualifies;
- the shell's directory is inside the worktree and not in its `.git` or
  `.claude` folder;
- the program, subcommand and every flag are on the list:

| command | flags | operands |
|---|---|---|
| `npm install`/`i`/`add`/`ci`, `pnpm install`/`i`/`add`, `yarn add`/`install`, `bun install`/`add` | `--save-dev -D --save -S --no-audit --no-fund --legacy-peer-deps --silent --dev` | package names (`left-pad`, `left-pad@1`, `@scope/name`); never a path, URL, `git:`/`github:` spec, `user/repo` or a file (`.tgz`, `.tar`, `.zip`, `.whl`) |
| bare `yarn` | the same | none |
| `pip install`, `pip3 install`, `python -m pip install`, `python3 -m pip install` | `-U --upgrade -q --quiet`, `-r <file inside the worktree>` | package names |
| `cargo add` | `--dev` | crate names |
| `go get` | `-u -t` | module paths (`example.com/x@v1`) |
| `gem install`, `brew install` | none | names, never a path, tap or `.rb` |
| `curl` | `-s -S -L -f -I -sS -sSL -fsSL -fsS --silent --show-error --location --fail --head --compressed`, `-m`/`--max-time N`, `--retry N`, `-H`/`--header` (not `@`), `-o`/`--output` (a file inside the worktree, not `.git`/`.claude`) | http(s) URLs (no `?`) |
| `wget` | `-q --quiet`, `-O`/`--output-document` (a file inside) | http(s) URLs; with no `-O`, each URL's own file name must land inside and outside `.git`/`.claude` |
| `git fetch`, `git pull`, `git ls-remote` | `--all --prune --tags -q`, never `--prune` with `--tags` | the first a remote configured in the worktree (`git remote`), then branch names: no `:`, `+`, path or URL |

A flag's value never starts with `-`. Every path is resolved through
symlinks, and a link whose target is missing is outside. A `.git` or
`.claude` folder anywhere in the worktree counts, not only at its root.

`cargo fetch/build/test` and `go mod download/tidy` are not install or
network kinds today, so they always ask; the list does not name them.
Claude's WebFetch and WebSearch, and OpenCode's webfetch and websearch, are
network asks answered unasked on auto: a search always, a fetch only when its
URL is http(s) with a host and no user or password. Any other scheme
(`file://`, `ftp://`), or a URL that cannot be read, asks. They are
read-only GETs, the same accepted limit as curl's.

**It guards against accidents, not against a steered agent.** "Uploads
always ask" stops an agent sending this Mac's files by mistake (`curl -d`,
`-F`, `-T`, `--json`, `-H @file`, `wget --post-*`). It does not stop an agent
that means to: a GET's path, a header or a DNS name can carry data, and
those are plain network calls.

Known limits (2026-12-07 security reviews of rein#128):

- **Installs run the project's lifecycle scripts.** `npm install`, `pnpm i`,
  `yarn` and the rest run whatever `package.json` (or a dependency) says to
  run on install, which the agent can edit first.
- **Build and test scripts are the agent's own.** `npm test`, `make test`
  and `go test` run free, and the agent can edit what they run. The policy
  reads commands, not the scripts behind them.
- **Each command is read on its own.** `mv x tmp && rm tmp` deletes a file
  that was there before the build without a delete ask.
- **Still free in both modes, predating rein#128, for a follow-up** (each a
  regression case in `internal/adapter/claude/unattended_test.go`):
  `sort --compress-program=<prog>`; `go build -C <dir>`,
  `go test -coverprofile=<outside path>`, `go test -exec`,
  `go build -toolexec`, `go vet -vettool`; `rg --hostname-bin`;
  `git branch -dr`, `git branch --del` and `git reset --har` (abbreviated or
  clustered deleting flags); `cp x .claude/` and `mv x .claude` (a folder
  target that lands a file in `.claude`). A `cd` across `||`, or one inside
  quotes, can leave the shell somewhere other than where the policy places
  it.
