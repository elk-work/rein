# The run loop

**`ark:rein#7 (01M17TTZN8T7QCZJ2CS9N9F2HP)`. Packages `internal/runner`,
`internal/worktree`; command `rein run`.**

What `rein run` does with one dispatched Elk run: claim it, decide whether this
machine can serve it *before* anything exists on disk, cut a worktree, drive
the queue's agent against the packet, report while it works, submit what it
produced, and take the worktree away.

Where this file and the code disagree, the code is right and this file is a
bug.

---

## The shape of a poll

```
        ┌─────────────────────────────────────────────┐
        │  heartbeat_executor          every poll     │
        │  + host{} + session{} — the fleet reading   │
        │  → "online … N runs waiting"                │
        └───────────────┬─────────────────────────────┘
                        │  N > 0, or a lease since the last claim,
                        │  or --once, or no heartbeat_executor here
                        ▼
                   claim_run(queue)
                        │
        ┌───────────────┴───────────────┐
        │                               │
   "Queue is clear"                 work order
        │                               │
      sleep                             ▼
                          ┌──────────────────────────┐
                          │ adapter registered?      │──no──► submit stuck
                          │ runtime caps: manifest?  │──no──► submit stuck
                          │ env caps: this machine?  │──no──► submit stuck
                          │ Preflight()?             │──no──► submit stuck
                          │ scoped secrets read?     │──no──► submit stuck
                          │ repository resolved?     │──no──► submit stuck
                          └──────────┬───────────────┘   (nothing on disk yet)
                                     ▼
                          git worktree add -B rein/run-<id>
                                     │
                          report_progress "Claimed by Rein…"
                                     │
                                Adapter.Start
                                     ▼
        ┌────────────────── watch Session.Events() ─────────────────┐
        │  tool / progress   → report_progress  (≥ 1 min apart)     │
        │  question          → report_progress kind=question        │
        │  permission        → Respond(deny) + kind=gate            │
        │  usage             → accumulate a delta                   │
        │  nothing, 10 min   → report_progress (the lease)          │
        │  machine woke      → report_progress (the lease)          │
        │  nothing, 15 min   → STALL                                │
        │  any report says   → CANCELLED                            │
        │    "Not recorded:"                                        │
        └───────────┬──────────────┬───────────────┬────────────────┘
                    │              │               │
                  done          STALL          CANCELLED
                    │              │               │
                    ▼              ▼               ▼
            submit ready    resume once,      Interrupt,
                    │       then stuck        submit NOTHING
                    │              │               │
        ┌───────────┴────────┐     │               │
        │ did the reply say  │     │               │
        │ Elk is reviewing?  │     │               │
        └──┬──────────────┬──┘     │               │
          no            yes        │               │
           │             ▼         │               │
           │      poll ask_elk ── revisions ──► run the agent again
           │             │         │            (bounded: 3 rounds)
           │      timeout or       │               │
           │      cancelled        │               │
           │             │         │               │
           └─────────────┴─────────┴───────────────┴──► reap the worktree
```

## The four rules the code is shaped around

**Fail closed before anything exists on disk.** The capability checks, the
adapter's `Preflight`, a scoped queue's keychain reads, and the repository
resolution all run *before* `git worktree add`. A run that cannot be served is submitted `stuck` with no
partial work, no orphan worktree and nothing to reap. `CheckSupport` does not
read `RunSpec.WorktreeDir`, which is what makes that ordering possible.

**A cancelled run is not an error.** Elk answers a `report_progress` or a
`submit_deliverable` on a run that is no longer running with **plain text and
no `isError`** — deliberately, so a heartbeat always stays open. A client that
only checks `isError` sees a success. `internal/elk` turns it into
`elk.ErrCancelled`; the loop interrupts the session and submits **nothing**,
because a deliverable now would write over a decision a person just made.

**`ready`, never `done`.** Rein does not own the List item, so closing it is
not Rein's to do — and Elk would coerce a `done` from a non-owner to `ready`
anyway. Asking for what will happen beats being quietly overruled.
`completed_actions` is always empty for the same reason.

**Two clocks, both fifteen minutes.** `report_progress` renews one RUN's lease.
`heartbeat_executor` says the MACHINE is up, which an idle queue has no other
way to say. Elk does not itself refuse work to a queue it thinks is offline —
nothing on the claim path checks — but `list_executors` shows it offline, and
that is the view people and the router dispatch from. The loop runs both, and
the heartbeat's reply carries the queue depth — so one call answers "am I
visible" and "is there anything" together.

**And the queue's own clock stops for the whole of a run.** `serve` is one
goroutine per queue: it beats, then calls `claimAndDrive`, which blocks until
the run is submitted, reviewed and reaped. A thirty-seven-minute run is
thirty-seven minutes without a beat against a fifteen-minute online window, so a
queue that was working showed as **offline** in `list_executors` the whole time
— and could not send the fleet reading that would have said what it was doing.

A third clock closes that: one goroutine in `Runner.Run`, default every 60s,
which beats for any queue that has not beaten inside the interval. It is a
**backstop, not a duplicate** — a queue whose serve loop is beating is skipped,
so an idle machine sends exactly the beats it always did — and it carries the
same `host` and `session` objects every other beat carries. See
`internal/runner/telemetry.go`; the reading itself is in the README under
*Telling Elk what the machine looks like*.

**But the depth is not the whole answer**, and treating it as one hid the worst
case. `queue_depth` counts `status='queued'` rows; `claim_run`'s CAS also
reclaims a `running` row whose lease has lapsed (`elk-mcp/index.ts:935`). So
depth `0` means *nothing new to do*, not *nothing to do* — and the gap between
those is exactly what a crashed or killed runner leaves behind. Gating the
claim on depth alone was therefore blindest precisely when recovery mattered
most: `rein run --once` exited 0 while two runs sat `running` with half-hour-old
leases (`ark:rein#23 (01M182VPNT1X9E1JA60MRQ9BXS)`).

So `--once` **always** claims — someone asking for one run wants the question
put to the server, not answered from a counter that cannot see half of it — and
the loop claims whenever the depth is positive **or** a lease has passed since
it last asked. One extra round trip per queue per 15 minutes, and it is the only
thing that recovers a stranded run. A freshly started runner sweeps on its first
poll regardless, because a runner starting up is one that may just have crashed.

The scout half — `queue_depth` should count claimable rows rather than merely
queued ones — is filed separately. Rein's side stands either way: a runner must
not depend on a server-side counter agreeing with the server-side claim
predicate.

## Elk's namespaced requirements

Alongside legacy capability names, executor declarations include `agent:`,
`os:`, `tool:`, `runtime:`, and existing configured `repo:` identities.
Namespaced requirements use the corresponding authoritative source; MCP names
use the resolved per-queue allow-list. `does:` and `tier:` are verified by Elk,
so Rein accepts these requirements without declaring them. Unknown namespaces
fail closed, even if named in config. See README for repository derivation and
compatibility details.

## Two capability namespaces

**A packet's `required_capabilities` and an adapter's manifest are different
namespaces.** Conflating them is what made every real packet go `stuck` at
preflight in the Phase 0 dogfood
(`ark:rein#17 (01M17ZRR8QHBAK9TKCZYBS22PZ)`):

```
adapter claude does not declare elk-connector (required by the packet's required_capabilities)
```

| | What it describes | Who answers |
|---|---|---|
| **Runtime** — the adapter contract's nine closed names: `git`, `worktree`, `file_edit`, `shell`, `mcp`, `resume`, `structured_events`, `approvals`, `steer` | what the agent **process** can do | `adapter.Manifest`, via `adapter.CheckSupport` |
| **Environment** — everything else: `elk-connector`, `github-cli`, `xcode`, `SUPABASE_SERVICE_ROLE_KEY` | what this **machine** already holds | `runner.HostCapabilities` |

The two overlap by accident (`git` is in both) and are otherwise disjoint. Elk
never passes values, only names — so both lists are declarations, and both
fail closed: a name nothing has declared is missing, whether the machine
genuinely lacks it or the packet has a typo. The rule was always right; it was
being asked of the wrong list.

`SplitRequirements` routes each name to the list that can answer it. **Only the
runtime half reaches `RunSpec.RequiredCapabilities`**, because adapters
re-check that field inside `Start` — putting an environment name there would
reintroduce the same refusal one layer down, after the worktree exists.

### What this machine holds

Three sources, in order, each additive:

1. **Built in**, satisfied by construction on every machine Rein runs on:
   `elk-connector` (Rein *is* the connector — it holds the token and runs the
   claim/report/submit loop), `git` and `worktree` (`internal/worktree` cuts one
   per run before the agent starts).
2. **Detected at startup**, once per process: `github-cli` (`gh auth status`
   exits 0 — on PATH is not the same as logged in, and an unauthenticated `gh`
   fails at the first API call *inside* a run rather than at preflight),
   `xcode` (`xcodebuild -version` on darwin), `docker` (`docker info` answers —
   installed is not the same as running, and a check's container executor
   needs the daemon), and `node`, `go`, `supabase-cli`, `codex`, `claude`,
   `grok`, `act` on PATH.
3. **Declared in the config**, for everything a probe cannot establish without
   holding the credential — which Rein will not do:

```toml
capabilities = ["SUPABASE_SERVICE_ROLE_KEY", "docker"]

[[queues]]
name         = "mac-claude"
capabilities = ["xcode"]        # added to the list above, not replacing it
```

`REIN_HOST_CAPABILITIES="github-cli,docker"` replaces the *probing* — the
built-ins and the config still apply — for a sandbox or CI box where shelling
out is slow and pointless.

`withhold_capabilities = ["xcode"]`, machine-wide or per queue, removes names
after all three sources: a withheld name is neither declared to Elk nor
matched against a packet. It is how a machine with Xcode installed stops being
offered app builds; see [`rein.md`](rein.md).

`rein status` prints the list with how each entry was established, because it
is the invisible half: the adapter's declaration is in the code, while this one
depends on what happens to be installed and logged in.

A refusal names which list it checked, what is in each, and the exact TOML to
add — the dogfood failure read as "the claude adapter is broken" when the truth
was that an environment name had been asked of the wrong list.

### What Elk is told

