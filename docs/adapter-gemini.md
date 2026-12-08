# The Gemini adapter

`internal/adapter/gemini` drives Google's **Gemini CLI** (`gemini`) for agent
kind `gemini`, as it is already set up on the person's computer, on their own
Google AI Studio or Google Cloud key. Checked against Gemini CLI 0.64 on macOS,
2026-11-04.

## The person's own key, like Codex and Claude Code

Casey's ruling, 2026-11-11: Rein starts the person's installed Gemini CLI with
the setup it already has, the way the Codex and Claude Code adapters do. Elk
installs nothing and adds no key step. Google allows this on your own Google AI
Studio or Google Cloud key.

A personal Google sign-in is never driven by Rein in any form, and Rein never
starts **Antigravity**: a person who uses it adds Elk to Antigravity as a
connector, the way they add Elk to Claude. The Antigravity driver of
2026-11-10 (#78) and Elk's `antigravity` switch are removed; neither shipped
in a release.

## Which setup a run goes on

A run goes on a key, and only on a key (`keyAuth` in `home.go`):

| The person's Gemini CLI | The run |
|---|---|
| settings choose the Gemini API key or Vertex AI | runs on that choice |
| settings choose a Google sign-in, or nothing, and `~/.gemini/.env` is there or a key is stored for Rein | runs on the Gemini API key sign-in |
| no key anywhere | refused: **"Set up Gemini CLI on this computer with your own Google AI Studio or Google Cloud key first."** |

The run's settings carry that one choice and enforce it (`enforcedType`), and
nothing else of the person's `security.auth`. Gemini CLI then refuses to start
on any other sign-in, whatever else would choose one; unattended, it takes the
settings' choice before the environment's (its `validateNonInteractiveAuth`,
read 2026-11-11). Rein looks only at whether `.env` exists, never inside it.
The refusal matches
`adapter.ErrLoginRequired` and `adapter.ErrPreflight`, so Elk hears
`agent_login`, as for an expired Claude Code sign-in; Preflight says the same.
Not installed is the same line, and so is a run Gemini CLI ends because the
key it was set to use has gone missing ("you must specify the GEMINI_API_KEY").

Four more guards keep a run off a Google sign-in:

- **A repository's own settings.** Gemini CLI layers a worktree's
  `.gemini/settings.json` over the user's (measured: a checked-in
  `enforcedType: oauth-personal` opened Google's sign-in page). A repository
  whose settings choose anything but the Gemini API key, or that Rein cannot
  read, is refused before anything starts (`checkWorkspaceAuth`, `ErrNotPlanAuth`).
  A repository's `.env` can still set `GOOGLE_GENAI_USE_GCA`; that is harmless,
  because the enforced choice outranks the environment (measured on the lab
  Mac with it in the person's own `.env`: the run stayed on the key).
- **This computer's system settings.** Gemini CLI applies its system settings
  over every other layer (macOS `/Library/Application Support/GeminiCli/settings.json`,
  Linux `/etc/gemini-cli/settings.json`, Windows
  `C:\ProgramData\gemini-cli\settings.json`). They are held to the
  repository's rule (`checkSystemAuth`), except that Vertex AI is allowed there:
  it is a Google Cloud key, and whoever set it owns the computer.
- **The environment.** `GOOGLE_GENAI_USE_GCA`, which picks a Google sign-in,
  never reaches a run, whatever the daemon or a queue says; nor do
  `GEMINI_CLI_SYSTEM_SETTINGS_PATH`, `GEMINI_CLI_SYSTEM_DEFAULTS_PATH` and
  `GEMINI_CLI_AUTH_OVERRIDE`, which would point it at settings Rein never
  checked.
- **A sign-in prompt.** A session that prints Gemini CLI's sign-in prompt
  ("Opening authentication page", "Please visit the following URL to
  authorize") is stopped at once and fails as not set up, rather than wait for
  a person who is not there.

## A stored key, if there is one

A person's key in their own shell never reaches a Rein service, and no run
inherits `GEMINI_API_KEY` or `GOOGLE_API_KEY` from the daemon (both are
metered names in `internal/secretenv`). Gemini CLI's own `~/.gemini/.env` is
where its key normally lives, and the private home links it (below). A key
stored for Rein is the other way:

- Stored with `rein secret set GEMINI_API_KEY` (value on stdin), keychain
  service `elk-secret`. Optional: nothing asks for it.
- Read by the run loop for a gemini queue alone, handed to the adapter in
  `RunSpec.ProviderKey`, never `Env`, and set on Gemini CLI's process as
  `GEMINI_API_KEY`. Never on a command line, in a log line, or in a file; the
  run's redactors carry it.
- No other agent, task process or queue environment can carry a Google key:
  both names stay refused everywhere else.

## The private home

Each run gets a private Gemini CLI home (`GEMINI_CLI_HOME`, under
`<rein home>/gemini/runs/`), removed when the session ends, for the reason
Codex runs get a private `CODEX_HOME` (`ark:rein#21`): the person's own MCP
servers, the Elk connector among them, act as the person and must not reach a
run. What comes in from the person's own home (`$GEMINI_CLI_HOME` or `~`) is
their key setup and nothing else:

- `settings.json` carries the run's `security.auth` (table above), automatic
  updates off, and the run's own MCP servers.
- `.env` is linked, not copied (on Windows a hard link where a symbolic link
  needs a privilege). The files that hold a Google sign-in
  (`gemini-credentials.json`, `oauth_creds.json`, `google_accounts.json`) are
  never linked. On a Mac Gemini CLI keeps a Google sign-in in the keychain,
  which a private home does not hide; the run's settings never choose that
  sign-in, and the guards above keep anything else from choosing it.

`HOME` is left alone, so git, gh and SSH are the person's own as for every
other adapter. The child's environment is the scoped inheritance and the
queue's variables as they are, minus the names above, plus the private
home, trust and a stored key, which nothing can shadow.

## Trusted folders (`ark:rein#119`)

In a folder Gemini CLI does not trust, a headless run exits 55 before it
starts and no MCP server connects. Every run trusts its worktree with both of
Google's documented headless switches (geminicli.com/docs/cli/trusted-folders):
`--skip-trust` and `GEMINI_CLI_TRUST_WORKSPACE=true`. Measured: `gemini mcp
list` under a run's environment shows its server enabled; without the switch,
"disabled because this folder is untrusted".

The user-scope `elk-agent` server is deliberately not loaded (above); the run
reaches Elk through Rein, which reports for it.

## ACP (`--experimental-acp`, Task B6)

Gemini CLI runs over ACP on Rein's shared session layer (`internal/adapter/acp`),
one turn or live, and the one-shot `--output-format stream-json` path is gone.

Probed 2026-12-08 on the Gemini CLI installed on the probing Mac, **0.30.0**
(Homebrew, darwin/arm64), against a local stand-in for the Gemini API
(`GOOGLE_GEMINI_BASE_URL`) with a fake key: the Mac's own Gemini CLI is on a
Google sign-in, which Rein never drives. Recordings, paths scrubbed, are in
`internal/adapter/gemini/testdata/acp-*.jsonl`.

- **Flag:** `gemini --experimental-acp`. 0.30.0 has no `--skip-trust` (it exits
  "Unknown arguments: skip-trust"), so the ACP command line does not pass it;
  `GEMINI_CLI_TRUST_WORKSPACE` (home.go) still does.
- **Auth:** `initialize` lists `oauth-personal`, `gemini-api-key` and
  `vertex-ai`. No `authenticate` call is needed: `session/new` runs on the
  private home's `security.auth.selectedType` (`gemini-api-key` in the probe).
- **Methods:** `initialize` (protocol 1, `loadSession: true`, prompt image,
  audio, embedded context), `session/new`, `session/prompt`, `session/load`,
  `session/cancel`; the agent sends `session/update` (`agent_message_chunk`,
  `tool_call`, `tool_call_update`, `user_message_chunk`) and
  `session/request_permission`.
- **Usage:** the `session/prompt` result is only `{"stopReason":"end_turn"}`
  in 0.30.0: no token counts, so an ACP run reports no usage. The stream-json
  path's per-model stats are lost with it.
- **A refused key:** the `session/prompt` call fails with Google's words
  (`{"code":400,"message":"API key not valid. ..."}`), and the run fails on it.

## Permissions

| Rein | Gemini CLI | measured over ACP |
|---|---|---|
| `read_only` | `--approval-mode plan`, with `experimental.plan` set in the private home (0.30.0 refuses plan mode without it) | `write_file` "denied by policy"; no ask reached Rein; no file |
| `full` (one turn) | `--approval-mode yolo` | `write_file` ran; no ask |
| `ask`, and **every live build** | `--approval-mode default` | `session/request_permission` arrived for `write_file` (kind `edit`, with its location) and for `git push origin HEAD` (kind `execute`); each ran only after Rein answered `proceed_once` |

`accept_edits` (`auto_edit`) was not probed and is refused.

**Live builds: on.** The asks arrive in the mode a live build runs in, so a
push or an upload asks the person. A live build never runs with `yolo`; a
read_only one stays in `plan`, where a shell command was denied with no ask
too. Gemini's shell asks carry no `rawInput`, only a
title (`git push origin HEAD [current working directory …] (push)`), so the
ask policy cannot read the command and every shell call asks the person as
`unknown`; that over-asks, and never under-asks. Edits ask as `unknown` too.
Rein answers asks once only (`proceed_once`), never "Allow All Edits".

**Resume: still no.** `session/load` works, but 0.30.0 replays the history
*after* it answers (`streamHistory` is not awaited): the recording
(`acp-resume.jsonl`) shows one replayed update before the reply and the rest
arriving inside the next prompt, where they would read as the new turn's
answer. Each run's home is also removed at its end. So a resume answers
"session not found", and a build that rested starts a fresh session (it keeps
its worktree, not its conversation).

**MCP:** servers go in the private home's settings, as before, and not in
`session/new`, so each server is offered once.

## The person's own folders (`ark:rein#162`)

Unless the queue allows them (`personal_folders`), a run stays out of the
person's own folders (`adapter.PersonalFolderPaths`: Documents, Desktop,
Downloads, Pictures, Movies, Music and iCloud Drive; on Windows the known
folders where Windows says they are, and OneDrive). Gemini CLI has no
read-deny setting; what it has is its policy engine, and Rein uses that.

- The rules go in `<private home>/.gemini/policies/rein-personal-folders.toml`,
  the user tier. Yolo's allow-everything rule is in the default tier
  (priority 998 → 1.998); Rein's deny rules are 999 → 4.999, so they win in
  every approval mode. The workspace tier is switched off in Gemini CLI, so a
  repository cannot outrank them.
- One rule per folder, for `run_shell_command` and the file tools
  (`read_file`, `read_many_files`, `write_file`, `replace`, `list_directory`,
  `glob`, `grep_search`), matching the folder's absolute path or its path
  from `~`, `$HOME`, `${HOME}` (and `%USERPROFILE%`, `$env:USERPROFILE` on
  Windows) in the call's arguments. MCP tools are left alone: their
  arguments are text for another service.
- The file tools already refuse a path outside the workspace ("Path not in
  workspace"); the rules are what stop a shell command that names a folder.
  A command that reaches one without naming it (`cd ~; cat */x`) is not
  matched: like Claude Code's, this is a default, not a sandbox.
- A folder holding the run's own repository stays open.

**Gemini CLI drops a rule it thinks is a ReDoS risk, and runs on without
it.** Its check (`isSafeRegExp`, Gemini CLI 0.64) refuses any pattern
matching `\([^)]*[*+?{].*\)[*+?{]`, which is every pattern with a quantified
group. A first version using `(?:/|\\\\)+` loaded no rule at all, with only a
debug line to say so. The patterns use classes (`[/\\]+`), and Rein refuses to
start a run with a pattern that check would drop (`safeForGemini`).

Verified 2026-11-25 against Gemini CLI 0.64's own policy engine
(`createPolicyEngineConfig` + `PolicyEngine.check`, yolo, headless) with a
rule file this adapter wrote: `ls ~/Documents`, `cat "$HOME/documents/a"`,
`read_file /Users/me/Documents/x`, a shell-escaped `Mobile\ Documents`, and on
Windows `dir C:\Users\me\Documents`, `%USERPROFILE%\documents` and
`$env:USERPROFILE\Documents` were denied; `ls /Users/me/Documents2`,
`go test ./...` and an MCP call mentioning `~/Documents` were allowed. No
model turn was run.

## The probe

`gemini --version` answers, and Gemini CLI is on a key (table above).
Presence-only: Gemini CLI has no command that checks a key without sending a
prompt. A bad key surfaces as the run's own error, in Google's words.

## Not yet

- **resume** — each run's home is private and removed, and Gemini CLI keeps
  its sessions there (`ark:rein#120`, closed with that reason).
- **the Elk run connector** — not offered, as for Codex and Grok, until
  Gemini CLI's `excludeTools` is verified against Rein's proxy.
- **effort** — Gemini CLI has no effort flag; a queue's effort is noted in the
  run and not applied.

## Windows (`ark:rein#151`)

Gemini CLI is listed for Windows. It is the same program, installed with
`npm install -g @google/gemini-cli` (a `gemini.cmd` shim, found on PATH or in
`%APPDATA%\npm`), with the same private home, settings and environment; the
environment is filtered without regard to case, as Windows names are; and a
run is stopped by killing its process tree (`taskkill /T`). The package's
session tests use a stand-in built from the test binary, so Rein's Windows CI
runs a whole Gemini CLI session. A real Windows run on a real key is a lab step
(see *Proof* below).

## Windows (`ark:rein#151`)

Gemini CLI is listed for Windows. It is the same program, installed with
`npm install -g @google/gemini-cli` (a `gemini.cmd` shim, found on PATH or in
`%APPDATA%\npm`), with the same private home, settings and environment; the
environment is filtered without regard to case, as Windows names are; and a
run is stopped by killing its process tree (`taskkill /T`). The package's
session tests use a stand-in built from the test binary, so Rein's Windows CI
runs a whole Gemini CLI session. A real Windows run on a real key is a lab step
(see *Proof* below).

## Company Google Cloud keys

- **A Google Cloud API key with the Gemini API enabled** is the same kind of
  key as a Google AI Studio one (AI Studio makes its keys in a Google Cloud
  project), sent to the same endpoint, so it works as `GEMINI_API_KEY`. Not yet
  run with a real company key.
- **Vertex AI.** A person whose Gemini CLI is set up for Vertex AI in their own
  settings runs on it, provided `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_LOCATION`
  and Google Cloud's own credentials reach the service (`inherit_env` on the
  queue, or their `.env`). `GOOGLE_API_KEY` in the daemon's environment is a
  metered name and never reaches a run; in their `.env` Gemini CLI reads it
  itself. Not run with a real company account.

## Checking it

Measured on the lab Mac, 2026-11-11, with Gemini CLI 0.68.0 and a key that is
not a key (`TestLiveTheKeyComesFromItsEnvFileNeverASignIn`): a person whose
settings choose a Google sign-in and whose `.env` holds the key, even with
`GOOGLE_GENAI_USE_GCA=true` in it too, runs on the key: Google refused it as
"API key not valid", and no sign-in was started. A person set to the Gemini
API key with no key anywhere (`TestLiveAMissingKeyIsNotSetUp`) gets the
not-set-up line from Gemini CLI's own refusal.

`go test ./internal/adapter/gemini/` runs against a stand-in program, on
macOS, Linux and Windows in CI; the tests run with an empty HOME so the
machine's own Gemini CLI setup is never read. `REIN_GEMINI_LIVE=1 go test
-tags integration ./internal/adapter/gemini/ -run Live` runs the real Gemini
CLI: it sends one short prompt to Google with a key that is not a key and
expects Google's own refusal, and checks the worktree is trusted. Add
`REIN_GEMINI_LIVE_KEY_FILE=<file holding a real paid key>` to send one small
task on that key and check the file and commit it makes — the lab proof for
Windows (`ark:rein#151`). An agent never signs in to Google.

## Model list

Rein reports none. `gemini --help` (checked 2026-11-10) has `-m, --model` and no
command that lists models; a list written into Rein would be a guess.
