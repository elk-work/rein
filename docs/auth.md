# Paying with your own API key

A local Claude or Codex queue uses your plan login by default: your Claude
login for Claude Code, your ChatGPT login for Codex. You can instead pay for a
queue's runs with your own API key: an Anthropic key for Claude Code, an OpenAI
key for Codex. This choice belongs to the queue on your machine. The key stays
in this machine's keychain; Elk receives neither the key nor a subscription
token. Grok and Gemini queues have no such choice, and hosted mode keeps its
own API-key configuration (README, "Hosted mode").

Claude Code API-key queues require Claude Code 2.1.277 or newer so resumed
sessions report cumulative cost consistently.

In `~/.rein/config.toml` (or `REIN_HOME/config.toml`), add these settings to the
existing queue. The value in the secrets map is a keychain item name, never the
API key:

```toml
[[queues]]
name = "my-claude"
agent_kind = "claude"
auth = "api_key"

[queues.secrets]
ANTHROPIC_API_KEY = "my-claude-api/rein"
```

```toml
[[queues]]
name = "my-codex"
agent_kind = "codex"
auth = "api_key"

[queues.secrets]
OPENAI_API_KEY = "my-openai-api/rein"
```

Each kind takes exactly one key variable: `ANTHROPIC_API_KEY` for Claude Code,
`OPENAI_API_KEY` for Codex. Any other metered variable (`CODEX_API_KEY`,
`ANTHROPIC_AUTH_TOKEN`, the other vendor's key, the cloud-provider switches) is
refused at load.

Keep the queue's other settings. Adding a secrets map scopes its credentials:
map every other credential its tasks need too. It no longer inherits credentials
from the daemon or gets the machine's vault. Do not add the model key to
`inherit_env`, `capabilities`, MCP settings, repository settings or a shell command.

Store the key as the OS user running Rein. On macOS, this command prompts for
its value (do not append it to `-w`):

```sh
security add-generic-password -s my-claude-api -a rein -w
```

On Linux, use the OS Secret Service prompt:

```sh
secret-tool store --label=my-claude-api service my-claude-api username rein
```

On Windows, use Credential Manager to add a generic credential with target
`my-claude-api:rein`. Enter the API key in the password field. The file secret
backend is not supported for API-key queues. Use the same commands with
`my-openai-api` for a Codex key.

Rein reads the mapped item anew for every run, so rotating it affects the next
run. Missing, empty or unreadable keys stop the run before a worktree or agent
starts. Mapped values pass through Rein's redactors before logs or reports are
written.

**How Rein checks it.** Before the agent's first tool call, Rein asks the agent
which credential it is on and stops the run on any other answer. Claude Code's
start-up line must report `apiKeySource: "ANTHROPIC_API_KEY"`. Codex is logged
in with the key through its app server's own login call, into a private,
in-memory credential store for that run alone, and must then report an `apiKey`
account. A Codex key run never touches your `~/.codex/auth.json`, so your
ChatGPT login is left as it was. On a login queue the checks are the other way
round: Claude Code must report no API key, and Codex a `chatgpt` account.

**What Elk is told.** The run metadata records `auth`, and every usage report
says how the run was paid for: `metered` on a key queue, `subscription` on a
plan login. Claude Code reports its cost, which Rein sends as
`agent_usage.cost_usd`, in increments across turns; interrupted runs may end
before Claude supplies a final cost. Codex reports tokens, not dollars: Rein
sends its tokens and Elk prices them from its own rate card. Either way this is
reported usage, not a billing invoice.

**What can read the key.** Claude Code takes the key from its environment, and
like every variable in the queue's secrets map it is in the environment of what
the agent runs: its shell commands, the repository's build and test scripts and
hooks, and stdio MCP servers. A command the agent is told to run, by a task or
by a hostile repository, can read it. Codex is different: Rein gives it the key
over the login call only, never in its environment, so the commands Codex runs
do not inherit it. For either agent, use a key you can revoke, give the queue
only the repositories you trust, and set a spending limit on the key in the
Anthropic or OpenAI console. Redaction keeps the key out of what Rein writes
and sends; it cannot stop a program that already has it.

**Repository settings.** A Claude Code run loads no settings file at all
(`--setting-sources ""`), so a repository's `.claude/settings.json` cannot set
an `apiKeyHelper`, an `env` block or a hook for it; of that file Rein applies
only its `permissions` deny and ask lists, as committed at the base
commit, in builds and Do runs alike (`docs/adapter-claude.md`). Its allow list and its skills, agents and
commands do not apply either.
Repository hooks, Ark's run-recording hook included, do not run in builds or
Do runs. Rein refuses a Codex run, on any queue, whose repository
`.codex/config.toml` sets `openai_base_url`, `chatgpt_base_url`,
`model_provider` or `model_providers`, at the top level or in a profile. A
Codex config file Rein cannot parse is refused too, rather than passed
unchecked. Your own `~/.claude/settings.json` is not loaded in a run either. The Elk app cannot
add `ANTHROPIC_*` or `CLAUDE_CODE_*` variables to a Claude key queue, or
`OPENAI_*` or `CODEX_*` variables to a Codex key queue; only `config.toml` on
this machine can.

**Plan holds.** A key queue has no plan window. Rein does not read the plan's
headroom for it, and an API rate limit does not hold the queue or tell Elk the
plan is spent. Its state is kept apart from the same queue's login state, so
switching between the two carries no hold across.

To return to the plan login, set `auth = "login"` (or remove `auth`) and
remove the key mapping. Existing queues with no auth setting keep their
behavior.