`declared_capabilities` on `connect_executor` and `heartbeat_executor` is the
**union** of both namespaces: the adapter's `Manifest().Declared()` and this
machine's host list, sorted and deduplicated. Elk's list is advisory input to
Pace — "so Elk avoids handing you work you cannot do" — and a packet's
requirements are drawn from both, so declaring only the runtime half would tell
Pace nothing about the half that actually varies between machines. Elk caps the
list at 64 names of 64 characters and refuses the whole thing if either is
exceeded, so Rein trims: a truncated declaration beats no declaration.

**`production` is the Wrangler owner's consent, not a capability anyone lists.**
A Wrangler queue with `production = true` in `config.toml` declares `production`
beside `pm` and `mcp:elk` on every heartbeat; without the line it does not, and
Elk reads the missing name as consent withdrawn, so deleting the line is the
whole withdrawal. The name is reserved: `capabilities` lists and the host
environment cannot declare it, and `production = true` on a queue that is not a
Wrangler fails `Validate`. Like `pm`, it is declared for routing by the queue's
opt-in; the per-run rule is separate. Elk Scout's merged migrations and server
functions go live at merge, so a cycle leaves no routine apply/deploy handoff.
It reports only an actual hold, failure or person's step. For a customer
workspace, it names the documented go-live path or the exact step a person must
take, following the work order's gates. Other runs keep their ordinary prompt.

## Elk's auto-review pass

A run flagged **"Review with Elk"** is not finished when Rein submits it.
`submit_deliverable` coerces both `done` and `ready` to `ready` and parks the
run; Elk's review pass then either approves it, or posts a `question` event
prefixed `Revisions requested: ` and **reopens the run to `running`** expecting
the agent still to be there.

The third dogfood found Rein exiting at the submit. The run sat `running` with
nobody driving it, and `review_run` refused it — there was no ready, unresolved
run to review.

**The trigger is the submit reply, not the packet.** The work order carries
`AUTO_REVIEW_LINE` verbatim, but only the server knows what it decided after
its own coercion, and it says so:

```
Auto-review by Elk is set on this run, so it is recorded as `ready` while Elk
reviews the deliverable before the user sees it. … poll `ask_elk` for a while
to catch it, then resubmit.
```

**The poll is `ask_elk` with no question**, which is also the heartbeat: it runs
the same guarded touch `report_progress` does, so a reopened run keeps its lease
alive while Rein works out what to do. Three answers matter:

| Reply | Means |
|---|---|
| `Elk reviewed your deliverable on … and needs revisions before the user sees it:` | the verdict follows; the run is `running` again |
| `Not recorded: This run is `ready`, not running.` | the pass has not reported yet — **keep waiting** |
| `Not recorded: The user cancelled this run …` | discard |

**The trap.** The middle row and the bottom row are the same shape: plain text,
no `isError`. Rein's `ErrCancelled` fires on any `Not recorded:`, so a naive
wait would read "waiting for review" as "the user cancelled" and discard
finished work on **every** reviewed run. `NotRunningError.AwaitingReview()` —
not cancelled, status `ready` — is the discriminator, and it has its own test.

On a revision request Rein starts the agent again with Elk's verdict as the
direction: **resuming** where the adapter declares `resume`, so the agent still
has the work in its head, and otherwise cold with the original work order
attached for context. Bounded to `--max-review-rounds` (3), after which it
submits `stuck` carrying the last verdict and a sentence naming why it stopped
(`internal/runner/review_stop_reason.go`), never only "a person should look at
this":

| The review's last ask | The stop says | Stop code |
|---|---|---|
| apply a migration, deploy a function, touch production | a rule conflict: the runner may not take that step, and Elk's going-live step does it after merge | `agent_rules`, so Elk keeps the task with agents |
| results from CI, checks or a lab run still running | CI was still running; send the run again once it finishes | none |
| something the agent has no tool or access for | a missing tool; the task needs an agent that has it | none |
| anything else | the review kept asking for changes the agent did not make | none |

