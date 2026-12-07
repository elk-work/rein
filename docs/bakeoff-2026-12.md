# Model bake-off, December 2026 (scaled down)

Run 2026-12-06 for Task 5 of `docs/superpowers/plans/2026-12-03-any-model-builds.md`
(`ark:rein#170`). It picks the plan and do model pairs Elk V2 recommends to
builders who pay by token through OpenRouter.

**This is a scaled fixture bake-off, not the plan's bake-off.** The plan asks
for 10 real closed scout tasks and more arms: Claude Code on a subscription as
the bar, Opus for both models, and direct OpenAI and Anthropic keys. This run
used 5 small tasks on one made-up Node repository, 4 OpenRouter pairs and no
bar arm, under a hard $5 budget. Read it as a sanity check and a cost
calibration, not as a quality ranking.

## Method

- **Fixture:** `tasklog`, a tiny Node project with no dependencies and
  `node:test` tests (`fixture/`). Each run got a fresh copy with its own git
  init and commit.
- **Tasks** (`tasks.json`):
  1. Fix a date-parsing bug. Two bugs: the month is off by one, and day and
     month are swapped. The suite starts red.
  2. Add `slugify` with its tests.
  3. Refactor `report.js` into `formatMoney` and `formatRow` without changing
     the output by a single character.
  4. Add input validation to `createUser`, with exact error messages.
  5. Add a `--status` CLI flag across two files (`cli.js` and
     `src/tasks.js`), with its error paths and a test.
- **Hidden check** (`checks/check.mjs`, kept outside the repository; the agent
  never saw it). A run passes only if all three of these hold:
  - the agent's own `node --test` passes;
  - the original pristine test files still pass against the agent's code;
  - the task-specific assertions pass. These are extra date cases, slugify
    edge cases, golden output captured from the original `report.js` plus a
    duplication check, exact validation messages, and the CLI's exit codes and
    stderr.

  The checks were validated beforehand: all five fail on the untouched
  fixture, and all five pass on a reference solution.
- **Harness:** OpenCode 2.4.5 over ACP, driven by the probe's `record.mjs`.
  Each run was plan mode with the task on the plan model, then build mode with
  "Go ahead with that plan." on the do model. That matches how Elk runs a
  build. The config set `require_parameters: true` and allowed edit and bash.
  It denied webfetch and directories outside the repository.
- **Measures:**
  - Dollars come from the final ACP `usage_update` cost.
  - Wall time covers the whole session.
  - Tokens are summed over both turns' prompt results. "Input" is uncached
    input, and "cached" is cached reads.
  - The logged total, $2.78, matches OpenRouter's own key usage delta for the
    whole session, $2.77.
- **Logs:** one run per pair and task. Each `runs/p<pair>-t<task>-*/` folder
  holds the full session JSONL with the key redacted.
- **Re-runs:** none were needed. Every run ended both turns with `end_turn`.

## Results

| Pair (plan / do) | Pass | Total $ | $ per build | Mean wall | Input tok | Output tok | Cached tok |
|---|---|---|---|---|---|---|---|
| Sonnet 5.5 / Haiku 5.5 | 5/5 | 0.513 | 0.103 | 24 s | 76 | 16,533 | 656,402 |
| Sonnet 5.5 / Ergo 1.0 | 5/5 | 0.676 | 0.135 | 70 s | 130,045 | 18,826 | 1,087,552 |
| Gemini 4 Neon / Haiku 5.5 | 5/5 | 0.763 | 0.153 | 56 s | 172,076 | 13,719 | 792,750 |
| Gemini 4 Neon / Ergo 1.0 | 5/5 | 0.825 | 0.165 | 61 s | 254,234 | 11,894 | 929,991 |

Per run (pass, $, wall):

| Task | Neon / Ergo | Sonnet / Haiku | Sonnet / Ergo | Neon / Haiku |
|---|---|---|---|---|
| 1 date bug | PASS 0.142, 42 s | PASS 0.095, 14 s | PASS 0.101, 22 s | PASS 0.258, 51 s |
| 2 slugify | PASS 0.156, 50 s | PASS 0.092, 20 s | PASS 0.110, 32 s | PASS 0.129, 48 s |
| 3 refactor | PASS 0.196, 73 s | PASS 0.106, 27 s | PASS 0.168, 74 s | PASS 0.161, 71 s |
| 4 validation | PASS 0.205, 90 s | PASS 0.105, 26 s | PASS 0.125, 34 s | PASS 0.137, 48 s |
| 5 CLI flag | PASS 0.126, 48 s | PASS 0.115, 32 s | PASS 0.172, 190 s | PASS 0.079, 61 s |

**Total spend: $2.78 of the $5.00 budget** (OpenRouter key delta $2.77).

## Ranking

All four pairs passed 5 of 5, so **the fixture did not separate the pairs on
quality.** The ranking below is by cost alone, at n=5:

1. Sonnet plans, Haiku builds: $0.10 per build, and the fastest.
2. Sonnet plans, Ergo builds: $0.14 per build.
3. Gemini Neon plans, Haiku builds: $0.15 per build.
4. Gemini Neon plans, Ergo builds: $0.17 per build.

No pair fell under half the best pass rate, so all four are in
`Recommended.json`.

## What the numbers say

- **The plan turn is most of the bill.** It cost 55% to 98% of each run. A
  Haiku build turn cost about $0.006, and an Ergo build turn cost $0.02 to
  $0.08. The plan model sets the price.
- **Ergo builds cost more than Haiku builds, and are slower.** Ergo re-reads
  more and runs more uncached input. Sonnet / Ergo task 5 took 190 s against
  24 s to 61 s for the other pairs.
- **No pair edited in plan mode.** No plan turn made an edit, and every build
  turn did the work. Three plan turns said outright that plan mode blocks
  edits. None of these was a refusal.

## What this does not show

- A quality difference. These tasks are small and fully specified. Real scout
  tasks, as the plan asks, are what would separate the pairs.
- The bar arm (Claude Code on a subscription), Opus for both models, and the
  direct-key arms. None of them were run.
- Variance. There was one run per cell.
