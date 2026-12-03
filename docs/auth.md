# Local Claude authentication

A local Claude queue uses your Claude login by default. You can instead pay
for its runs with your own Anthropic API key. This choice belongs to the queue
on your machine; Elk receives neither the key nor a subscription token.
API-key queues require Claude Code 2.1.277 or newer so resumed sessions report
cumulative cost consistently.

In `~/.rein/config.toml` (or `REIN_HOME/config.toml`), add these settings to the
existing Claude queue. The value in the secrets map is a keychain item name,
never the API key:

```toml
[[queues]]
name = "my-claude"
agent_kind = "claude"
auth = "api_key"

[queues.secrets]
ANTHROPIC_API_KEY = "my-claude-api/rein"
```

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
backend is not supported for API-key queues.

Rein reads the mapped item anew for every run, so rotating it affects the next
run. Missing, empty or unreadable keys stop the run before a worktree or agent
starts. Rein checks Claude's startup source and stops mismatches before tools
run. The run metadata records `auth`; `agent_usage.cost_usd` carries the cost
Claude reports, as increments across turns. Interrupted runs may end before
Claude supplies a final cost; this is reported usage, not a billing invoice.
Mapped values pass through Rein's redactors before logs or reports are written.

**What can read the key.** Claude Code takes the key from its environment, and
like every variable in the queue's secrets map it is in the environment of what
the agent runs: its shell commands, the repository's build and test scripts and
hooks, and stdio MCP servers. A command the agent is told to run, by a task or
by a hostile repository, can read it. Use a key you can revoke, give the queue
only the repositories you trust, and set a spending limit on the key in the
Anthropic Console. Redaction keeps the key out of what Rein writes and sends;
it cannot stop a program that already has it.

**Repository settings that are refused.** On an API-key queue, Rein refuses to
start a run whose repository `.claude/settings.json` (or loaded local
settings) has an `env` block setting a variable that could send the key or its
traffic away from Anthropic: any `ANTHROPIC_*` or `CLAUDE_CODE_*` name, any
`NODE_*` name, any `*_PROXY` or `*_CA_CERTS` name, `SSL_CERT_FILE` or
`SSL_CERT_DIR`. Your own `~/.claude/settings.json` is yours and is not
judged. The Elk app cannot add `ANTHROPIC_*` or `CLAUDE_CODE_*` variables to
an API-key queue either; only `config.toml` on this machine can.

To return to subscription login, set `auth = "login"` (or remove `auth`) and
remove the `ANTHROPIC_API_KEY` mapping. Existing queues with no auth setting keep
their behavior. The new `api_key` choice supports local Claude queues only;
Codex and Grok authentication and `--hosted` behavior are unchanged. Hosted
queues continue to use their existing API-key configuration.
