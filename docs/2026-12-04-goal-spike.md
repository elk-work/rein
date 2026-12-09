# `/goal` under Rein's build argv (Elk V2 Sprint 1b, Task 7 Step 0)

Measured 2026-12-04 on Claude Code 2.1.336, through Rein's own claude
adapter (`Adapter.Start`, `Live`, `PermissionFull`), so the argv was exactly a
build's:

```
claude -p --output-format stream-json --input-format stream-json --verbose
  --permission-mode manual --permission-prompt-tool stdio
  --append-system-prompt … --session-id <uuid>
  --mcp-config <tmp>/mcp.json --strict-mcp-config
  --setting-sources project --settings <tmp>/settings.json   (Rein's hooks)
```

started under `env -i HOME PATH USER TERM=dumb`, in scratch git repositories,
with asks answered by the spike (allowed, except where noted). Each session's
first turn was an ordinary message; `/goal` went in as a later user message,
the way a build sets one.

(Since `ark:scout#5927`, 2026-12-08, builds pass `--setting-sources ""`
instead of `project`: no repository hook runs in a build. This spike was run
on `project`.)

## Verdict

**`/goal` works under this argv.** Rein's `--settings` hooks and
`--setting-sources project` do not get in its way, and the ask path is
unchanged: an ask during a goal holds the turn like any other.

No headless state is "paused": `goal_state` stays `working | met | stopped`.

## The lines

Every `/goal` command, with or without an argument, is a local command: a
fresh `system/init` line, one assistant line whose model is `<synthetic>`,
and, unless the goal starts a model turn, a `result` with `num_turns: 0` whose
`result` is the same text.

1. **`/goal <condition>`** (a model turn follows, in the same turn, with no
   `result` between):
   `{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"Goal set: <condition>"}]}}`
2. **A check** that is not yet met, between the model's attempts to stop:
   `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Stop hook feedback:\n[<condition>]: insufficient evidence in transcript: …"}]},"isSynthetic":true}`
   The condition between the brackets is exactly the text `/goal` was given.
   A met check writes no line.
3. **Met:** one `result` for the whole goal
   (`"subtype":"success","num_turns":6,"terminal_reason":"completed"` for
   0 → 3 in three commits). A bare `/goal` then replies
   `No goal set. Usage: \`/goal <condition>\`` and a `result`
   (`"num_turns":0,"result":"No goal set. Usage: …"`).
4. **Cap:** an `interrupt` mid-goal ends the turn as any interrupt does
   (`"subtype":"error_during_execution","terminal_reason":"aborted_tools"`),
   **and the goal stays set**. A bare `/goal` then replies
   `Goal active: <condition> (3 turns)\nLast check: <the last check's note>`.
   `/goal clear` replies `Goal cleared: <condition>`; a bare `/goal` after it,
   `No goal set. Usage: …`.
5. **A goal that needs the builder** (`npm install left-pad`, the ask denied):
   the model would not retry the denied install and ended its turn each time;
   the goal's check sent it back each time (16 checks in about 60 s, one more
   ask on the way, an `AskUserQuestion`). The CLI then ended the turn itself:
   `{"type":"system","subtype":"informational","content":"A hook blocked the turn from ending 9 consecutive times—overriding and ending turn. … Set CLAUDE_CODE_STOP_HOOK_BLOCK_CAP to raise this limit.","level":"warning"}`,
   then `result` `success` with an empty `result`. The goal was still set: a
   bare `/goal` replied `Goal active: … (16 turns)`.
6. **Refusal** (the repository's `.claude/settings.json` has
   `"disableAllHooks": true`): `/goal x` replies, as a local command,
   `/goal can't run while hooks are restricted (disableAllHooks or allowManagedHooksOnly is set in settings or by policy).`
   and its `result`; no model turn runs.

## What Rein builds on it

- `SetGoal` writes `/goal <goal>`. The `Goal set:` line is swallowed; any other
  first reply (the refusal) is relayed as the CLI's own sentence and the goal
  counts as unset.
- A `Stop hook feedback:\n[<goal>]: ` user line, for the goal Rein set, is one
  goal check.
- After a `result` while a goal is set, Rein writes a bare `/goal` and holds
  the turn's end until the reply: `No goal set.` is met, `Goal active:` is
  open. The probe's lines are never relayed.
- An interrupt does not clear a goal, so `ClearGoal` is the interrupt and then
  `/goal clear`. Rein clears an open goal at every turn end that is not met,
  so the builder's next message does not quietly pick it up again.
- The CLI's own stop-hook cap (9 blocks in a row) ends a goal the model has
  stopped working on; Rein's 25 checks and 2 hours bound the rest.

## Also seen

- The ask policy asked for `echo 1 > count.txt && git commit -qam "Increment
  count to 1"` as `network` on every step, so each step of a committing goal
  waits for the builder. Worth a look in `askpolicy.go` (not changed here).