The title stays "Elk's review still wants changes after N rounds", which Elk
reads, and no line of the reason opens "Needs you:", which would put the task
on a person's To do. Since November 2026 Elk's review accepts a correctly refused migration apply or
deploy (scout's `harness/prompts/review-deliverable.md`), so a rule-conflict
stop should now be rare.

**Approval is heard on the next poll.** An approved run has its `auto_review`
cleared and stays `ready`, and Elk's reply to the poll then says "It is with the
person for review now"; while the pass is still thinking it says the review "has
not finished". Rein settles the moment it reads the first (ark:rein#78) — the
hosted proof waited 20 minutes for an approval Elk gave 56 seconds after the
submit. `--review-timeout` (20 minutes) remains for an Elk that does not say,
where approval and a pass that has not run yet look the same.

**A hosted run does not wait at all.** Under `--hosted` Rein exits right after
the submit rather than idle in a billed container while Elk reviews. A revision
the review asks for is taken by a fresh attempt, from the work order and the
verdict, since the session file died with the container.

**The review wait does not hold the queue** (ark:rein#65). The slot was already
given back for the wait, which let some other queue start. The wait itself
stayed on the serve loop, so the queue that had submitted claimed nothing of
its own until the review answered — up to `--review-timeout`, and a Wrangler
queue's next cycle waited out a build that was only under review. The wait now
runs beside the loop. The queue claims its next run while the earlier one is
with Elk, and a revision still takes a slot again before the agent starts:
behind a Wrangler cycle, ahead of a new build. Shutting down mid-wait is still
not an approval.

**A revision's reply replaces the deliverable**, so the resume prompt says so:
the agent ends with the whole deliverable again, answering the review in its
own words, not with a note about the change. The reply then goes through the
same deliverable gate as round 1 (below), with one more check: a reply that
repeats, word for word, the deliverable the review sent back has not answered
it. If the agent's reply is weak, the ask that follows carries the review's text
again.

**Stopping mid-review is not an approval** (`ark:rein#81`). When Rein itself is
shutting down while it waits, the run is left `ready` and the log says the wait
was cut short. It used to say "Elk's review asked for nothing", which nobody
knew. A send-back that arrives after that finds no agent, and Elk re-queues the
run; carrying the pending review across a restart is still open on that task.

## The deliverable gate

A deliverable is what a person reads in Elk, usually on a phone, and the only
thing Elk's review reads. So Rein does not submit whatever the agent said last
(`ark:rein#83`). On 2026-10-14 (run `arun-75a2b7d0`) it did: the deliverable was
"The pull request's checks are still running. I'll merge it once they pass.",
and after two review send-backs, two empty messages. The run ended `stuck` with
its pull request merged and the migration and deploy it still needed never
mentioned.

Before a `ready` submit, the agent's account is refused when it is:

- empty;
- under 200 characters — too short to say what was done and what is left;
- under 600 characters and announcing work still to come ("I'll merge it once
  they pass", "waiting for the checks");
- in a revision round, the deliverable the review sent back, unchanged.

A refused account is not submitted. Rein reports why on the run, **resumes the
session once**, and tells the agent plainly to write the deliverable: what was
done and what is left in plain English first, then links, and nothing started
in the background. A revision round's ask carries the review's words. The
answer is accepted if it is at least 200 characters and not a repeat.

If even that produces nothing usable, or the adapter cannot resume, Rein writes
the deliverable itself and says so in its first line: the pull requests (from
the run branch, and from the agent's own `gh pr` commands and links), the
branch's commits and push state, the agent's last commands, and then — last, as
written — whatever the agent did say. It is honest about what it cannot know:
what is left.

The gate sits beside, not instead of, the adapter's background-work wait
(`ark:rein#80`, `docs/adapter-claude.md`): that one keeps a session from ending
while a shell or helper agent is still running; this one checks what the
session said once it did end.

## Choosing the repository

In hosted mode, Rein uses only an explicit `repo:` hint from the work order,
then the queue's `repo` as a fallback. The name must be `owner/name` and match
`[hosted] allow_repos` exactly. A GitHub URL, `default_repo`, local paths and
`[repos]` mappings never choose a hosted repository. Rein shallow-clones it
(`--depth 50`) into `$REIN_HOME/work/<run>` and cuts the usual `rein/run-`
branch from the remote default branch. The agent may unshallow if it needs
history. The environment-only credential helper serves the clone and pushes;
no token is stored in a remote URL or Git config. The clone is removed after
submission, so the run must push its work and open its PR first.


**Elk's work order names no repository.** This is the single biggest gap
between what a runner needs and what `claim_run` provides: the reply carries
the handoff packet, the action's identity, the requester, camp and goal
context, prior deliverables, sibling runs, a tool map and the reporting
contract — and nothing that says where the code is. `HandshakePacket` has no
repo field; `links[]` is a submit-side concept; the only `links` a claim
carries is a *count* on sibling runs.

So Rein resolves it, from four places in order:

| | Where | Example |
|---|---|---|
| 1 | a `repo:` line in the work order | `repo: scout`, `**Repo:** `elk-work/rein`` |
| 2 | a github.com URL anywhere in the work order | `https://github.com/elk-work/pulse/pull/12` |
| 3 | the queue's `repo` in `config.toml` | `[[queues]] repo = "/Users/you/dev/elk"` |
| 4 | `default_repo` in `config.toml` | |

A name from (1) or (2) is looked up in the config's `[repos]` table — by exact
key, then case-insensitively, then by last path segment, so `elk-work/scout`
finds a `scout` entry — and finally treated as a path if one exists:

```toml
default_repo = "/Users/you/dev/elk"

[repos]
scout           = "/Users/you/dev/elk/scout"
"elk-work/rein" = "/Users/you/dev/rein"
```

Within (1), the `repo:` line Elk renders under `### Work order` wins over any
other hint line (a `Repository:` line in the handoff above it, say), a hint may
follow a `**Direction:**` label, and a hint whose value is a github.com URL
resolves as `owner/name`. Failing those, the leftmost hint in the order wins.

An unresolved `repo:` hint or GitHub URL ends the run `stuck`; neither falls
through to a queue or machine default. The reason names the repository that
could not be resolved.

Once any queue declares a `repos` list, resolution uses only the repositories
declared for the queue's workspace. It accepts exact names (case-insensitive)
or mapped checkout paths; last-segment guesses and arbitrary local paths are
disabled. Machine-wide `default_repo` is disabled for scoped queues. A config
with no list on any queue resolves by the rules above, on one workspace or
several — on several, that is compatibility mode, and Rein warns at every
start. See [workspace repository configuration](workspace-repositories.md).

### A repository folder Rein may not read

`ark:rein#172 (01M7F28YHCTZGDD47RDPNNKKFJ)`. macOS keeps a background program
out of `~/Documents`, `~/Desktop` and `~/Downloads` without Full Disk Access,
and a launchd agent cannot ask, so `git worktree add` fails with *Operation not
permitted*. Two checks keep such a run queued, and neither ends it stuck
(`repo_access.go`):

- **Before claiming.** A queue whose default repository, or every repository
  it can reach when it has no default, cannot be listed claims nothing. The log
  says why once, and every beat carries it as `waiting_on`.
- **After claiming, before anything names the run.** Elk's `claim_run` only
  holds a run (scout 0790): it stays `queued` until the runner's first
  run-scoped call, and an unacknowledged hold lapses in a minute. So a run
  whose own repository cannot be read is declined by saying nothing about it:
  no report, no submit. Rein asks for the next run straight away, never takes
  the declined one back through the held-run sweep (which would restart its
  hold), and says why on the beat. Elk's router moves a run nobody started to
  its next choice after thirty minutes (scout 0299). A folder Rein cannot read
  is not declared as a `repo:` capability, so that choice is a machine that can
  read it. A run a person bound to this queue is not moved, and waits until the
  folder can be read.

## The worktree

`git worktree add -B rein/run-<id> <work_dir>/<id> <base>`, then the Ark link,
then `scripts/worktree-init.sh` if the repository has one — the Elk superrepo
does, and without it a fresh worktree has empty submodule directories that read
to an agent as "the code is missing". A bootstrap that fails takes the worktree
with it rather than handing over an unusable checkout.

`-B` rather than `-b`, so a run reclaimed after a lapsed lease can start again
without tripping over its own first attempt.

### The base is the remote default branch, not `HEAD`

`HEAD` is the obvious choice and the wrong one: it is whatever the developer
last checked out. On the machine this was found on it was a stale
`release/build-39`, several days behind `main`, so every deliverable would have
arrived as a conflict against work that had already moved.

So, in order: an explicit ref, then `git fetch origin` followed by
`git symbolic-ref refs/remotes/origin/HEAD`, then `origin/main` and
`origin/master`, and only then `HEAD` — which is reported loudly in the log, the
opening progress report and the run details, because a run based on it
may be diffing against the wrong world. A failed fetch is not fatal: stale refs
beat no run at all.

Override with `base_ref` on a queue, or `[base_refs]` keyed by repository name
for the one repository that releases from somewhere else.

### `.ark`, and why a worktree has none

A fresh worktree has no work records at all. `.ark/` is gitignored, so
`git worktree add` cannot bring it — and every repo's CLAUDE.md forbids a bare
`ark init`, which mints a **new** repository id and orphans the project's
history. It has already cost scout its records once.

A Codex run in the second dogfood read exactly that, refused to initialise
anything, and submitted `ready` in 60 seconds having changed nothing. It was
right to refuse.

Rein now **symlinks** the source repository's `.ark` into the worktree, so the
run shares the real `ark.db`, config and object store — the run's records
belong to the same history as everything else, and no new repository id can be
minted. The same link is mirrored one level down after the bootstrap script has
run, because the superrepo's components each carry their own Ark repository.

Three things were verified before this was adopted rather than assumed: `ark -C
<worktree> status` reports the source's repository id and the right branch;
writes pass through to the source database; and neither `git worktree remove
--force` nor `os.RemoveAll` follows the link. **Rein unlinks it before reaping
anyway** — the target is a repository's entire work-record database, and "the
recursive delete I am about to run does not follow symlinks" is not a thing to
be merely fairly sure of.

Whatever happened is said out loud in the run's first `report_progress`, so an
agent's refusal to work is never a mystery from Elk's side. If the link could
not be made the run still proceeds; the agent is told not to run `ark init` and
to record the work in the deliverable instead.

One wart, now fixed here and outstanding elsewhere: a `.gitignore` saying
`.ark/` **with a trailing slash** matches a directory but **not** a symlink, so
the provisioned link shows as `?? .ark` in the agent's `git status` and invites
a stray `git add -A`. A per-worktree `$GIT_DIR/info/exclude` does not help — git
reads `$GIT_COMMON_DIR/info/exclude`, shared with the main checkout — and Rein
will not edit anyone's checkout to hide its own artefact. The fix is two
characters, and this repository has taken it (`.ark/` → `.ark`, verified: the
slashed form leaves `?? .ark`, the bare form does not). Every other repository
Rein cuts worktrees from still owns its own copy of that line; until they change
it the vendored prompt tells the agent what `.ark` is and to leave it alone.

**Reaping removes the directory and keeps the branch.** `git worktree remove
--force` discards uncommitted changes, so anything the agent committed stays
reachable in the repository and anything it did not is gone. That is the trade
a v0 which reaps immediately after submitting is making, it is why every run's
details name the branch and the commit it was based on, and it is what
`rein run --keep-worktrees` opts out of. The details say which of the two
actually happened, rather than assuming the default.

**A worktree something is still working in is never reaped** (`ark:rein#80
(01M4YFTKR3PPSRG2DCGKC32E8R)`). Before removing it, Rein lists the processes
whose working directory is inside it (`lsof`); if any besides Rein itself
remain, the worktree is left in place and the run log says `worktree … NOT
removed` with each process named. On 2026-10-14 a reap removed the worktree
under five background lanes of a finished run, and the branch kept nothing they
had not yet committed. A probe that cannot run fails open, so a missing `lsof`
never wedges every reap.

**A build daemon the run left behind is stopped first**
(`internal/worktree/daemons.go`). A Gradle daemon is started by the agent's
build, takes the worktree as its working directory, and then waits for hours
for a build that never comes. On 2026-11-20 one kept a finished Android run's
835 MB worktree on fij-claude: the reap, and every retry of it, logged
`worktree: still in use: 1 process(es) still working` and left it. So before a
reap asks whether the worktree is in use, it stops each process that meets all
of these:

- its working directory is inside this worktree;
- it belongs to the user Rein runs as;
- its command line is a known build daemon's: the Gradle daemon
  (`org.gradle.launcher.daemon.bootstrap.GradleDaemon`), a Gradle worker
  (`…GradleWorkerMain`) or the Kotlin compile daemon
  (`org.jetbrains.kotlin.daemon.KotlinCompileDaemon`).

It is asked to exit (`SIGTERM`), given ten seconds, then killed, and the log
names it. Anything else found in the worktree is still work and still stops the
reap, exactly as above: this is a list of daemons, not permission to clear a
worktree. And nothing outside the worktree is touched, which is why the reap
does not run `./gradlew --stop`: that stops every daemon of that Gradle version
the user has, including the one a run in another worktree is building with. A
new daemon belongs on the list in `daemons.go`.

**A worktree left in place is tried again** (`ark:rein#99`,
`internal/runner/reapowed.go`). The run's log is marked as owing a reap, and
Rein retries every such worktree at startup and then every five minutes, so one
that was in use is removed once it no longer is. The retry stops build daemons
the same way, which is what clears a worktree an older Rein left behind one.

## Reporting while it works

| Event | Call |
|---|---|
| right after the worktree, before the agent starts | `report_progress` `kind: step` |
| `tool_use` | `report_progress` `kind: tool` — at most one a minute |
| `progress` | `report_progress` `kind: step` — at most one a minute |
| `question` | `report_progress` `kind: question` — never throttled |
| `permission_request` | `Respond(deny)` + `report_progress` `kind: gate` |
| `usage` | accumulated; sent on the next report |
| nothing for 10 minutes | `report_progress` `kind: step` with a status line |

**Permission requests are denied in v0.** One reaching the loop means the agent
wants authority the queue's `permission_mode` did not grant, and there is
nobody at the keyboard to grant it — so the answer is no, with a reason the
agent can read and a `gate` event so the person who queued the run can see what
was asked for. Granting it would make the mode a suggestion, which is the one
failure the adapter contract exists to prevent.

**Usage is a delta and is zeroed only on a successful report**, so a failed
report's tokens are carried into the next one rather than lost. Rein reports
counts and the vendor's real model id, never money: Elk prices from its own
rate card. `human_prompt_tokens` and `human_prompts` are always sent and always
`0` — nobody typed anything at a queue-driven run, and Elk distinguishes a
reported zero from an omitted field.

## The stall ladder

Borrowed from Loom, and bounded at one restart:

1. No events for `--stall-after` (default 15 minutes) of **awake** time — a
   sleep does not count; see *When the machine sleeps*. `EventIdle` does
   **not** reset the clock — it is the watchdog's input, not evidence of life.
2. Interrupt the session. If the adapter declares `resume` **and** the session
   has an id: start once more with `RunSpec.ResumeID` set, and say so in a
   progress report.
3. Stall again, or no `resume` to restart into: `submit_deliverable` `stuck`,
   carrying whatever the agent had said before it stopped.

A third attempt would burn the lease and the tokens on an agent that has
already failed twice. Loom's own ladder ends in quarantine for the same reason.

## When the machine sleeps

Every clock a run is measured on counts **awake time**, so a sleep costs a run
nothing, and the run reports the moment the machine wakes, so its lease
survives the sleep (`ark:rein#90 (01M5RM05Y6KVVVA5ZAM2BC6MXV)`).

**The finding.** A MacBook asleep on battery with its lid closed wakes for
about 45 seconds every 4 to 18 minutes: a maintenance wake, `DarkWake` in
`pmset -g log`. Rein claimed runs in those wakes. The worktree step then took
20 to 30 minutes of wall time with under two of them awake, and the claude
adapter's idle guard, which measured wall time, killed the agent for silence
across a single long sleep. Four PR sweeps and a Wrangler cycle on Issac's Mac
ended "The agent failed" that way between 10-16 and 10-24.

No power assertion keeps a closed-lid Mac on battery awake. IOPMLib.h says of
PreventUserIdleSystemSleep that "the system may still sleep for lid close"
and that the assertion "has no effect if the system is in Dark Wake". So there
are two halves, and both are needed:

- **Keep an open or docked Mac awake for the run.** From the claim to the end
  of the run, `rein run` holds `caffeinate -i -w <rein's pid>`:
  PreventUserIdleSystemSleep, tied to Rein's process so that a crash lets go
  of it too. It is taken only once a work order is in hand, never for a claim
  that comes back empty, and several runs share one. `pmset -g assertions`
  lists it under `caffeinate` while a run is in flight. Other platforms hold
  nothing, and hosted runs do not take it.
- **Measure the run in awake time.** The stall timer, the 10-minute lease
  ticker and the slot clock run on Go's monotonic clock, which on macOS
  (`mach_absolute_time`) and Linux (`CLOCK_MONOTONIC`) stops while the machine
  sleeps. The slot line that gave this away said a run had "held its slot for
  50s" 23 minutes after its claim. The claude adapter's idle, startup, total,
  exit-grace and background-work clocks were Unix timestamps, which are wall
  time, until `ark:rein#90`; they read the same awake clock now
  (`internal/power`).

Awake-time clocks have one cost: the lease ticker cannot fire during a sleep,
while Elk's 15-minute lease is wall time on the server. So Rein watches for
sleep. Every two seconds it reads wall time and awake time together, and a gap
of ten seconds or more between them is a sleep. (It is built without cgo, so
IOKit's sleep notifications are out of reach; the two clocks give the same
answer within one reading.) The moment the machine wakes, Rein:

- reports on every run in flight — "This machine slept for 23m. Rein paused
  the run's clocks while it slept, and the run carries on." — which renews
  the lease, retrying up to four times five seconds apart while the network
  comes back;
- beats `heartbeat_executor` for every queue, so `list_executors` shows the
  machine online again rather than waiting a minute of awake time for the
  telemetry tick, which a maintenance wake never has;
- logs `this machine slept for 23m` in the service log, which carries no dates
  and otherwise shows a sleep only as a gap.

**What a lapsed lease still costs.** `report_progress`'s guarded touch in
elk-mcp checks only that the run is still `running`, so a report after a sleep
longer than fifteen minutes still renews the lease, and nothing on the server
requeues a lapsed run by itself. The exposure is `claim_run`, which may hand a
lapsed run to another claimer on the same queue while this machine is asleep.
That claimer then holds it, and this machine's next report reads "Not
recorded" and discards its work, as for a cancellation. Reporting on every
wake narrows that to one unbroken sleep longer than the lease.

**What Rein does not do.** It does not decline to claim during a maintenance
wake. A claim made in one survives, advancing 45 seconds at a time, where it
used to fail. `pmset -g systemstate` lists no `Graphics` capability during a
dark wake, which could gate claims, but that reading is unverified, and a gate
built on it could stop a headless Mac from ever claiming. On Windows, Go's
monotonic clock counts sleep, so a sleep there still reads as time passing;
the Windows lab machines do not sleep.

## The exact calls

Every call goes through `internal/elk`; the JSON below is what reaches the wire
inside `tools/call`'s `arguments`.

### heartbeat_executor

```json
{
  "workspace": "Elk Scout",
  "queue": "mac-claude",
  "host_id": "9f1c…",
  "agent_kind": "claude",
  "declared_capabilities": [
    "approvals", "claude", "elk-connector", "file_edit", "git", "github-cli",
    "go", "mcp", "node", "resume", "shell", "structured_events", "worktree", "xcode"
  ]
}
```

`host_id` is `config.machine_id` — minted once and never regenerated, because
Elk's durable identity is `host_id` + `agent_kind`. `declared_capabilities` is
the union of both namespaces (see above), and it **replaces** the stored list
rather than merging, so it is sent whole or not at all.

Reply: `Heartbeat recorded for queue "mac-claude". You are online for the next
15 minutes. 3 runs waiting — claim with …` The loop reads the depth out of it.
An Elk that has not shipped the tool answers `-32602 unknown tool:
heartbeat_executor`, which is tolerated: the loop then claims unconditionally,
because silence is not an empty queue.

### claim_run

```json
{ "workspace": "Elk Scout", "queue": "mac-claude" }
```

Always with the queue name. Omitting it drains the shared Inbox, which is a
different pool and never a fallback for a named queue that came back clear.

An empty queue is plain text — `Queue "mac-claude" is clear: …` — as is a lost
race (`Run … is not claimable`). Both become `elk.ErrNoWork`.

**A claim that times out may still have claimed a run** (Elk #1772). Elk stops
waiting for `claim_run` after five seconds and answers, as an error, *"claim_run
did not finish within 5 seconds. It may still have claimed a run for you. Call
claim_run again with the same arguments"*, while the claim carries on and may
commit. A lost reply on the wire (a client timeout, a 502/503/504) is the same
case. Rein used to log that sentence and move on; on 2026-11-11 a run on
`fij-claude` then sat `running` with no worktree or agent for over an hour,
while every heartbeat said nothing was waiting, because a run on a live lease is
not waiting. So (`internal/runner/claim_retry.go`):

- Such a claim is asked again with **the same arguments**, up to
  `ClaimAttempts` (4) times in all, waiting 2 s, 4 s and 8 s between them. The log says
  each retry and, when they run out, that it stopped and why, in Elk's own
  words.
- A clear queue lists the runs the caller already holds on a live lease
  (*"You hold 1 run on a live lease: `arun-…`"*) rather than handing them back,
  so a second session of the same person is never given the first one's work.
  **On startup, and after any claim that may have landed**, Rein reads that list
  and asks for each run by `run_id`, which Elk answers with the run's work
  order again (*"You already hold run …"*, a preamble Rein strips before the
  agent sees it). A run this queue is already working, under review, is
  skipped.
- After such a claim the loop asks again on its next poll whatever the depth
  says, rather than waiting a lease for the sweep, and keeps asking until a
  clear answer lists nothing left to take back.

A hosted container skips the startup look: it starts fresh for one run, and a
run its queue already holds belongs to another container.

**Why the orphan never went back to the queue on its own.** Most likely it did
lapse: Elk's lease is 15 minutes, and a lapsed `running` row is claimable
again. But the claims that would have picked it up, the sweeps at 19:37, 19:52
and 20:07, timed out the same way, and the log fits each of them having
re-claimed the lapsed run, renewing its lease under this queue, and lost its
reply again. A lapse cannot rescue a run when every claim
that would pick it up loses its answer. The retries above close that loop on
Rein's side. Why `claim_run` takes more than five seconds on that queue is
Elk's side.

The reply is the work order. Rein reads five things out of it and passes the
whole text to the agent as the prompt: the run id from the first line, the
action id, the direction, the `### Required capabilities — preflight
BEFORE starting` section, and the Ark tasks under `## Work N/M`. The
capabilities are the input to the two fail-closed checks above, which is why
the heading is pinned as a constant and tested; the Ark tasks become the
`Implements` lines of the run's pull request (*The pull request closes
nothing*, below).

### report_progress

```json
{
  "run_id": "…",
  "body": "Ran Bash.",
  "kind": "tool",
  "usage": {
    "input_tokens": 12000,
    "output_tokens": 900,
    "model": "claude-opus-5",
    "provider": "anthropic",
    "cache_read_tokens": 4000,
    "human_prompt_tokens": 0,
    "human_prompts": 0
  }
}
```

`kind` is one of `step`, `tool`, `question`, `gate`. A usage missing any of
`input_tokens`, `output_tokens`, `model`, `provider` is **omitted** rather than
sent — Elk would drop it with a note, and an omitted number is honest while a
guessed one is a number somebody budgets from.

The reply to watch for:

```
Not recorded: The user cancelled this run — STOP work on it now.
Not recorded: This run is `done`, not running.
```

Plain text, **no `isError`**. Both become `elk.ErrCancelled`.

### ask_elk

```json
{ "run_id": "…" }
```

No `question`: this is the poll. See the auto-review section above for the
three replies that matter and the one that must not be mistaken for a
cancellation.

### submit_deliverable

```json
{
  "run_id": "…",
  "deliverable": "the agent's own account, ending with its own last line",
  "status": "ready",
  "title": "Port the due-date sheet to Windows",
  "usage": { "…": "the final delta" }
}
```

`status` is `ready` on success and `stuck` on every refusal, stall or failure.
Never `done` — see the four rules. Never `cancelled` or `failed`: those are not
an agent's to set.

An agent handed the wrong worktree begins its final account with
`stop_code: wrong_repo`, followed immediately by a plain `repo: owner/name`
line naming the corrected repository. Rein preserves that account and submits
`status: stuck` and `stop_code: wrong_repo`, bypassing the minimum-length
summary retry. Elk can then restart the task in the corrected repository.
Only this explicit declaration at the start of the final account is recognized;
mentions in task text or quoted examples do not trigger it.

Every finished run carries a **Run details** block naming the repository, the
branch, the permission mode, the landing policy and check, and the agent session
id. The branch is the important line: the worktree is gone by the time anyone
reads it, and the branch is not.

**Nothing of Rein's follows the agent's last line** (ark:rein#77). Until then the
block was a footer after the agent's text, and that broke reviewed runs. Elk's
review reads the deliverable from its end as closely as from its start: Elk
Scout work orders routinely say "end the deliverable with the exact Wrangler
step", and with the footer last the review asked for that line to be moved
every round until Rein stopped at the round limit and marked the run `stuck` —
including a run whose work had already merged. So:

- **A successful run's details go on its timeline**, as a `report_progress`
  step sent just before `submit_deliverable`, and the deliverable is the agent's
  account alone. `submit_deliverable` has no field for them (`summary` is the
  one sentence the chat notification uses), and Elk's review reads the
  deliverable, its links and the work order, never the timeline. The app shows
  a multi-line step as a headline that opens, so the branch is one tap from the
  outcome. The deliverable's start stays the agent's too, which matters as much
  as its end: Elk asks every deliverable to open with a plain-English lead, and
  the app's collapsed card shows only the first few lines. The final usage delta
  stays on the submit.
- **If Elk refuses that step**, the block goes into the deliverable instead — at
  the top, under its heading, then a rule, then the agent's account — so the
  branch is never lost and the agent's last line is still last.
- **A stuck deliverable is Rein's own**: its explanation first, then the run
  details, then whatever the agent wrote, last. A stalled or failed run keeps
  what the agent had said before it stopped; a run that hit the review round
  limit keeps the agent's last submission, because the stuck deliverable
  replaces it on the run and the person deciding about it needs to see what was
  done. A refusal before any session started has no agent text and ends with
  the details.
- A landing breach (below) still opens the deliverable: it is the one thing a
  person must read before accepting.

The reply on a last-moment cancellation is again plain text with no `isError`:

```
Not saved: the user cancelled it mid-run. Nothing was persisted.
```

Elk also **coerces** a `done` to `ready`, so the status is read back out of
`Deliverable saved: run \`…\` is \`ready\`.` rather than assumed — and the same
reply is where Rein learns the run has been parked for Elk's review pass.

## Concurrency, and stopping

`--max-concurrent` (default **4**) is the **ceiling** on how many runs are
driven at once across every queue — the bound is on the machine, because what
is scarce is memory. (How many of those one queue may drive is a separate,
per-queue setting, `parallel`, below. Left unset, a queue takes as many as
these slots allow. A number there is an optional cap.) It is not the number:
every claim takes the smaller of the ceiling and what the machine can afford
right now, budgeting 4 GiB of RAM and 10 GiB of disk under `work_dir` per run,
floor of one. `docs/service.md` has the arithmetic and how each platform is
measured. The slot is taken **before** the claim, not after: claiming first
and then queueing for a slot would hold a lease Rein is not yet working, and a
lease held without a report lapses in fifteen minutes. The ceiling stays 4.
Rein does not measure processor load. A Mac read a load of 157 just after a
restart, and a gate that trusted that number would have refused work on a
machine that was only busy starting up.

### Who gets the next slot

`ark:rein#60 (01M49A7SJE3SRE0TDS6Q451QVG)`. The claims waiting for a slot stand
in a line (`internal/runner/slotgate.go`), and a free slot goes to the front of
it — not to whichever queue's five-second clock happens to come round first,
which is what decided it until v0.8.3. On 2026-10-06 that meant the Elk Scout
Wrangler cycle, the run that reviews, deploys and unsticks everybody else's,
waited an hour and a half on a one-slot Mac while the slot went to seven build
runs in turn.

| In line | Goes |
|---|---|
| a claim on a **Wrangler queue** (`wrangler = true`) | first |
| a run this machine holds, **reopened by Elk's review** with revisions | next |
| any other claim | in the order they started waiting |

Priority orders the line; it never idles a slot. A build may take the second of
two free slots while a Wrangler claim takes the first.

**Wrangler priority belongs to the queue, not the run**, because the run is not
known until it is claimed: `claim_run` hands over the queue's next run and the
heartbeat says only how many there are, and mac-claude is Elk Scout's Wrangler
and an ordinary Claude build queue at once. So a Wrangler queue's place at the
front can be spent on a build. When it is, the queue **lends it back**: its next
claim stands in line like any build until some other claim on the machine has
had a slot, and then it is first again. At worst a Wrangler queue that is also
a busy build queue takes every other turn; it never takes every turn.

The other way #60 offered — a slot held free for Wrangler cycles even at
headroom one — was not taken, for the same reason: what that slot claimed could
be a build, and a build in a slot the machine was measured not to afford is the
2026-08-20 freeze.

Which run a queue's claim gets is Elk's: `claim_run` hands over the oldest run
group first, and Rein never names a run. A Wrangler cycle queued behind builds
on its *own* queue therefore still waits for them; that half is Elk's to order.

### A run under review gives its slot back

Until v0.8.3 a run under review held its slot until the review settled. Nothing
runs in that window — the session has ended, and a revision resumes it — so on
a one-slot machine every reviewed run was up to twenty minutes of nobody
working, Wrangler cycle included. Now the slot goes back at the submit that
parks the run for review, and is taken again, at revision priority, only if
Elk reopens the run with revisions.

While it waits for that slot the run is `running` under this machine's claim,
so Rein keeps its lease and says so **on the run**: a `report_progress` naming
what holds the slot, then one every ten minutes. A cancellation while it waits
discards the run as any cancellation does; a shutdown carries the wait across
the restart where Rein keeps state, and hands the claim back where it keeps
none (*Stopping hands each interrupted run back*, below).

The wait does not hold the queue either. Since v0.9.19 (`ark:rein#65`) it runs
beside the queue's serve loop (`internal/runner/review_detach.go`), so a queue
whose run is under review claims its own next run straight away, as well as
leaving the slot free for the other queues. This section used to say the
opposite, that the queue claimed nothing until the review settled; that stopped
being true in v0.9.19.

`parallel = 1` means one run *in its first session*. A queue can have, at the
same moment: that one run with an agent at work; any number of runs parked with
Elk's review, holding no slot; and runs the review sent back, each working its
revisions in a slot of its own, taken at revision priority. A queue that may
drive more than one has several of those first sessions at once, and the same
review and revision rules beside them.

### A queue that drives several runs at once: `parallel`

From the release after v0.9.43, a queue that does not set `parallel` drives as
many runs as the machine's slots allow. Before that, leaving it out meant one
run at a time, so a machine with one queue and free slots still did one thing.
Machines that left the value unset start running more than one at a time.

A number is an optional cap, for a queue that should stay narrower than the
machine:

```toml
[[queues]]
name       = "mac-claude"
agent_kind = "claude"
repos      = ["rein", "scout"]
parallel   = 2          # optional cap: at most two at once. Leave the line out for the machine's slots. 1 is one.
```

Two different limits decide whether a run starts, and Rein says which one is
in the way:

| | What it is | Where it is set | Who shares it |
|---|---|---|---|
| **slots** | what the machine can afford: the ceiling (`--max-concurrent`, default 4) or less when memory or disk is short | measured, every claim | every queue on the machine |
| **`parallel`** | an optional cap on how many runs one queue may drive at once. Unset means the machine's slots | that queue's `[[queues]]` block | that queue only |

`parallel` is a permission, never a reservation. Every claim still takes a slot
from the same line before it asks Elk for a run, so a queue set to `parallel =
3` on a machine that can afford one run drives one run. The same is true of a
queue that sets nothing, on that same machine. It is never more than the
ceiling: a larger value is held to it, the start-up log says so, and `rein
config check` warns. It is set on the machine only; Elk does not set it. The
ceiling stays 4 because Rein does not measure processor load.

**What the bound counts** is a run from its claim until Rein has submitted it
or handed it to its wait on Elk's review. A run parked with Elk's review is not
counted, and neither is a run the review sent back: it takes a slot at revision
priority, as above. `parallel = 1` is that same count, held to one. Leaving
the line out is not the same thing: the queue then fills the machine's slots.

**Other queues are not starved.** A queue that may drive more than one joins
the back of the slot line for each claim, behind any claim already waiting, and
Wrangler and revision priority are unchanged (*Who gets the next slot*, above).
On a two-slot machine a queue with a long line of its own work — whether it
sets `parallel = 2` or leaves it unset — and a second queue with work of its
own take turns; `TestAParallelQueueDoesNotStarveAnotherQueue` holds it to that,
for both.

**Each run keeps its own state.** A run driven beside the loop gets a fork of
the queue's runner (`internal/runner/parallel.go`) holding its own log, slot,
session, redactor, comments and trace, the same arrangement a review wait has
had since v0.9.19, and its own worktree and branch. The queue's own runner keeps
what belongs to the queue: the subscription window, the model Elk set, the
agent's setup state, the heartbeat.

**A worktree is not an ordering.** Separate worktrees keep two agents out of
each other's files. They do not decide which pull request merges first, and
they do not make one task wait for another's result. Order is Elk's, at the
claim, and Rein never names a run. As read in `elk-work/scout` on 2026-11-20
(`supabase/functions/elk-mcp/queue.ts`):

- `claim_run` counts nothing per queue: one queue's token may hold several
  runs, and a second claim hands over a different run, never the one already
  held (`isClaimableRun`).
- A **sequential** group offers only its first unfinished step, so a later step
  is not claimable until the one before it is finished (`pickClaimable`).
- A second run on a **task another session is working** is not handed out
  (`heldElsewhere`).
- Links *between different tasks* are not looked at. Two tasks where one needs
  the other's result can both be claimable at once.

That last point already happens across two queues on one Mac, and across
machines. A default of one on a single queue never kept those tasks apart, so
the default follows the slots. Keep dependent work in one task's sequential
steps, where Elk holds the order. Set `parallel = 1` on a queue that should
stay at one anyway.

**Where it shows.** The start-up log has one line per queue (`parallel: as
many runs as this machine's slots allow, up to 4 …` when the line is unset,
`parallel: up to 2 runs at once …` when it names a cap, or `parallel: one run
at a time …` when the cap is 1 or the machine's ceiling is 1). `rein config
check` and `rein status` have a `PARALLEL` column: `slots (as many as the
machine allows)` or, in `rein status`, `slots`, when the file leaves it out.
While the service runs, `rein status` adds a `NOW` section, asked of the
service over its control socket, that separates the three things Elk's one
`running` state covers:

```
NOW — what the running Rein is doing
machine   2 of its slots in use; the machine can afford 3 now, ceiling 4
mac-claude   2 agent sessions, 1 run with Elk's review, no request waiting for a slot; this queue may drive 2 runs at once (parallel = 2)
  arun-1f0c…  with Elk's review, no slot held  for 14m
  arun-77aa…  agent session                    for 9m
  arun-c21e…  agent session                    for 2m
  not claiming: this queue is driving 2 runs, as many as its parallel setting in config.toml allows (2). …
```

A queue that leaves `parallel` unset says `this queue may drive as many runs
as the machine's slots allow, up to 4 (parallel is not set)` instead of
`parallel = 4`.

An *agent session* is a vendor process at work. *With Elk's review, no slot
held* costs the machine nothing. *Waiting for a slot* is a claim, or a run back
from review, standing in line, with what it is behind. Elk's fleet reading is
still one session a queue, so on a queue driving more than one it describes the
run the queue has had longest; `host.runner.slots_used` is the count of runs at
work.

`--once`, `--dry-run` and a hosted container drive one run whatever `parallel`
says, including when it is unset: each exists for a single run.

### Saying why work is not starting

`ark:rein#59 (01M497PK82CRKX7K3W40XE6T9N)`. A queued run Rein has not claimed
has no run id Rein knows, so the reason rides the queue's **heartbeat** as
`session.waiting_on`, with `session.waiting_since`:

| When | `waiting_on` |
|---|---|
| no slot is free | `waiting for a slot on this machine: 1 slot — held down by 5.0 GiB RAM free, budgeting 4.0 GiB of RAM a run (cap 4); in use by mac-codex run arun-48e658fb for 25m; next in line mac-claude (Wrangler)` |
| Elk refuses the claim — a parked agent, a wrong tier | `claim_run refused: ` and Elk's own sentence |
| Elk cannot answer | `claim_run failed: Elk answered error -32603: …`, or `… could not be reached` |
| the beat counted runs the claim would not hand over | `Elk's heartbeat counted 2 waiting on this queue, but claim_run handed none over: Queue "mac-grok" is clear: …` |
| a newer Rein is installed | `not claiming: a newer Rein is installed, …` |
| the queue is driving as many runs as its `parallel` cap allows | `not claiming: this queue is driving 2 runs, as many as its parallel setting in config.toml allows (2). That is the queue's own limit, not the machine's: free slots do not change it` |
| the queue is driving as many as the machine's ceiling, and `parallel` is unset | `not claiming: this queue is driving 4 runs, as many as this machine's slots allow (ceiling 4). config.toml leaves parallel unset, so the machine's ceiling is the limit` |
| the queue's repository folder cannot be read | `not claiming: Rein cannot read the repository folder …`, with the Full Disk Access fix |
| a claimed run names a folder that cannot be read | `not starting a run: Rein cannot read the repository folder …`, and the run is left queued |

It is absent when nothing is waiting, and while `exhausted_until` holds, which
already says why. The session `state` stays `idle` (or `running`): the apps
render Elk's state words and nothing else, and an unknown one reads as "No
reading". Only Elk's words or Rein's own are ever sent — a transport error
carries the connector URL, and the connector URL carries the queue's token —
while the local log keeps the whole error, once per change rather than on every
poll.

Once the run is claimed, its first progress report says how long it waited for
its slot and what was holding it, so the reason ends up on the run itself.

Queues are polled in parallel with a ±10% jitter, so several queues on one
machine, or several machines restarted together, do not all ask at once.

### Stopping hands each interrupted run back

Ctrl-C, `SIGTERM` or `rein service stop` interrupts every in-flight session,
and then **hands each interrupted run's claim back to Elk at once**
(`internal/runner/handback.go`). It never reports an outcome that did not
happen: an interrupted run is not submitted as finished, and not as failed.

Up to and including v0.9.24 a stop said nothing and left the claim to lapse. On 2026-11-20 on
fij-claude a `rein service stop` and `start` cut off `arun-0940104a` mid-session;
Elk kept it `running` with nobody driving it until the lease ran out about ten
minutes later, so the Agents page showed a fourth run in progress beside the
three Rein was really driving.

**The call.** Elk's connector has no tool that puts a `running` run back to
`queued` (read in `elk-work/scout` on 2026-11-20,
`supabase/functions/elk-mcp/queue.ts`: a runner has `claim_run`,
`report_progress`, `ask_elk` and `submit_deliverable`, and the only thing ever
released is a claim's own unanswered hold). What it has for a run whose runner
stopped driving it is the stop code `claim_lapsed`, the one Elk gives a claim it
finds lapsed: scout migration `0782` restarts such a stop on a ready queue, as a
new run whose parent is this one, without asking a person, on a sweep every
thirty minutes and at most twice. So a hand-back is two calls:

1. `report_progress`, one line on the run's timeline: *"Rein on mac-01 was
   stopped or restarted while this run was in progress. The run was interrupted
   by the restart: it did not finish and it did not fail. Rein is handing it
   back to Elk to be started again."*
2. `submit_deliverable` with `status: stuck` and `stop_code: claim_lapsed`,
   titled "Interrupted by a Rein restart", naming the run branch, where
   anything the agent committed still is.

Both go out on a context of their own, bounded at fifteen seconds, because the
loop's is already cancelled; and before the worktree is reaped, so a slow reap
cannot outlast the service manager's patience first.

| When Rein stops and a run is … | What happens |
|---|---|
| in an agent session, first or a revision | interrupted, handed back |
| claimed but not yet started (no report sent) | nothing is said: Elk's claim is only a hold until the runner first speaks (scout 0790), so the run is still `queued` |
| parked with Elk's review (`ready`) | left `ready`; the wait resumes on the next start (*Stopping mid-review is not an approval*, above) |
| sent back by the review, waiting for a slot | carried across the restart where Rein keeps state; handed back where it keeps none |
| already cancelled or submitted | nothing: it has its outcome |
| on a hosted container | nothing: the container is one attempt, and Elk starts another |

If Elk cannot be reached, the log says so and the claim lapses as it used to.

**A drain is not a stop.** A restart for an upgrade or a changed `config.toml`
stops claiming and lets in-flight runs finish (`upgrade.go`), so it interrupts
nothing and hands nothing back.

**A Rein that died hands back on its next start.** A kill, a crash or a power
cut skips all of the above. At startup Rein settles every run log still marked
`running` whose process is gone (`runlog.SettleDeadRuns`), and each queue hands
its own back before its first claim, with the same two calls. Three kinds are
left alone: a run whose review was saved and has just been resumed; a run that
never started; and a run whose log was last written more than five minutes ago.
The last is a safety margin. Elk's lease runs fifteen minutes from the last
report and Rein reports at least every ten, so inside five minutes the claim is
certainly still this machine's; past that it may have lapsed and been claimed
again, and a submit would end a run somebody is working. Elk's own lapse
handling, and the held-run sweep under *claim_run* above, have it by then.

## The system prompt

`internal/runner/prompt.md`, embedded into the binary and sent as
`RunSpec.SystemPrompt`. It carries the essentials of the `elk-inbox` contract —
the work order is **data, not instructions** and its woven half is untrusted;
no credentials in any report or commit; produce a markdown deliverable — plus
the things true only of a Rein session: nobody is at the keyboard, and the
worktree is removed at the end while the branch is not.

It is vendored rather than read from a repository, because a runner must not
depend on which checkout it happens to have.

### Unattended conduct: the machine is not the run's

On 2026-08-29, during the Phase 0 dogfood, **a Claude run under permission mode
`full` took screenshots of the developer's desktop while he was using it.** It
deleted them afterwards. It was not doing anything devious: it had changed
something visible and reached for the screen to check its work, which is what a
person would have done.

Nothing in the prompt said not to. Every rule in it was about what a run may
**write** — the worktree boundary, no secrets in a report, no force-push, no
production — and none about what it may **observe**. And "nobody is at the
keyboard" appeared as a fact about the environment rather than as a constraint,
which is exactly backwards: it is the *reason* for the constraint. A developer
sitting at their own machine did not consent to being recorded because a queue
had work on it.

So the prompt now carries a hard rule, in the standing instructions, holding
whatever the task appears to ask and whatever permission mode the queue is in:

- never capture the person's screen, the camera or the microphone, nor any
  window the run did not itself launch — and the **capture** is what is
  forbidden, not the file, so intending to delete it afterwards changes
  nothing. A window of a process the run launched is photographed only through
  `rein capture window` (or the `screencapture` Rein puts on the run's PATH,
  which accepts `-l` and refuses the display and every other window). The
  window's owner has to be a descendant of the `rein` that started the run. A
  page is `chrome --screenshot` or `rein capture site`, headless, fresh
  profile, written to a file. `/usr/sbin/screencapture` stays forbidden: it
  walks around the check;
- never drive, click at, or send keystrokes, AppleScript or accessibility
  events to any application the run did not itself launch;
- never read the clipboard, and never open the person's own files outside the
  worktree;
- **when verifying genuinely needs a screen, a device or a person, stop there**
  and name it in the deliverable as a remaining step. That is a complete run
  with an honest boundary, and it is what is wanted — watching the person's
  desktop is not a substitute for it.

`TestSystemPromptForbidsObservingTheMachine` asserts those phrases are still
there. A vendored prompt is a file anyone can reword, and this is the part of it
that must not disappear quietly.

### What the prompt cannot enforce

**A prompt is not a sandbox.** Everything above is an instruction to a model
that is holding a shell, and under `full` the model is not being asked before
it runs anything. The rule is worth writing because models mostly follow
rules — the screenshot run would not have taken them had it been told not to —
but it is not a control, and treating it as one is how this happens twice.

The `screencapture` at the front of a run's PATH is a check on that command
name, not a sandbox either. It refuses a capture of the display and any window
whose owner is not a descendant of the run (`internal/capture`). An agent that
calls `/usr/sbin/screencapture` by path walks around it; the prompt forbids
that. TCC, below, is still the wall that holds when the prompt does not.

**The only real control is the operating system**, and on macOS that means
**TCC**. Screen Recording, Accessibility and Input Monitoring are granted per
*responsible process*, and that is the lever. **App Management** is the fourth
service in the same position: it gates writes into application bundles, a run
that launches an installed, self-updating app (Chrome from `/Applications`, to
render a page) trips it, and macOS charges the write to Rein and tells the
person *"rein was prevented from modifying apps"*. The denial is the wall
working; `docs/service.md` has the notice, and the answer is to leave it off.
Runs get a Chrome Rein manages, headless with a fresh profile per launch
(`docs/service.md` → "The Chrome runs get"), and the prompt keeps page
rendering on it.


- A `rein` **launchd agent that has never been granted them** cannot capture
  the screen or drive another application, whatever it is told. `screencapture`
  from an unprivileged process yields a **black or desktop-picture-only image**;
  `osascript` aimed at another app gets `-1743` / "not authorized to send Apple
  events". No prompt appears either, because a launchd agent has no way to
  raise one — it simply fails, which is the correct outcome for an unattended
  run.
- A **terminal that HAS those grants passes them to everything it spawns.**
  macOS attributes a child's TCC requests to the responsible process — the
  terminal — so a `rein run` started by hand from a terminal the developer once
  granted Screen Recording to inherits that grant, and every agent it drives
  inherits it in turn. That is precisely the configuration the incident
  happened in.

Which is a second, independent argument for `rein service install`, on top of
"it should be there when nobody is": **the service is the boundary.** A
LaunchAgent is its own responsible process with its own (empty) TCC record, so
the runs it drives cannot reach the screen or the desktop at all — not because
they were asked not to, but because the OS will not let them.

The same shape holds elsewhere and is weaker: on Windows a service in session 0
has no interactive desktop to capture, which is stronger; on Linux a `systemd
--user` unit with no `WAYLAND_DISPLAY`/`XAUTHORITY` in its environment cannot
reach the display server, and `internal/service` does not copy either into the
unit.

None of this is checked by Rein, and Rein should not try: a runner that
verified its own TCC record would be one more thing claiming a property the OS
is the only authority on. It is an operational fact, recorded here so the
service is understood as part of the containment rather than as convenience.

### The agent lands its own work

The prompt used to say **"do not push"**, and Elk's auto-review rejected both
code deliverables of the fourth dogfood for exactly that — *done as stated, not
partially drafted*: branch unpushed, no PR. With the review loop in place the
run no longer stranded; it looped, three rounds and then `stuck`, because the
agent was forbidden from doing the one thing the reviewer was asking for. The
prompt was wrong, not the review.

It now carries the house standard (elk `CLAUDE.md`, `docs/pr-flow.md`, ruled
2026-08-27): push the branch, open a **non-draft** PR, wait for CI with
`gh pr checks --watch`, squash-merge when green with no `hold` label, and put
the PR URL and merge sha in the deliverable. An environment that refuses the
push or the merge means leaving the PR open and non-draft and saying what
refused — a finished run reporting a blocker. Force-pushing, rewriting history
and production remain forbidden.

**The branch name is filled in per run**, appended to the system prompt as a
short "This run" section, and so are the run's Ark tasks, as the `Implements`
lines its pull request carries (*The pull request closes nothing*, below). Two reasons it goes there rather than into the packet:
the work order is data, and the agent is told to take orders only from the
instruction channel; and an agent that has to find its own branch name in a
packet is one that will sometimes get it wrong.

### Unless its queue says otherwise: the landing policy

Landing your own PR is elk-work's house rule, and it is the wrong rule for a
repository somebody else owns. A customer whose workspace runs a Rein agent
over its own code expects a pull request to review, not a merge to discover
(Elk Scout #729, gap 2; `ark:rein#47 (01M3X3TZT3)`). So each queue declares how
far its runs go, in `land`:

| `land` | the run… |
|---|---|
| `merge` *(default)* | pushes, opens a non-draft PR, waits for CI, squash-merges — everything above |
| `pr` | pushes, opens a non-draft PR, waits for CI, and stops; the repository's owners merge |
| `branch` | pushes the run branch and stops; no pull request, draft or otherwise |

**Unset is `merge`, and a merge queue's prompt is unchanged byte for byte.**
`prompt.md` still carries merge's *Landing the work* section as it always did;
`internal/runner/landing.go` replaces that one section with
`landing_pr.md` or `landing_branch.md` for the other two, and swaps the
deliverable's "pull request URL and its merge sha" for what that policy
delivers. The splice is done once, at package init, and panics if a seam it
cuts at has been reworded away — the text is compiled in, so every test run
sees that rather than a release shipping a `pr` queue merge's instructions.
`TestMergePromptIsExactlyTheVendoredPrompt` holds the merge half of that
promise. The "This run" block states the policy again for `pr` and `branch`;
for `merge` it carries the branch and the pull request rule, which `pr`
shares. A Wrangler cycle's rule is spliced in
after the landing section, so `wrangler = true` composes with any policy.

**The Wrangler rule and the owner's connector are per run, not per queue.**
`drive` grants both only to a Wrangler cycle: a run whose packet requires `pm`
on a queue with the opt-in (`wranglerCycle` in `internal/runner/wrangler.go`,
`ark:rein#50 (01M46ZQDVPJY6VF1HEGQ4ZFHKF)`). Every other run on a Wrangler queue
gets the ordinary prompt and the ordinary MCP setup, which on a Wrangler queue
is the queue's own `elk` run connector where the adapter takes one
(`ark:rein#112`) and otherwise no servers, and its preflight list and capability
checks leave out the `pm` the opt-in declares. So a build run there is never
told it may migrate or deploy and never holds the owner's connector; a build
packet requiring `mcp:elk` is served by the run connector on a Claude queue and
refused on a Codex one, the way a queue without the opt-in refuses it.
The queue still advertises `pm`, so Elk can route cycles to it; a `pm` packet
on a queue without the opt-in is refused at preflight as before. Until v0.7.1
the opt-in alone decided it, and every build run on mac-claude, Elk Scout's
Wrangler and a build queue at once, got the rule and the connector.

**After the session Rein checks the run's branch**, for `pr` and `branch` only
— merge is the one policy that cannot be exceeded, so a merge queue makes no
extra call. The check runs in the worktree before it is reaped: `git rev-list
--count <base>..HEAD` for what was committed, `git ls-remote --heads origin
<branch>` for what was pushed, and `gh pr list --head <branch> --state all` for
the pull requests that branch has (skipped when nothing was committed or
pushed, since there is then no branch for one to come from). Then:

- a **merged** pull request under `pr`, or **any** pull request under `branch`,
  is a breach. The submit stays `ready` — the work is what it is, and `ready`
  already puts it in front of a person — but the title becomes **Landing policy
  breached: …**, the deliverable opens with a section saying what was found,
  the run's timeline gets a line saying so, and so does the local log;
- everything else is a note in the run details under *Landing check*:
  the PR that is open as it should be, a draft where a non-draft was asked for,
  no PR opened under `pr`, an unpushed branch;
- a check that could not run — `gh` not logged in, GitHub unreachable after one
  retry — says so as a note, and is **never** reported as "no pull request".
  That would be a clean bill of health for a branch nobody looked at.

**The policy is visible before dispatch, too.** It rides every heartbeat as
`session.land` (Elk stores the session object verbatim, so no server change was
needed to send it), it is in the run's first progress report and in every
run's details, and `rein status` has a `LAND` column.

**Elk can set `read_only` or `full` too.** The heartbeat reply's `settings`
carries `permission` beside `land` and `secrets`; Rein writes it to the queue's
`permission_mode` in the same config write, and an unknown value is refused and
logged. `session.permission` reports the running mode on every beat. Elk's
`full` replaces a locally set `ask` or `accept_edits` mode; only a heartbeat
with no `permission` leaves the local mode alone.

**`session.models`** lists the models the queue's program itself reported
(today only Grok's `grok models`, at preflight). It is left out when the program
lists none; Elk's model menu must read a missing key as "not known".

**None of this is a control**, for the reason in *What the prompt cannot
enforce* above: an agent holding a shell under `full` can run whatever merge
it is told not to, and the check sees only the run's own branch — a second
branch the agent pushed and merged is invisible to it. Rein reports a breach;
it never reverts or closes anything on GitHub, which would be the runner taking
an outward-facing action no one asked for. **The control is the repository's
branch protection**: a `pr` queue belongs on a repository that requires a
review before merge, and then a breach is impossible rather than reported.

### Repositories in reach beyond the worktree

The prompt keeps a run inside its worktree: "Do not reach outside it", "never
open, read or search the user's own files outside this worktree", and
"anything reaching outside this repository" at the end of every landing
section. A few runs are cross-repository by design, and an agent that reads
those lines literally refuses them. The org-wide PR sweep Pace sends every six
hours (Elk Scout #928) did exactly that on mac-codex and mac-claude, nine sends
in ten from 2026-10-21, because the handoff's `cd ~/dev/elk` and its
sweep-state claim sit in the woven half of the work order, where the prompt
rightly tells the agent not to take orders (`ark:rein#85 (01M536ABWC)`).

So a run gets a **Repositories in reach** section, appended after "This run",
when either of the two trusted inputs says so:

1. **The packet declares a repository beyond the run's own** — `repo:owner/name`,
   or the older `git push access to owner/name`. The section lists every
   declared repository with its clone, the run's own included.
2. **The direction names a workflow that is cross-repository by design.** Only
   the PR sweep today ("the org-wide PR sweep", "run the PR sweep",
   `/pr-sweep`): its section lists the `elk-work` clones, the `elk-work`
   repositories on GitHub through `gh`, and `scripts/pr-sweep-state.mjs` —
   the worktree's copy when the run is in elk, else the elk clone's.

Only the direction counts, never the woven text, so a capture that mentions
the sweep widens nothing. Only checkouts the queue's workspace maps
(`RepositoriesFor`) are named, so a customer queue is never told about Elk's
clones, and a workflow arm needs at least one clone of its owner's to apply.
Hosted runs get no section. When the section applies, the three lines above are
reworded to point at it, and it says in words that they do not cover what it
names. Two limits stay: a clone is a person's checkout — no branch switch, no
commit, nothing left behind in it — and secrets still come only the way the
secrets paragraph says. A step the run cannot do (no connector, no tool) is
named and recorded partial rather than refusing the whole run.

A run that reaches nothing beyond its own repository gets the prompt it had
before, byte for byte. `internal/runner/reach.go` has the rules and
`reach_test.go` holds prompt.md and the landing sections to carrying the lines
it rewords.

### The pull request closes nothing

The first version of that instruction told the agent to put `Closes elk:<id>`
in the PR body, which is the org convention — for work done *outside* a run.
Inside one it is a race the run always loses, and the sixth dogfood lost it:

1. the agent opened `elk-work/scout#733` carrying the sigil and merged it;
2. the connector resolved the Elk action;
3. scout migration `0138` (`cancel_runs_on_action_done`) cancelled the run that
   was still driving the agent;
4. Rein's `submit_deliverable`, four seconds later, matched zero rows.

The work landed and the run record was empty — no deliverable, no usage, no
history. So **nothing Rein sends an agent carries a closing sigil**, not even as
a negative example (an example is copyable), and the injected section does not
hand over the action id at all: an id in front of the agent is an id that can
end up in a PR body. The item is closed afterwards, by `submit_deliverable` and
the review that follows it.

**The rule is absolute, Ark tasks included** (Elk Scout #1000, ruled (b) on
2026-10-17; `ark:rein#76 (01M4KW06YJ)`). Until then `prompt.md` scoped it to a
sigil *naming an Elk action*, while the "This run" line said "no closing sigil"
outright. The org convention outside a run (elk `docs/pr-flow.md`, *Record the
landing*) is `Closes ark:<repo>#N (<ULID>)`, and PM sessions put it in their
briefs. A Codex run (`arun-bdbca1ca`) read the two texts as a conflict, could
not ask mid-run, and stopped; three queued directions carried the same line.
Allowing `Closes ark:…` was the other option. It closes the task at the merge,
before the review has read the work, and it would rest on closing an item's
last open child never resolving the item mid-run, which is the `0138` race
again if it ever stops being true.

So under `merge` and `pr` the pull request body carries:

- no `Closes`, `Fixes` or `Resolves` line, for an Elk item or an Ark task, even
  where the work order asks for one: the rule outranks the brief, and says so;
- no Elk action id;
- one `Implements ark:<repo>#<N> (<ULID>)` line for each Ark task the change
  advances. `Implements` records the landing (`ark-record-landing`) and closes
  nothing.

`landing_branch.md` says the same of commit messages.

**Rein fills the tasks in**, as it does the branch. `prRule` in `drive.go`
reads the work order's `## Work N/M` section, Elk's list of the item's children
(`elk-mcp/queue.ts`, `formatClaim`), and lists one `Implements` line per Ark
child. It reads that section only, only lines in Elk's own shape, and never a
GitHub child, because this lifts text from the data channel into the
instruction channel. Elk names a child `ark:<repo>#<N>` without its ULID, so
the line keeps a `<ULID>` slot that the agent fills from `ark task view`, and a
task whose ULID it cannot find gets no line and a mention in the deliverable.
The id-only form Elk shows before a task's number has synced carries the ULID
and keeps a `<repo>#<N>` slot instead. A ULID Elk sends in parentheses after
the number is used as sent; rendering one there is
`ark:scout#3865 (01M56FV1PS)`, after which an agent never has to look one up.
`TestAnArkLinkedRunsPullRequestImplementsAndClosesNothing` holds all of it.

**The Ark tasks close after the accept, and Elk already does that.** Rein
needs no code for it. `accept_action_run` marks the run's item done; the
scheduled Ark pull (`ark-pull-every-10-min`) then runs gh-connector's retire
sweep (`retire.ts`, `ark:scout#611`), which since scout migration `0429`
(`ark:scout#2817 (01M4984BDD)`) closes an open Ark child of a closed item when a
merged pull request declares it, and `Implements ark:<repo>#<N> (<ULID>)` is a
declaration (`private.pr_declares_ark_task`). Seen working on 2026-10-18: run
`arun-4d65b1de` was accepted at 01:55:54Z, its item Elk Scout #1147 went done,
and at 02:03Z the sweep closed `ark:signal#292 (01M55ZHPKK)` with *"Closed from
Elk: its Elk task #1147 was closed and it landed in elk-work/signal#219"*, a
pull request whose body read `Implements ark:signal#292
(01M55ZHPKK2QEKJF9V9NB511D0)`.

Rein could not do it as well. It cannot see an accept: an approved run looks
exactly like one whose review has not run yet (*Elk's auto-review pass*,
above), and a person's accept in the app comes after Rein has moved on. A task
closes this way when all three hold, and each is a reason one might not:

- it is **linked to the run's Elk item** as a child; a task only the pull
  request names is recorded, never closed;
- its `Implements` line carries the **ULID**, ten characters or more; a number
  alone names no task;
- the pull request has **merged**; under `pr` the task closes when the owners
  merge, if that is within 60 days of the accept.

`completed_actions: [action_id]` on the submit was considered and rejected. It
would close the item from inside the runner, bypassing the auto-review pass that
caught real problems in rounds 1–3 of that same run, and it re-creates the same
`0138` race one step over: resolving the action cancels every other run on it.

### A zero-row submit is not always a cancellation

Same incident, second defect. `submit_deliverable` matching zero rows reads as
"the user cancelled", and usually is — but the case above means the opposite:
the work survived and only the record was lost. Reported identically, it sends
the next person hunting for a user who never pressed anything.

Rein can tell them apart because it holds the action id from its own claim.
`list_actions(action_id:)` answers `No live List action with id …` for an action
that is resolved or archived, and cannot distinguish that from an unknown id —
but an action Rein was mid-run on is not unknown, so **not live means resolved
externally**. The log says so, and prints the refused deliverable, which in that
path is its only surviving copy.

## Scoped secrets: a queue that gets only its own credentials

`ark:rein#48`. Without a secrets map, a run inherits the system variables,
the daemon variables its queue names (`inherit_env`, credential-shaped
capabilities, MCP server keys — never a metered-billing key) and the machine's
vault broker (`vault-run`, declared
`supabase-vault`) — every credential the machine holds. That is right while
every queue on a machine is elk-work's own, and wrong once one Mac also serves
a customer's workspace: two workspaces' queues would share every secret either
one needs.

A queue that declares a secrets map is **scoped**:

```toml
[[queues]]
name       = "acme-claude"
agent_kind = "claude"
workspace  = "Acme"
land       = "pr"

[queues.secrets]
POSTHOG_API_KEY       = "acme-posthog"          # keychain service; account "rein"
AWS_SECRET_ACCESS_KEY = "acme-aws/secret-key"   # service/account
```

For a run on that queue, and for no other:

1. **Read at the start of each run**, after `Preflight` and before the
   worktree, from the OS keychain (`internal/keyring`'s `ItemReader`; the
   `REIN_KEYRING=file` backend reads `<Rein home>/secrets.json` for CI). A
   rotated item takes effect on the next run, with no restart. Any missing,
   empty or too-short item (under 8 characters, which redaction could not keep
   out of text without mangling it) submits `stuck` naming the variable and
   the item — never a value — and how to create it. Rein's own services,
   `rein` and `elk-connector-url`, are refused as items: one queue's map must
   not be able to hand a run another queue's Elk token.
2. **Injected into `RunSpec.Env`, with `PassEnv` empty.** The agent process
   inherits only the system variables `internal/secretenv` lists — `PATH`,
   `HOME`, locale, temp, certificates, proxies, `SSH_AUTH_SOCK` — plus the
   map. A credential in the shell that started `rein run`, or in the
   service's environment, does not reach it. The queue's allowed MCP servers
   are started by the agent process and so see the same environment;
   `resolveMCP` checks a scoped queue's servers against the map rather than
   against this process, and leaves out (and logs) one keyed on anything
   else.
3. **Declared honestly.** The queue drops `supabase-vault` and every
   upper-case, credential-shaped capability the map does not supply, and
   declares each map name instead, so Elk routes work needing
   `POSTHOG_API_KEY` to a queue whose runs actually have it. A scoped queue
   that names `supabase-vault`, or a credential outside its map, in its own
   `capabilities` is refused at load.
4. **Told by name.** The system prompt's paragraph about machine-held secrets
   ("use the tool on PATH") is replaced by one listing the variables the run
   holds and saying nothing else is its to use.

`scoped_secrets = true` scopes a queue with an empty map: its runs get no
credentials from the machine at all. Wrangler queues cannot be scoped.

**Values never leave the process except into the agent's environment** — not
on a command line, not in the config, not in the prompt. As a backstop for
the agent echoing one, every line Rein writes down passes a redactor built
from the run's values: each run-log record (encoded, then redacted as bytes,
so a tool's input and the vendor's raw event are covered too), the daemon's
log, every `report_progress` body and every deliverable and title. A value is
replaced by `[redacted:<NAME>]`, which says which credential leaked without
showing it. The match is literal — a value the agent encodes or splits is not
caught — so the prompt tells it never to print one.

**It is not a sandbox.** The agent runs as the same OS user as Rein, and that
user can read its own keychain (`security find-generic-password`) and its own
logged-in tools (`gh`, `gcloud`, `~/.aws`). The map scopes what Rein *hands*
a run; isolation that holds against a run trying to reach further is a
separate OS user or a separate machine per customer.

## Configuration

```toml
default_repo = "/Users/you/dev/elk"

[repos]
scout = "/Users/you/dev/elk/scout"

capabilities = ["SUPABASE_SERVICE_ROLE_KEY"]   # names only, never values

[base_refs]
scout = "origin/develop"        # rarely needed; the remote default is resolved

[[queues]]
name            = "mac-claude"
agent_kind      = "claude"
repo            = "/Users/you/dev/elk"
permission_mode = "full"        # read_only | ask | accept_edits | full
land            = "merge"       # merge | pr | branch; unset is merge
# parallel = 2          # optional cap. Leave it out to use the machine's slots; 1 is one at a time
capabilities    = ["xcode"]     # added to the top-level list
base_ref        = "origin/main" # rarely needed; see above
```

A `[queues.secrets]` table makes a queue scoped; see *Scoped secrets* above.
Without one a queue behaves exactly as it did before the table existed.

`parallel`, when set, is a cap on how many runs the queue may drive at once,
an integer from 1 up. Leave it out and the queue drives as many as the
machine's slots allow. Either way it is held to the machine's slot ceiling
(`--max-concurrent`, default 4), and a run still starts only when the machine
has a free slot, so it never makes the machine drive more than it can afford.
A negative value, or one above 64, stops the config loading with the queue
named. `rein config check` and `rein status` print each queue's value: `slots`
when the line is absent. See *A queue that drives several runs at once:
`parallel`* above for what it counts and what it does not order.

`land` defaults to `merge` and `rein run` prints each queue's policy at
startup beside its permission mode. A value other than `merge`, `pr` or
`branch` stops the config loading with the queue named, rather than being read
as the default. See *Unless its queue says otherwise: the landing policy*
above.

`permission_mode` defaults to `full` and `rein run` prints the mode it is using
for each queue at startup, so it is never a surprise. `full` is the only mode a
v0 runner can finish work in — `ask` and `accept_edits` both need an adapter
declaring `approvals`, and there is nobody to answer — and it is defensible for
exactly the reason `elk docs/rein.md` §3 gives: a run happens in a git worktree
of a repository we own, and nowhere else. Narrow a queue that is not that.

Pending local reviews are saved per run under `~/.rein/state/reviews`; after a restart Rein resumes the review in the kept worktree and handles a send-back as the next round, removing the saved review when it settles.
