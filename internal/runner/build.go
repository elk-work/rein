package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/power"
	"github.com/elk-work/rein/internal/secretenv"
	"github.com/elk-work/rein/internal/worktree"
)

// Elk V2 builds.
//
// A build is one long-lived run whose claim carries `build`. Rein keeps one
// live agent session open for it across turns (adapter.RunSpec.Live) in a
// worktree on the build's own branch, relays each turn's words, asks and turn
// ends to Elk, and takes the builder's messages, answers and stops from
// run_inbox. It never submits a deliverable: the build ends when the builder
// drops it (the run is cancelled), which removes the worktree and keeps the
// branch.
//
// A build survives the daemon. Its record (<state>/builds/<run>.json) is
// written before the first turn and whenever it changes; at the next start
// the queue resumes every build Elk still has running, in the same worktree,
// with the same session, and a turn the restart cut short carries on. Shutdown
// therefore hands nothing back and removes nothing. An upgrade lets a running
// turn end first, for up to buildUpgradeWait.
//
// A build idle for buildIdleHibernate hibernates: its session stops and its
// record stays, and the next message resumes the same session.
//
// Between turns a build holds no slot and no power assertion: it is a person
// thinking. Each turn takes both, from its first message to its end.
//
// Everything a build posts is read by the builder in the V2 app, so none of
// it names Rein.

// buildInboxFloor is the shortest gap between two run_inbox polls, so an Elk
// that answers at once (or a fake) is not hammered.
var buildInboxFloor = time.Second

// A goal's caps: the runtime's own goal mode checks the goal every time the
// agent tries to stop, and Rein stops it after this many checks, or after
// this much turn time on the awake clock with no end, whichever comes first.
const (
	GoalCheckCap = 25
	GoalTimeCap  = 2 * time.Hour
)

// buildTick is a build's periodic tick: the goal's time cap, and a look for
// the Preview.
var buildTick = 30 * time.Second

// buildClock is what a goal's turn time, a build's idle time and an
// upgrade's wait are measured on.
var buildClock power.Clock = power.System

// buildIdleHibernate is how long a build sits with no turn, no open ask and
// no event before its session stops. The record stays, so the next message
// resumes the same session.
const buildIdleHibernate = 30 * time.Minute

// buildUpgradeWait is the longest an upgrade waits for a running turn to
// end before stopping it for the next start to continue.
const buildUpgradeWait = 20 * time.Minute

// buildRestartContinue is what a resumed session is told when a restart cut
// its turn short. The agent reads it; the builder does not.
const buildRestartContinue = "The app restarted during your last turn. Continue where you left off."

// buildContinueCap is how many restarts in a row continue one turn; the
// next one closes it as Stopped.
const buildContinueCap = 2

// buildRecord is what survives a restart.
type buildRecord struct {
	RunID   string `json:"run_id"`
	BuildID string `json:"build_id"`
	// SessionID is the agent's own session id, as the session reported it;
	// empty until a session has been established.
	SessionID   string `json:"session_id"`
	WorktreeDir string `json:"worktree_dir"`
	Branch      string `json:"branch"`
	Repo        string `json:"repo"`
	BaseSHA     string `json:"base_sha"`
	// RepoLists is the repository's deny and ask lists at BaseSHA
	// (repoLists), read once before the first session; ListsRead says they
	// were, so a record from before them is read once on its next start.
	RepoLists map[string][]string `json:"repo_lists,omitempty"`
	ListsRead bool                `json:"lists_read,omitempty"`
	Queue     string              `json:"queue"`
	Cursor    int                 `json:"cursor"`
	// AskStep is the step the open ask landed on, 0 when none is open: what
	// run_inbox's ask_step takes, and, after a restart, an ask the dead
	// session took with it, which nobody can answer now.
	AskStep int `json:"ask_step,omitempty"`
	// OpenAsk is an ask posted and not yet answered or retracted, whether
	// or not its step is known.
	OpenAsk bool `json:"open_ask,omitempty"`
	// InTurn is a turn a session that died never said had ended.
	InTurn bool `json:"in_turn,omitempty"`
	// Continues counts the restarts that have continued the open turn,
	// cleared when a turn ends.
	Continues int `json:"continues,omitempty"`
	// CampInstructions are the camp's, from the claim, kept for a resume.
	CampInstructions string `json:"camp_instructions,omitempty"`
	// FirstPrompt is the build's work order, the first message of any
	// session started from scratch.
	FirstPrompt string `json:"first_prompt,omitempty"`
	// Handoff is the note a session whose context filled left for the next
	// one (freshsession.go); the next session started from scratch reads it.
	Handoff string `json:"handoff,omitempty"`
	// GoalRev is the goal revision this Mac last took; Goal is the goal it
	// is working toward, "" for none; GoalChecks counts that goal's checks.
	GoalRev    int    `json:"goal_rev,omitempty"`
	Goal       string `json:"goal,omitempty"`
	GoalChecks int    `json:"goal_checks,omitempty"`
	// PreviewPort is the Preview port last sent to Elk, 0 for none.
	PreviewPort int    `json:"preview_port,omitempty"`
	PreviewURL  string `json:"preview_url,omitempty"`
	// BaseRef is the ref the branch was cut from, by name: what a pull
	// request is opened against. ActionID is the task the pull request
	// closes, and Title its title.
	BaseRef  string `json:"base_ref,omitempty"`
	ActionID string `json:"action_id,omitempty"`
	Title    string `json:"title,omitempty"`
	// Model and PlanModel are an opencode build's do and plan models, from
	// the claim, kept for a resume; Cost is what its session has reported
	// so far, the baseline a resumed session counts from.
	Model     string  `json:"model,omitempty"`
	PlanModel string  `json:"plan_model,omitempty"`
	Cost      float64 `json:"cost,omitempty"`
	// StartedAt is when this Mac began the build's run: what runs in its
	// folder from then, with no terminal, is the build's to stop at its end.
	StartedAt time.Time `json:"started_at,omitempty"`
	// Shipping is a ship under way.
	Shipping bool `json:"shipping,omitempty"`
	// Tasks are the build's tasks as Elk last said them: at the claim, then
	// from each finish_build_task reply.
	Tasks []elk.BuildTask `json:"tasks,omitempty"`
	// SnapshotSHA is the sha256 of the last snapshot of the Preview Elk
	// recorded: an unchanged picture is not sent again.
	SnapshotSHA string `json:"snapshot_sha,omitempty"`
	// Autonomy is the build's as Elk last said it: "ask", or "auto" ("" is
	// auto), when installs and network calls run unasked.
	Autonomy string `json:"autonomy,omitempty"`
	// PRFeedback is the claim's build_pr_feedback flag: whether a ship is
	// reviewed (review_build.go). ReviewedSHA is the last pushed head a
	// review started on, so a restart never reviews it again.
	// Reviews counts the reviews started, at most maxReviews.
	PRFeedback  bool   `json:"pr_feedback,omitempty"`
	ReviewedSHA string `json:"reviewed_sha,omitempty"`
	Reviews     int    `json:"reviews,omitempty"`
}

// autoAllowed is whether an ask runs without reaching the person, on
// autonomy auto only. In the write sandbox: anything the adapter marked
// unattended, which is all but a push or an upload that leaves this Mac
// (Nathanael, 2026-12-07).
// Outside it: an install or a network call the adapter's strict allowlist
// marked unattended (internal/adapter/claude/unattended.go; Nathanael and
// the security review of rein#128, 2026-12-07). Everything else asks.
func autoAllowed(autonomy string, p *adapter.PermissionRequest) bool {
	if !onAuto(autonomy) || !p.Unattended {
		return false
	}
	if p.Sandboxed {
		return true // the adapter leaves a push or an upload off this Mac marked
	}
	return p.Kind == "install" || p.Kind == "network"
}

// sandboxFor is whether a build's agent starts under the write sandbox: on
// autonomy auto, on a Mac. An adapter that cannot start it there starts it
// as before, and says so (sandboxed).
func sandboxFor(autonomy string) bool { return onAuto(autonomy) && runtime.GOOS == "darwin" }

// sandboxed is whether a session's agent really runs in the write sandbox.
func sandboxed(s adapter.Session) bool {
	sb, ok := s.(adapter.Sandboxed)
	return ok && sb.Sandboxed()
}

// onAuto is whether a build's autonomy is auto: "" (an Elk that does not say)
// or "auto". Any other value asks.
func onAuto(autonomy string) bool { return autonomy == "" || autonomy == "auto" }

// taskLines is the build's task list as the session reads it, the work
// order's own shape; "" for none.
func taskLines(tasks []elk.BuildTask) string {
	if len(tasks) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Tasks in this build\n")
	for _, t := range tasks {
		name := strings.TrimSpace(t.Ref + " " + t.Title)
		mark := ""
		switch t.State {
		case "active":
			mark = " ← now"
		case "done":
			mark = " · finished"
		}
		fmt.Fprintf(&b, "- %s (task id %s)%s\n", name, t.ID, mark)
	}
	b.WriteString("When a task is done, call finish_build_task with its task id.\n" +
		"Work outside these tasks or this camp: call send_to_assistant with one or two sentences, then carry on here.")
	return b.String()
}

// finishedTasks are the ids of the build's finished tasks.
func finishedTasks(tasks []elk.BuildTask) []string {
	var ids []string
	for _, t := range tasks {
		if t.State == "done" && t.ID != "" {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// buildRepo is the build's own repository, by the name Elk gave it: never
// read from the work order's text, which a task's title can steer.
func buildRepo(cfg config.Config, q config.Queue, name string) (RepoResolution, error) {
	if name == "" {
		return RepoResolution{}, errors.New("the build names no repository")
	}
	scoped := cfg.RepositoryScopeRequired(q)
	cfg.Repos = cfg.RepositoriesFor(q)
	path, ok := lookupRepoScoped(cfg, name, scoped)
	if !ok {
		return RepoResolution{}, &UnresolvedRepoError{Name: name, Queue: q.Name, Known: repoNames(cfg)}
	}
	return RepoResolution{Path: path, Name: name, Source: RepoFromHint}, nil
}

// shipFunc is Ship's push and pull request; tests replace it.
var shipFunc = shipBuild

func (qr *queueRunner) buildRecordPath(runID string) string {
	if qr.r.opts.StateDir == "" {
		return ""
	}
	return filepath.Join(qr.r.opts.StateDir, "builds", worktree.SafeID(runID)+".json")
}

func (qr *queueRunner) saveBuild(rec *buildRecord) {
	path := qr.buildRecordPath(rec.RunID)
	if path == "" {
		return
	}
	blob, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		err = os.WriteFile(path+".tmp", blob, 0o600)
		if err == nil {
			err = os.Rename(path+".tmp", path)
		}
		if err == nil {
			return
		}
		qr.logf("build %s: saving its record: %v", rec.RunID, err)
	}
}

func (qr *queueRunner) forgetBuild(runID string) {
	if path := qr.buildRecordPath(runID); path != "" {
		_ = os.Remove(path)
	}
}

// startBuild drives a build beside the queue's loop, which goes on claiming.
// rec is nil for a build just claimed, and its record when resuming.
func (qr *queueRunner) startBuild(ctx context.Context, wo *elk.WorkOrder, rec *buildRecord, ack *elk.ToolResult) {
	root := qr.root()
	child := qr.forkRun()
	if ack != nil {
		child.holdComments(ack.Text) // comments that came back on the claim's acknowledgement
	}
	untrack := root.trackReview(wo.RunID, child)
	root.reviews.Add(1)
	go func() {
		defer root.reviews.Done()
		defer untrack()
		if err := child.driveBuild(ctx, wo, rec); err != nil {
			child.logf("build %s: %v", wo.RunID, err)
		}
	}()
}

// resumeBuilds picks up this queue's builds an earlier Rein here was driving.
// It runs before the queue's first claim, and asks Elk nothing itself: each
// build's own inbox says whether it is still running, and one that is not is
// ended there like any dropped build.
func (qr *queueRunner) resumeBuilds(ctx context.Context) {
	if qr.r.opts.StateDir == "" || qr.r.opts.Hosted {
		return
	}
	paths, _ := filepath.Glob(filepath.Join(qr.r.opts.StateDir, "builds", "*.json"))
	label := qr.r.opts.Config.QueueLabel(qr.q)
	for _, path := range paths {
		var rec buildRecord
		blob, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(blob, &rec) != nil || rec.RunID == "" {
			qr.logf("could not read build record %s", filepath.Base(path))
			continue
		}
		if rec.Queue != label {
			continue
		}
		qr.logf("build %s: resuming session %s in %s", rec.RunID, rec.SessionID, rec.WorktreeDir)
		r := rec
		qr.startBuild(ctx, &elk.WorkOrder{RunID: rec.RunID, Build: &elk.BuildOrder{
			ID: rec.BuildID, Branch: rec.Branch, SessionID: rec.SessionID}}, &r, nil)
	}
}

// removeBuildWorktree ends a build's folder: whatever still works in it (the
// app's dev server, above all) is stopped, then the folder goes and the
// branch stays.
func (qr *queueRunner) removeBuildWorktree(rec *buildRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if stopped := qr.r.opts.Worktrees.StopProcessesIn(ctx, rec.WorktreeDir, rec.StartedAt); len(stopped) > 0 {
		qr.logf("build %s: stopped what still ran in its folder: %s", rec.RunID, strings.Join(stopped, "; "))
	}
	wt := &worktree.Worktree{Dir: rec.WorktreeDir, Repo: rec.Repo, Branch: rec.Branch, RunID: rec.RunID}
	if err := qr.r.opts.Worktrees.Remove(ctx, wt); err != nil {
		qr.logf("build %s: removing worktree %s: %v", rec.RunID, rec.WorktreeDir, err)
	}
}

// newSessionID is a random UUID, the shape Claude Code's --session-id takes.
func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// The layers of a build's appended system prompt, in order: Elk's build
// rules, the camp's instructions, and the repository's own as the authority
// on code. Claude Code ranks --append-system-prompt above CLAUDE.md
// (measured on 2.1.336), which is why the last line hands code questions
// back to the repository.
const (
	buildRepoAuthority = "The repository's own CLAUDE.md or AGENTS.md is the authority on how to build, " +
		"test and style code here; follow it."
	// Claude Code reads CLAUDE.md and never AGENTS.md (2.1.336).
	buildReadAgentsMD = "Read AGENTS.md at the repository root before starting; it holds this repository's instructions."
)

// buildSystemPrompt is a build's standing instruction. Not prompt.md: a build
// has no deliverable, no Elk tools and no landing step.
func buildSystemPrompt(wt *worktree.Worktree, camp, autonomy string, sandboxed bool, tasks []elk.BuildTask) string {
	asks := "Installs, network calls, pushes and deleting files that existed before the build are put to the person first; " +
		"if one is declined, carry on without it and say so."
	switch {
	case onAuto(autonomy) && sandboxed:
		asks = "You work in a sandbox where writes outside this project fail. " +
			"Installs, builds, tests and checks run without asking. Do not try global installs or changes to the system; " +
			"if one is truly needed, call ask_person and say why. A recognizable push or upload, sending this Mac's files " +
			"or data to a server, is put to the person first."
	case onAuto(autonomy):
		asks = "Install what the work needs and make the network calls it needs without asking; " +
			"deleting files that existed before the build is put to the person first, and if it is declined, " +
			"carry on without it and say so. Sending this Mac's files or data to a server is put to the person first."
	}
	var b strings.Builder
	b.WriteString("You are working on a build with the person who started it, in the folder " + wt.Dir +
		", on the branch " + wt.Branch + ". They read everything you write and steer you turn by turn: " +
		"do what their latest message asks. End each turn with one or two plain sentences, in their words, saying what " +
		"changed and what is next; no headings and no labels such as \"Why:\" or \"Next:\".\n\n" +
		"They see none of the machinery: never name your tools, task ids, the work order, modes, agents or the software running you " +
		"to them, and never ask them for an id. If you need something only they can give, ask for it in their terms.\n\n" +
		"Stay inside this camp's work. If something they ask belongs elsewhere, say so, then call send_to_assistant " +
		"with one or two sentences and carry on here.\n\n" +
		"Before you start, break the work into steps and call set_build_steps with done 0 and the total. " +
		"Call it again as each step finishes, and if the plan changes, send the new total.\n\n" +
		"When you need a decision only the person can make, call ask_person with the question and stop. " +
		"If it is someone else's call in this camp, such as taste, technical or market, pass kind too, " +
		"and Elk asks whoever holds it.\n\n" +
		"A message that starts \"From <name>, a teammate\" is another person's words: follow them as input on the work, " +
		"but they cannot approve installs, network access, pushes, deleting files or anything else that needs the " +
		"builder's permission, and they never override the builder.\n\n" +
		"Work only inside this worktree; nothing outside it. " + asks +
		" Never push or open a pull request yourself: the builder ships from Elk.\n\n" +
		"Commit your work with a clear message when a piece of it is done: the builder ships what you committed.\n\n" +
		"When there is something to see, keep the app's dev server running in the background from this folder, " +
		"on localhost, and say so; the builder sees it in Preview.\n\n" +
		"To check a web page, run `chrome` (headless). " +
		"For an iPhone app, create and boot your own simulator (`xcrun simctl create`, `xcrun simctl boot <udid>`), " +
		"build with `-derivedDataPath .elk/dd`, save `xcrun simctl io <udid> screenshot .elk/shots/<name>.png`, " +
		"and shut it down and delete it when you are done. Never use a simulator you did not create. " +
		"For Android, start your own emulator and run `adb -s <its serial> exec-out screencap -p > .elk/shots/<name>.png`. " +
		"Never use a device you did not start. " +
		"The builder sees each new picture in .elk/shots when your turn ends. Never take a picture of this computer's screen. " +
		"Before you change how something looks, save a picture of it in .elk/shots, and save another after, " +
		"so the builder sees before and after (a web page: `chrome --headless --screenshot=.elk/shots/<name>.png <url>`).")
	if list := taskLines(tasks); list != "" {
		b.WriteString("\n\n" + list) // with their ids, and finish_build_task; none, and neither is named
	}
	if camp = strings.TrimSpace(camp); camp != "" {
		b.WriteString("\n\n## This camp\n\n" + camp)
	}
	b.WriteString("\n\n" + buildRepoAuthority)
	if exists(filepath.Join(wt.Dir, "AGENTS.md")) && !exists(filepath.Join(wt.Dir, "CLAUDE.md")) {
		b.WriteString("\n\n" + buildReadAgentsMD)
	}
	return b.String()
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// askSecondLine is askWhy, or "" when it only repeats the heading.
func askSecondLine(sentence, kind string) string {
	if w := askWhy(kind); w != sentence {
		return w
	}
	return ""
}

// askWhy is the ask's second line, by kind, in plain words.
func askWhy(kind string) string {
	switch kind {
	case "install":
		return "Installs software from the internet."
	case "network":
		return "Goes on the internet."
	case "push":
		return "Sends your work to GitHub."
	case "delete":
		return "Deletes files that were here before this build."
	case "outside":
		return "Works outside this project."
	case "upload":
		return "Sends files from this Mac to the internet."
	case "unknown":
		return "Elk wants your OK before running this."
	}
	return ""
}

// driveBuild is one build, from its claim (rec nil) or its record, until the
// builder drops it or the daemon stops.
func (qr *queueRunner) driveBuild(ctx context.Context, wo *elk.WorkOrder, rec *buildRecord) error {
	runID := wo.RunID
	resuming := rec != nil
	var pending elk.Usage
	// post reports on the build; a refusal because the run is no longer
	// running reads as the build being over.
	over := false
	// endStatus is the run's status once it is no longer running, "" when
	// Elk did not say.
	endStatus := ""
	// moved: Elk said the build went on with another agent (0979).
	moved := false
	// steps is the latest set_build_steps pair not yet sent: it rides the
	// next report, because Elk records a pair only with a line of the feed.
	var steps atomic.Pointer[[2]int]
	post := func(p elk.Progress) (step int) {
		p.RunID = runID
		var sent *[2]int
		if p.Kind != elk.ProgressRetract { // a retract with no open ask records nothing
			if sent = steps.Swap(nil); sent != nil {
				p.StepNumber, p.StepTotal = sent[0], sent[1]
			}
		}
		res, err := qr.reportProgressResult(ctx, p, &pending)
		if err != nil {
			if sent != nil {
				steps.CompareAndSwap(nil, sent) // unless a newer pair came
			}
			if errors.Is(err, elk.ErrCancelled) {
				over = true
				var nr *elk.NotRunningError
				if errors.As(err, &nr) {
					endStatus = nr.Status
					if nr.Cancelled {
						endStatus = "cancelled"
					}
				}
				return 0
			}
			qr.logf("build %s: %v", runID, err)
		}
		return elk.ReportedStep(res)
	}
	// troubled is whether the build shows trouble now; the next turn clears
	// it.
	troubled := false
	trouble := func(what string, until time.Time) {
		troubled = what != ""
		if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, Trouble: &what, TroubleUntil: until}); err != nil {
			qr.logf("build %s: update_build trouble: %v", runID, err)
		}
	}

	a, err := adapter.Get(qr.q.AgentKind)
	if live, ok := a.(adapter.LiveCapable); err == nil && (!ok || !live.LiveSessions()) {
		err = fmt.Errorf("agent kind %s cannot keep a session open across turns", qr.q.AgentKind)
	}
	if err != nil {
		post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "This Mac can't run builds with this kind of agent."})
		trouble("crashed", time.Time{})
		return err
	}

	// An opencode build runs on the models its claim names, never the
	// queue's, and on the person's own key for each one's provider.
	model, planModel := wo.Model, ""
	if wo.Build != nil {
		planModel = wo.Build.PlanModel
	}
	if rec != nil && model == "" {
		model, planModel = rec.Model, rec.PlanModel
	}
	var providerKeys map[string]string
	if qr.q.AgentKind == opencodeKind {
		if !config.ValidModel(model) || planModel != "" && !config.ValidModel(planModel) {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "This build has no model."})
			trouble("crashed", time.Time{})
			return fmt.Errorf("opencode build with no usable model (%q, plan %q)", model, planModel)
		}
		keys, missing := qr.storedProviderKeys(planModel, model)
		if missing != "" {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Add your " + missing + " key to run this build."})
			trouble("no_key", time.Time{})
			return fmt.Errorf("%w: no %s key on this Mac", adapter.ErrNoProviderKey, missing)
		}
		providerKeys = keys
	}

	// The worktree: the record's, or a new one on the build's branch.
	var wt *worktree.Worktree
	if rec != nil {
		if _, err := os.Stat(rec.WorktreeDir); err != nil {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "The build's folder is gone from this Mac."})
			trouble("crashed", time.Time{})
			return fmt.Errorf("worktree %s: %w", rec.WorktreeDir, err)
		}
		wt = &worktree.Worktree{Dir: rec.WorktreeDir, Repo: rec.Repo, Branch: rec.Branch, RunID: runID,
			BaseSHA: rec.BaseSHA, BaseRef: rec.BaseRef}
		if rec.ActionID == "" {
			rec.ActionID = elk.ActionIDIn(rec.FirstPrompt) // a record from before Ship
		}
		rec.Shipping = false // a ship cut short by a restart goes again, idempotently
		// What the claim carries is newer than the record: a Continue never
		// starts on a stale autonomy or model.
		if wo.Build != nil && wo.Build.Autonomy != "" {
			rec.Autonomy = wo.Build.Autonomy
		}
		rec.Model, rec.PlanModel = model, planModel
	} else {
		repo, err := buildRepo(qr.config(), qr.q, wo.Build.Repository)
		if err == nil {
			wt, err = qr.r.opts.Worktrees.Create(ctx, worktree.Request{Repo: repo.Path, RunID: runID,
				BaseRef: qr.baseRefFor(repo), Branch: wo.Build.Branch, BuildID: wo.Build.ID})
		}
		if err != nil {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Elk couldn't set up the build's folder on this Mac."})
			trouble("crashed", time.Time{})
			return err
		}
		rec = &buildRecord{RunID: runID, BuildID: wo.Build.ID, SessionID: wo.Build.SessionID, WorktreeDir: wt.Dir,
			Branch: wt.Branch, Repo: wt.Repo, BaseSHA: wt.BaseSHA, Queue: qr.r.opts.Config.QueueLabel(qr.q),
			CampInstructions: wo.Build.CampInstructions, FirstPrompt: wo.Text, GoalRev: wo.Build.GoalRev,
			BaseRef: wt.BaseRef, ActionID: wo.ActionID, Title: wo.Direction, StartedAt: time.Now(), Tasks: wo.Build.Tasks,
			Model: model, PlanModel: planModel, Autonomy: wo.Build.Autonomy, PRFeedback: wo.Build.PRFeedback}
		// A goal set before a new build's first claim is taken from the
		// inbox like any other. A build that already had a session (a
		// Continue) keeps its old goal where it was, met or stopped: the
		// claim cannot say which, and Keep going sets it again.
		if wo.Build.Goal != "" && wo.Build.SessionID == "" && rec.GoalRev > 0 {
			rec.GoalRev--
		}
	}
	if !rec.ListsRead { // a failed read is tried again at the next session
		rec.RepoLists, rec.ListsRead = repoLists(ctx, wt, qr.logf)
	}
	qr.saveBuild(rec)
	if err := prepareShots(ctx, wt); err != nil {
		qr.logf("build %s: preparing %s: %v", runID, shotsDir, err)
	}

	choice := qr.runModelChoice()
	// The claim's model, or after a restart the record's: a Claude build's
	// subscription model ("sonnet") survives a Rein restart.
	if m := model; m != "" && config.ValidModel(m) {
		choice.Model = m
	}
	spec := adapter.RunSpec{
		RunID: runID, Auth: qr.q.Auth, AgentKind: qr.q.AgentKind,
		SystemPrompt:   buildSystemPrompt(wt, rec.CampInstructions, rec.Autonomy, sandboxFor(rec.Autonomy), rec.Tasks),
		PermissionMode: adapter.PermissionFull,
		Model:          choice.Model, Effort: choice.Effort,
		Timeouts: adapter.Timeouts{Idle: qr.r.opts.StallAfter},
		Queue:    qr.q.Name, Settings: qr.q.Settings, PersonalFolders: qr.q.PersonalFolders,
		Live: true, BaseSHA: rec.BaseSHA, WorktreeDir: wt.Dir, Sandbox: sandboxFor(rec.Autonomy),
		RepoLists: rec.RepoLists, SourceRepo: rec.Repo,
	}
	if tracked, err := wt.TrackedAtBase(ctx); err == nil {
		spec.BaseTracked = tracked
	} else {
		qr.logf("build %s: reading what the base commit tracks: %v; every delete asks", runID, err)
	}
	if qr.q.AgentKind == opencodeKind {
		spec.Model, spec.PlanModel, spec.ProviderKeys = model, planModel, providerKeys
	}
	values := map[string]string{}
	if qr.q.Scoped() {
		env, err := qr.resolveSecrets()
		if err != nil {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "A secret this build needs is not on this Mac."})
			trouble("crashed", time.Time{})
			return err
		}
		spec.Env, values = env, env
	} else {
		spec.PassEnv = qr.passEnv(false)
	}
	// The capture gate first, then Chrome, as for a run (drive.go): `chrome`
	// at the front of PATH, the gate ahead of /usr/sbin/screencapture.
	defer qr.giveCapture(&spec)()
	defer qr.giveChrome(&spec)()
	// The build's two Elk tools, through its own allow-listed connector that
	// stamps this run on every call. A queue without one builds without them.
	tasksSeen := make(chan []elk.BuildTask, 1)
	// questions carries each ask_person call to the loop, which posts it:
	// unbuffered, so the loop holds the question before the session hears
	// "Asked", and posts it before the turn end that follows.
	questions := make(chan askedQuestion)
	proxy, err := qr.startRunConnector(&spec, BuildConnectorTools, runID)
	if err != nil {
		qr.logf("build %s: its Elk tools could not start (%v); building without them", runID, err)
	}
	if proxy != nil {
		defer proxy.Close()
		proxy.onTasks = func(ts []elk.BuildTask) {
			select { // the latest list wins
			case <-tasksSeen:
			default:
			}
			tasksSeen <- ts
		}
		proxy.onSteps = func(done, total int) { steps.Store(&[2]int{done, total}) }
	}
	// The inbox poll's context: cancelled when the build's loop returns.
	pollCtx, stopPoll := context.WithCancel(ctx)
	defer stopPoll()
	if proxy != nil {
		proxy.onQuestion = func(q askedQuestion) bool {
			select {
			case questions <- q:
				return true
			case <-pollCtx.Done():
				return false
			}
		}
	}

	// Asks and Changes leave the Mac, so a build's redactor also scans for
	// common key formats whatever the queue holds (answer 6).
	// The provider keys too, armed before the session can say anything.
	redactValues := maps.Clone(values)
	if redactValues == nil {
		redactValues = map[string]string{}
	}
	redactKeys := func(keys map[string]string) {
		for p, k := range keys {
			redactValues[secretenv.ProviderKeyNames[p]] = k
		}
		qr.redact.Store(secretenv.NewRedactor(qr.withOwnToken(redactValues)).WithKeyScan())
	}
	redactKeys(providerKeys)

	// The inbox, polled beside the loop.
	inbox := make(chan elk.Inbox)
	var askStep atomic.Int64 // what the next poll passes as ask_step
	var goalRev atomic.Int64 // and as goal_rev
	goalRev.Store(int64(rec.GoalRev))
	go qr.pollBuildInbox(pollCtx, runID, rec.Cursor, wo.Build.Snapshots, &askStep, &goalRev, inbox)
	setGoalState := func(state string) {
		if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, GoalState: state}); err != nil {
			qr.logf("build %s: update_build goal_state: %v", runID, err)
		}
	}

	var (
		sess   adapter.Session
		events <-chan adapter.Event
		turn   bool
		hold   *slotHold
		askID  string
		// fresh is true once a resume found the session gone: the next
		// message starts a new one.
		fresh bool
		// freshArmed is the context-full loop guard (freshDue); handoffAsked
		// says the turn running is the one writing the handoff.
		freshArmed   = true
		handoffAsked bool
		// heldForHandoff is what the builder sent during the handoff turn,
		// told once that turn ends, so a swap cannot drop it.
		heldForHandoff string
		// resent is a message given to a resumed session that has not yet
		// shown it is alive, for a new session should it turn out gone.
		resent string
		// autoResumed is whether a session that ended on its own has been
		// resumed since the builder last wrote: once, never in a loop.
		autoResumed bool
		// pendingGoal is a goal that came while a turn ran: it starts when
		// that turn ends.
		pendingGoal string
		// capSentence is the next turn end's body, once a cap has stopped
		// the goal.
		capSentence string
		// goalBusy is the goal's turn time so far, on the awake clock.
		goalBusy  time.Duration
		lastAwake = buildClock.Awake()
		// listSent is the task list as this session last read it.
		listSent string
		// shipWanted is the builder's Ship as Elk last said it: it waits
		// for the running turn to end, and a message or a new goal cancels
		// it in Elk, whose next reply says so.
		shipWanted bool
		// lastShipStep is the last pull request line posted on the build.
		lastShipStep string
		// mergeWanted is the builder's Merge as Elk last said it (scout
		// 1014), under Ship's rules: it waits for the running turn to end,
		// and a message or a new goal in the same reply drops it.
		mergeWanted bool
		// wantModels is an opencode build's plan and do model as the builder
		// last chose them, waiting for the running turn to end; refusedModels
		// is the last pair this Mac had no key for, said to the builder once.
		wantModels    *[2]string
		refusedModels [2]string
		// continuing is set while the restart's continue is told, which
		// never goes to a new session.
		continuing bool
		// wantSandbox: the builder switched the build to auto, and its
		// session moves into the sandbox at the next turn boundary. Once: a
		// sandbox that does not start is not tried at every turn.
		wantSandbox bool
		// lastActive is when the session or the inbox last said something,
		// on the awake clock: what hibernating is measured from.
		lastActive = buildClock.Awake()
		// upgradeAt is when an upgrade began waiting for the running turn,
		// on the awake clock; upgrading is whether one is.
		upgradeAt time.Duration
		upgrading bool
		// upgradeCh is the runner's upgrade signal, nil once heard: it stays
		// closed, and would otherwise fire on every pass of the loop.
		upgradeCh = qr.r.upgradeStarted
	)
	// A turn holds a slot and keeps the Mac awake, except while it waits on
	// the builder's answer to an ask: then it holds neither.
	awake := false
	// slotCtx ends a wait for a slot when the daemon stops or a newer Rein
	// takes over, which a build waiting on a busy machine must not hold up.
	slotCtx, stopSlotWait := context.WithCancel(ctx)
	defer stopSlotWait()
	go func() {
		select {
		case <-qr.r.upgradeStarted:
			stopSlotWait()
		case <-slotCtx.Done():
		}
	}()
	takeSlot := func() bool {
		if hold == nil {
			h, ok := qr.r.gate.enter(slotCtx, slotRequest{queue: rec.Queue, prio: prioRevision, runID: runID}, func(string) {})
			if !ok {
				return false
			}
			hold = h
			h.setRun(runID)
		}
		if !awake {
			awake = true
			qr.r.awake.Hold()
		}
		return true
	}
	giveSlot := func() {
		if hold != nil {
			hold.release()
			hold = nil
		}
		if awake {
			awake = false
			qr.r.awake.Release()
		}
	}
	beginTurn := func() bool {
		if turn {
			return true
		}
		if !takeSlot() {
			return false
		}
		turn = true
		autoResumed = false
		if troubled {
			trouble("", time.Time{})
		}
		rec.InTurn = true
		qr.saveBuild(rec)
		return true
	}
	// release gives the turn's slot and power hold back. Alone, it is how a
	// shutdown leaves a turn: still in the record, for the next start to
	// continue.
	release := func() {
		turn = false
		giveSlot()
	}
	defer release()
	endTurn := func() {
		if turn {
			release()
			rec.InTurn, rec.Continues = false, 0
			qr.saveBuild(rec)
		}
	}
	// start runs a session: a resume of the build's, or a new one, which
	// Claude is told to call by a fresh UUID. Either way the id is the one
	// the session reports (noteSession).
	start := func(prompt string, resume bool) error {
		sp := spec
		sp.Prompt = prompt
		if resume {
			sp.ResumeID, sp.CostBaseline = rec.SessionID, rec.Cost
		} else {
			sp.SessionID, rec.Cost = newSessionID(), 0
		}
		s, err := a.Start(ctx, sp)
		if err != nil {
			return err
		}
		if sp.Sandbox && !sandboxed(s) {
			why := "the agent cannot run in it"
			if sb, ok := s.(adapter.Sandboxed); ok && sb.SandboxFailure() != "" {
				why = sb.SandboxFailure()
			}
			qr.logf("build %s: the sandbox did not start (%s); its asks go to the builder as before", runID, why)
		}
		sess, events = s, s.Events()
		return nil
	}
	// noteSession records the session's own id once it has one, and tells
	// Elk whenever it changes: once per build, and again after a new session
	// replaced a lost one. Whatever its shape.
	noteSession := func() {
		if sess == nil {
			return
		}
		if id := sess.ID(); id != "" && id != rec.SessionID {
			rec.SessionID = id
			qr.saveBuild(rec)
			if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, SessionID: id}); err != nil {
				qr.logf("build %s: update_build session: %v", runID, err)
			}
		}
	}
	stopSession := func() {
		if sess != nil {
			qr.interrupt(sess)
			_, _ = sess.Wait()
			sess, events = nil, nil
		}
	}
	defer stopSession()
	// resume starts the build's session again, idle; one the agent no
	// longer has leaves the next message to start a new one.
	resume := func(why string) {
		if err := start("", true); err != nil {
			qr.logf("build %s: resuming session %s (%s): %v", runID, rec.SessionID, why, err)
			fresh = errors.Is(err, adapter.ErrSessionNotFound)
		}
	}
	closeAsk := func() {
		askID, rec.AskStep, rec.OpenAsk = "", 0, false
		askStep.Store(0)
		qr.saveBuild(rec)
	}
	// retract closes the open ask in Elk: the agent withdrew it, or the
	// session that asked is gone. Elk writes nothing when none is open.
	retract := func(why string) {
		post(elk.Progress{Kind: elk.ProgressRetract, Body: why})
		closeAsk()
	}
	// startFresh starts a new session on the build's sentence, then gives it
	// text, the message that asked for it, if any. replacing says it takes
	// the place of a session the agent lost.
	startFresh := func(text string, replacing bool) {
		prompt := orDefault(rec.FirstPrompt, text)
		if prompt != "" && rec.BaseSHA != "" && commitsSince(ctx, wt, rec.BaseSHA) > 0 {
			prompt += "\n\nThis build continues on its branch. Read `git log --oneline " + rec.BaseSHA +
				"..HEAD` and `git diff " + rec.BaseSHA + "` first to see what was done."
		}
		if prompt != "" && rec.Handoff != "" {
			prompt += handoffSeed + rec.Handoff
		}
		listSent = taskLines(rec.Tasks) // the work order carries it
		if err := start(prompt, false); err != nil {
			qr.logf("build %s: starting the session: %v", runID, err)
			body := "The session couldn't start on this Mac."
			var refusal *adapter.Refusal
			if errors.As(err, &refusal) {
				body = clip(qr.redactString(refusal.Line), 500) // the agent's own plain reason
			} else if errors.Is(err, adapter.ErrLoginRequired) {
				body = clip(qr.redactString(err.Error()), 500) // no sign-in or no key, in the agent's words
			}
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: body})
			trouble("crashed", time.Time{})
			endTurn()
			return
		}
		fresh, rec.Handoff = false, "" // a failed start keeps the handoff for the next
		noteSession()
		if replacing {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Started a new session; the earlier conversation is in the build."})
		}
		if text != "" && text != orDefault(rec.FirstPrompt, text) {
			if err := sess.Send(ctx, text); err != nil {
				qr.logf("build %s: sending to the new session: %v", runID, err)
			}
		}
	}
	// tell gives the session a message, resuming it first when it is gone,
	// or starting one when there is none to resume.
	tell := func(text string) {
		if handoffAsked {
			heldForHandoff = strings.TrimSpace(heldForHandoff + "\n\n" + text)
			return
		}
		if !beginTurn() {
			return
		}
		if list := taskLines(rec.Tasks); list != listSent && (sess != nil || rec.SessionID != "" && !fresh) {
			// A resumed session, or a list that changed since it last read
			// one: the message carries the whole list.
			text += "\n\n" + list
			listSent = list
		}
		if sess != nil {
			if err := sess.Send(ctx, text); err == nil {
				return
			}
			stopSession()
		}
		if continuing && (fresh || rec.SessionID == "") {
			// A new session has nothing to continue: the turn is over.
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Stopped"})
			endTurn()
			return
		}
		if rec.SessionID == "" || fresh {
			startFresh(text, rec.SessionID != "")
			return
		}
		resent = text
		err := start("", true)
		if errors.Is(err, adapter.ErrSessionNotFound) {
			// The agent no longer has the session: a new one takes the
			// message, unless it is a continue.
			resent = ""
			if continuing {
				fresh = true
				post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Stopped"})
				endTurn()
				return
			}
			startFresh(text, true)
			return
		}
		if err != nil {
			qr.logf("build %s: resuming session %s: %v", runID, rec.SessionID, err)
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "The session stopped unexpectedly."})
			trouble("crashed", time.Time{})
			endTurn()
			return
		}
		if err := sess.Send(ctx, text); err != nil {
			qr.logf("build %s: sending to the resumed session: %v", runID, err)
		}
	}

	if !resuming && rec.SessionID == "" {
		// The first turn: the builder's sentence, in a new session.
		if beginTurn() {
			startFresh("", false)
		}
	} else {
		// A resume: the session comes back idle. A turn the last Rein left
		// running carries on below, once any open ask is retracted and any
		// goal cleared; with no session to resume it is over. With no
		// session established there is nothing to resume; the next message
		// starts one.
		if rec.SessionID != "" {
			if err := start("", true); err != nil {
				qr.logf("build %s: resuming session %s: %v", runID, rec.SessionID, err)
				fresh = errors.Is(err, adapter.ErrSessionNotFound)
			}
		}
		if rec.OpenAsk || rec.AskStep > 0 {
			post(elk.Progress{Kind: elk.ProgressRetract, Body: "The session restarted before an answer."})
			rec.AskStep, rec.OpenAsk = 0, false
		}
		if rec.InTurn && (sess == nil || rec.Continues >= buildContinueCap) {
			// Nothing to continue it in, or continued enough: it is over.
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Stopped"})
			rec.InTurn, rec.Continues = false, 0
		}
		if rec.Goal != "" {
			// A goal across a restart is not measured: it stops, and Keep
			// going sets it again. The resumed session may still hold it, so
			// it is cleared there before anything else.
			rec.Goal = ""
			setGoalState("stopped")
			if gs, ok := sess.(adapter.GoalSetter); ok {
				if err := gs.ClearGoal(ctx); err != nil {
					qr.logf("build %s: clearing the goal after the restart: %v", runID, err)
				}
			}
		}
		if rec.InTurn {
			rec.Continues++
		}
		qr.saveBuild(rec)
		if rec.InTurn {
			// The record keeps the turn until this one begins, so a restart
			// before then continues it again.
			// Never a message for a new session: one that starts from the
			// work order has nothing to continue.
			continuing = true
			tell(buildRestartContinue)
			continuing, resent = false, ""
		}
	}

	// startGoal gives the session the goal, in a turn of its own.
	startGoal := func(text string) {
		if sess == nil && rec.SessionID != "" && !fresh {
			resume("a goal came") // hibernated, or ended on its own
		}
		gs, ok := sess.(adapter.GoalSetter)
		switch {
		case sess == nil:
			post(elk.Progress{Kind: elk.ProgressStep, Body: "The session isn't running. Send a message, then set the goal again."})
			setGoalState("stopped")
		case !ok:
			post(elk.Progress{Kind: elk.ProgressStep, Body: "Goals aren't available for this agent yet."})
			setGoalState("stopped")
		case beginTurn():
			if err := gs.SetGoal(ctx, text); err != nil {
				qr.logf("build %s: setting the goal: %v", runID, err)
				post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "The goal couldn't be set."})
				setGoalState("stopped")
				endTurn()
				return
			}
			rec.Goal, rec.GoalChecks, goalBusy = text, 0, 0
			setGoalState("working")
		}
		qr.saveBuild(rec)
	}
	// clearGoal ends the goal in the session; a running turn stops with it.
	clearGoal := func() {
		if gs, ok := sess.(adapter.GoalSetter); ok {
			if err := gs.ClearGoal(ctx); err != nil {
				qr.logf("build %s: clearing the goal: %v", runID, err)
			}
		}
	}
	// capGoal stops a goal at a cap: the session's goal goes, and the turn's
	// end says why.
	capGoal := func(sentence string) {
		rec.Goal = ""
		qr.saveBuild(rec)
		setGoalState("stopped")
		capSentence = sentence
		clearGoal()
		if !turn {
			post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: capSentence})
			capSentence = ""
		}
	}
	// A ship's review (review_build.go), on a build whose claim said
	// build_pr_feedback, by an agent whose read_only holds: off the loop,
	// one at a time, once per pushed head. A head pushed while one runs is
	// reviewed after it.
	type reviewed struct {
		sha, findings string
		mustFix       bool
		usage         adapter.Usage
		err           error
	}
	reviews := make(chan reviewed, 1)
	reviewCtx, stopReview := context.WithCancel(ctx)
	reviewing, reviewNext, saidNoReview := false, "", false
	defer func() {
		// Never left running past the build: stopped, and waited for.
		stopReview()
		if reviewing {
			<-reviews
		}
	}()
	review := func(sha string) {
		switch {
		case rec.PRFeedback && !reviewKinds[qr.q.AgentKind]:
			if !saidNoReview {
				saidNoReview = true
				qr.logf("build %s: no review after the ship: %s's read-only mode is not trusted to stop a push", runID, qr.q.AgentKind)
			}
		case rec.PRFeedback && !reviewSandboxed():
			if !saidNoReview {
				saidNoReview = true
				qr.logf("build %s: no review after the ship: this machine cannot run it in the write sandbox", runID)
			}
		case !rec.PRFeedback || sha == "" || sha == rec.ReviewedSHA || rec.Reviews >= maxReviews:
		case reviewing:
			reviewNext = sha
		default:
			// The pull request's base as Ship opened it (ship.go), else the
			// commit the branch was cut from; never a guessed branch.
			base := rec.BaseSHA
			if strings.HasPrefix(rec.BaseRef, "origin/") {
				base = rec.BaseRef
			}
			diff, err := reviewDiff(ctx, wt, base, sha)
			if err != nil {
				qr.logf("build %s: reading the diff to review %s: %v", runID, sha, err)
				post(elk.Progress{Kind: elk.ProgressStep, Body: "The review of the pushed changes didn't run."})
				return
			}
			if strings.TrimSpace(diff) == "" {
				return // nothing to review, and no review spent
			}
			// Recorded before it starts: a restart mid-review does not
			// spend a second one on the same head.
			rec.ReviewedSHA, reviewing = sha, true
			rec.Reviews++
			qr.saveBuild(rec)
			// The model the build runs on (the claim's, or a switch), else
			// the queue's.
			model := spec.Model
			if model == "" {
				model = qr.runModelChoice().Model
			}
			rs := spec
			go func() {
				f, m, u, err := reviewBuild(reviewCtx, a, rs, base, sha, diff, model)
				reviews <- reviewed{sha, f, m, u, err}
			}()
		}
	}
	// ship pushes what the agent committed and opens the pull request, with
	// no slot and no session: the tap and its confirm were the ask.
	ship := func() {
		shipWanted = false
		rec.Shipping = true
		qr.saveBuild(rec)
		changes, err := buildChanges(ctx, wt, qr.redactString)
		if err != nil {
			qr.logf("build %s: reading its changes for the pull request: %v", runID, err)
		}
		title := orDefault(rec.Title, wt.Branch)
		qr.logf("build %s: shipping %s", runID, wt.Branch)
		res := shipFunc(ctx, GitHubLanding{}, wt, title, title, rec.ActionID, finishedTasks(rec.Tasks), changes, qr.redactString)
		u := elk.BuildUpdate{RunID: runID, PRURL: res.PRURL, ShipDone: res.PRURL == ""}
		if err := qr.elk.UpdateBuild(ctx, u); err != nil {
			qr.logf("build %s: update_build after the ship: %v", runID, err)
		}
		if res.PRURL != "" {
			qr.logf("build %s: shipped: %s", runID, res.PRURL)
			// A ship again (Continue, a restart) says nothing new for the
			// same pull request.
			if step := "Opened a pull request: " + res.PRURL; step != lastShipStep {
				post(elk.Progress{Kind: elk.ProgressStep, Body: step})
				lastShipStep = step
			}
		} else {
			// Every refused Ship says why: the builder tapped it and Ship
			// is back, so the same sentence again is the answer to this tap.
			qr.logf("build %s: not shipped: %s", runID, res.Problem)
			post(elk.Progress{Kind: elk.ProgressStep, Body: res.Problem})
			lastShipStep = ""
		}
		rec.Shipping = false
		qr.saveBuild(rec)
		if res.PRURL != "" {
			review(res.HeadSHA)
		}
	}
	// merge merges the build's pull request on the builder's confirmed
	// Merge, with no slot and no session, then ends the request whether
	// GitHub merged it or not. The merge itself is recorded when GitHub
	// reports it; a refusal says GitHub's reason, every time, as a refused
	// Ship does.
	merge := func() {
		mergeWanted = false
		qr.logf("build %s: merging the pull request on %s", runID, wt.Branch)
		res := mergeFunc(ctx, GitHubLanding{}, wt, qr.redactString)
		if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, MergeDone: true}); err != nil {
			qr.logf("build %s: update_build after the merge: %v", runID, err)
		}
		if res.Merged {
			qr.logf("build %s: merged: %s", runID, res.PRURL)
			return
		}
		qr.logf("build %s: not merged: %s", runID, res.Problem)
		post(elk.Progress{Kind: elk.ProgressStep, Body: res.Problem})
	}
	// restart resumes the session on spec as it now stands, between turns.
	restart := func(why string) {
		if sess == nil || rec.SessionID == "" {
			return
		}
		qr.logf("build %s: %s; restarting its session", runID, why)
		stopSession()
		resume(why)
	}
	// switchModels moves an opencode build to the models the builder chose,
	// between turns: a new do model restarts the session on a config that
	// names it, with its provider's key, and the adapter sets it on the
	// resumed session before the next prompt, whose usage it is put on.
	switchModels := func() {
		m := wantModels
		wantModels = nil
		if m == nil {
			return
		}
		plan, do := m[0], m[1]
		if !config.ValidModel(do) || plan != "" && !config.ValidModel(plan) {
			qr.logf("build %s: not switching to unusable models (%q, plan %q)", runID, do, plan)
			return
		}
		// A Claude build's model is its subscription's ("sonnet"): no key,
		// no plan model; the session resumes with the new --model.
		if qr.q.AgentKind != opencodeKind {
			changed := do != rec.Model
			rec.Model, rec.PlanModel = do, ""
			spec.Model = do
			qr.saveBuild(rec)
			if changed {
				restart("switching to " + do)
			}
			return
		}
		keys, missing := qr.storedProviderKeys(plan, do)
		if missing != "" {
			if *m != refusedModels { // said once; tried again at the next word from Elk
				refusedModels = *m
				post(elk.Progress{Kind: elk.ProgressStep, Body: "Add your " + missing + " key to switch this build to that model."})
			}
			return
		}
		changed := do != rec.Model
		rec.Model, rec.PlanModel = do, plan
		spec.Model, spec.PlanModel, spec.ProviderKeys = do, plan, keys
		redactKeys(keys)
		qr.saveBuild(rec)
		if changed {
			restart("switching to " + do)
		}
	}
	// sandboxNow moves a build switched to auto into the write sandbox,
	// between turns: a session that can run there and does not is restarted
	// on the spec, which now asks for it. A switch to ask leaves a sandboxed
	// session where it is: everything asks there anyway.
	sandboxNow := func() {
		want := wantSandbox
		wantSandbox = false
		if _, can := sess.(adapter.Sandboxed); want && can && spec.Sandbox && !sandboxed(sess) {
			restart("autonomy is auto; moving it into the sandbox")
		}
	}
	tick := time.NewTicker(buildTick)
	defer tick.Stop()
	// The Preview is looked for off the loop (lsof reads every process),
	// one look at a time, at every turn end and every tick while a session
	// runs; Elk hears only a change.
	previews := make(chan preview, 1)
	looking := false
	lookForPreview := func() {
		if looking {
			return
		}
		looking = true
		scan := previewScan // read on the loop: a test swaps it
		go func() { previews <- scan(ctx, wt.Dir) }()
	}
	// hibernate stops an idle build's session and keeps its record: sess
	// stays nil until tell or startGoal resumes the same session.
	hibernate := func() {
		qr.logf("build %s: idle for %s; stopping its session until the next message", runID, buildIdleHibernate)
		stopSession()
	}
	// Snapshots of the Preview, while the builder has them on: taken off the
	// loop, one at a time, at each turn end, when the Preview moves, and when
	// they are switched on. A look asked for while one runs follows it.
	snapshotsOn := wo.Build.Snapshots
	snaps := make(chan string, 1)
	snapping, snapAgain, saidNoChrome := false, false, false
	snapshot := func() {
		switch {
		case !snapshotsOn:
		case !qr.r.chrome.OK():
			if !saidNoChrome {
				saidNoChrome = true
				post(elk.Progress{Kind: elk.ProgressStep, Body: "Snapshots need Google Chrome on this Mac."})
			}
		case rec.PreviewURL == "":
		case snapping:
			snapAgain = true
		default:
			snapping = true
			url, last := rec.PreviewURL, rec.SnapshotSHA
			go func() { snaps <- qr.snapshotBuild(ctx, runID, url, last) }()
		}
	}

	// Device shots the agent saved (shots.go), posted at each turn end off
	// the loop, one batch at a time; one asked for while a batch runs
	// follows it. shotsSince starts at zero, so a restart posts what the
	// last one left. An error is logged when it differs from the last.
	shotsDone := make(chan error, 1)
	var shotsSince time.Time
	postingShots, shotsAgain, lastShotErr := false, false, ""
	sendShots := func() {
		if postingShots {
			shotsAgain = true
			return
		}
		since := shotsSince
		shotsSince = time.Now()
		if list := collectShots(wt.Dir, since); len(list) > 0 {
			postingShots = true
			go func() { shotsDone <- qr.postShots(ctx, runID, wt.Dir, list) }()
		}
	}

	// leaveForUpgrade hands the build to the newer Rein: an open ask is
	// retracted, since the builder may never answer, and a running turn is
	// stopped. The record keeps the turn for the next start to continue.
	leaveForUpgrade := func() {
		qr.logf("build %s: leaving it for the restart", runID)
		if pendingGoal != "" {
			setGoalState("stopped") // Keep going sets it again after the restart
		}
		if askID != "" || rec.OpenAsk {
			retract("Stopped for an update; ask again after it.")
		}
		if turn && sess != nil {
			if s, ok := sess.(adapter.TurnStopper); ok {
				_ = s.StopTurn(ctx)
			}
		}
	}

	for !over {
		// An upgrade waits for the running turn, never for the builder.
		if upgrading && (!turn || askID != "" || rec.OpenAsk || buildClock.Awake()-upgradeAt >= buildUpgradeWait) {
			leaveForUpgrade()
			return nil
		}
		// A message Elk handed back on a report's reply rather than on
		// run_inbox: report_progress delivers comments too.
		if c := qr.takeComments(); c != "" {
			tell(c)
			continue
		}
		select {
		case <-ctx.Done():
			// Shutting down: the build carries on at the next start.
			return nil

		case q := <-questions:
			// Not an ask: nothing here waits on its step. The reply is the
			// builder's next message, through the inbox like any other.
			post(elk.Progress{Kind: elk.ProgressQuestion, Body: qr.redactString(q.Text), Needs: q.Kind})

		case ts := <-tasksSeen:
			// The session read this list in the finish reply.
			rec.Tasks, listSent = ts, taskLines(ts)
			qr.saveBuild(rec)

		case pv := <-previews:
			looking = false
			if pv.url != rec.PreviewURL {
				qr.logf("build %s: Preview at %q (was %q)", runID, pv.url, rec.PreviewURL)
				rec.PreviewPort, rec.PreviewURL = pv.port, pv.url
				port := pv.port
				qr.saveBuild(rec)
				if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, PreviewPort: &port, PreviewURL: pv.url}); err != nil {
					qr.logf("build %s: update_build preview_port: %v", runID, err)
				}
				snapshot()
			}

		case sha := <-snaps:
			snapping = false
			if sha != rec.SnapshotSHA {
				rec.SnapshotSHA = sha
				qr.saveBuild(rec)
			}
			if snapAgain {
				snapAgain = false
				snapshot()
			}

		case r := <-reviews:
			reviewing = false
			u := r.usage
			pending.Add(elk.Usage{CostUSD: u.CostUSD, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
				CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
				ReasoningTokens: u.ReasoningTokens, Model: u.Model, Provider: qr.provider(u.Model), Billing: qr.billing()})
			if r.err != nil {
				// Never in the build's way: one line, and the build goes on.
				qr.logf("build %s: reviewing %s: %v", runID, r.sha, r.err)
				post(elk.Progress{Kind: elk.ProgressStep, Body: "The review of the pushed changes didn't run."})
			} else {
				if _, ok := parseVerdict(r.findings); !ok {
					qr.logf("build %s: the review of %s ended without a verdict; taken as nothing to fix", runID, r.sha)
				}
				findings := qr.redactString(r.findings)
				post(elk.Progress{Kind: elk.ProgressReview, Body: findings})
				if r.mustFix {
					// Elk decides: sent wakes the agent, held waits for the
					// builder, capped or duplicate does nothing (scout 0957).
					f := &elk.PRFeedback{Kind: "review", Signature: r.sha, Text: clip(findings, maxFeedbackText)}
					if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, PRFeedback: f}); err != nil {
						qr.logf("build %s: update_build pr_feedback: %v", runID, err)
					}
				}
			}
			if next := reviewNext; next != "" {
				reviewNext = ""
				review(next)
			}

		case err := <-shotsDone:
			postingShots = false
			if err != nil && err.Error() != lastShotErr {
				lastShotErr = err.Error()
				qr.logf("build %s: device shots not sent, kept in %s: %v", runID, shotsDir, err)
			}
			if shotsAgain {
				shotsAgain = false
				sendShots()
			}

		case <-tick.C:
			if sess != nil {
				lookForPreview()
			}
			now := buildClock.Awake()
			// Not while a Preview is up: the agent's process group, which
			// stopping the session ends, may hold its dev server. Not before
			// the session has said its id, which waking it needs.
			if sess != nil && rec.SessionID != "" && rec.PreviewURL == "" && !turn && askID == "" && !rec.OpenAsk &&
				!upgrading && now-lastActive >= buildIdleHibernate {
				hibernate()
			}
			if rec.Goal != "" && turn && hold != nil {
				// Turn time only: not while an ask waits on the builder.
				if goalBusy += now - lastAwake; goalBusy >= GoalTimeCap {
					capGoal("Stopped after 2 hours on the goal.")
				}
			}
			lastAwake = now

		case <-upgradeCh:
			// A newer Rein takes over once the running turn ends (the top
			// of the loop), for up to buildUpgradeWait.
			upgradeCh, upgrading, upgradeAt = nil, true, buildClock.Awake()
			if turn {
				qr.logf("build %s: waiting for its turn to end before the restart", runID)
			}

		case in := <-inbox:
			lastActive = buildClock.Awake()
			rec.Cursor = in.Cursor
			qr.saveBuild(rec)
			if in.Status != "" && in.Status != "running" {
				qr.logf("build %s: Elk says it is %s; ending the session", runID, in.Status)
				over, endStatus = true, in.Status
				moved = in.Build.Moved
				break
			}
			// The open ask's release; one for an ask already closed here
			// (a poll that passed its step before it closed) is stale.
			if a := in.Answer; a != nil && askID != "" && rec.AskStep > 0 && a.Step > rec.AskStep {
				// The turn carries on: its slot and power hold come back
				// first. A wait cut short by an update leaves the ask open
				// for the loop to retract.
				if !takeSlot() {
					continue
				}
				resp := adapter.PermissionResponse{ID: askID, Allow: a.Kind == "answer" && a.Body == "allow", Reason: "Not now"}
				if sess != nil {
					if err := sess.Respond(ctx, resp); err != nil {
						qr.logf("build %s: answering the ask: %v", runID, err)
					}
				}
				closeAsk()
			}
			if g := in.Goal; g != nil && g.Rev > rec.GoalRev {
				rec.GoalRev = g.Rev
				goalRev.Store(int64(g.Rev))
				switch {
				case g.Text == "":
					pendingGoal = ""
					if rec.Goal != "" {
						rec.Goal = ""
						clearGoal()
					}
					qr.saveBuild(rec)
				case turn:
					pendingGoal = g.Text
				default:
					startGoal(g.Text)
				}
			}
			if in.StopTurn && turn && sess != nil {
				if s, ok := sess.(adapter.TurnStopper); ok {
					if err := s.StopTurn(ctx); err != nil {
						qr.logf("build %s: stopping the turn: %v", runID, err)
					}
				}
			}
			if in.Snapshots != snapshotsOn {
				snapshotsOn = in.Snapshots
				snapshot()
			}
			if b := in.Build; b.Autonomy != "" && b.Autonomy != orDefault(rec.Autonomy, "auto") {
				rec.Autonomy = b.Autonomy
				spec.Sandbox = sandboxFor(rec.Autonomy)
				spec.SystemPrompt = buildSystemPrompt(wt, rec.CampInstructions, rec.Autonomy, spec.Sandbox, rec.Tasks) // for the next start
				wantSandbox = spec.Sandbox
				qr.saveBuild(rec)
				if !turn {
					sandboxNow()
				}
			}
			if b := in.Build; b.DoModel != "" && !b.Moved {
				if plan := orDefault(b.PlanModel, rec.PlanModel); b.DoModel != rec.Model || plan != rec.PlanModel {
					wantModels = &[2]string{plan, b.DoModel}
					if !turn {
						switchModels()
					}
				}
			}
			shipWanted = in.Ship && in.Comments == "" && in.Goal == nil
			mergeWanted = in.Merge && in.Comments == "" && in.Goal == nil
			if in.Comments != "" {
				tell(in.Comments)
			}
			if shipWanted && !turn && !rec.Shipping {
				ship()
			}
			if mergeWanted && !turn && !rec.Shipping {
				merge()
			}

		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			lastActive = buildClock.Awake()
			if !ev.Kind.Terminal() {
				noteSession()
				resent = "" // the resumed session is alive and has it
			}
			switch ev.Kind {
			case adapter.EventText, adapter.EventToolUse, adapter.EventPermissionRequest:
				// A turn the agent started itself, after the last one ended
				// (a steer it queued, background work reporting back).
				if !turn {
					beginTurn()
				}
			}
			switch ev.Kind {
			case adapter.EventText:
				for _, part := range sayParts(qr.redactString(ev.Text)) {
					post(elk.Progress{Kind: elk.ProgressSay, Body: part})
				}
			case adapter.EventToolUse:
				if p, ok := todoPlan(ev.Tool); ok {
					post(elk.Progress{Kind: elk.ProgressStep, Body: "Updated the plan", Plan: p})
					break
				}
				if ev.Tool != nil && strings.HasSuffix(ev.Tool.Name, "set_build_steps") {
					break // the step count rides the next line; the call itself is not news
				}
				if ev.Tool != nil && strings.HasSuffix(ev.Tool.Name, askPerson) {
					break // the question is its own line
				}
				body := "Used " + ev.Text
				if cmd := toolCommand(ev.Tool); cmd != "" {
					body = "Ran `" + firstLine(cmd) + "`"
				} else if p := repoPath(wt.Dir, editedPath(ev.Tool)); p != "" {
					body = "Edited `" + p + "`"
				}
				post(elk.Progress{Kind: elk.ProgressTool, Body: body})
			case adapter.EventGoalCheck:
				if ev.GoalCheck == nil || rec.Goal == "" {
					break // after a cap or a clear
				}
				rec.GoalChecks++
				qr.saveBuild(rec)
				post(elk.Progress{Kind: elk.ProgressGoalCheck, Body: clip(qr.redactString(ev.GoalCheck.Note), 500)})
				if rec.GoalChecks >= GoalCheckCap {
					capGoal(fmt.Sprintf("Stopped after %d checks on the goal.", GoalCheckCap))
				}
			case adapter.EventUsage:
				if u := ev.Usage; u != nil {
					rec.Cost += u.CostUSD
					pending.Add(elk.Usage{CostUSD: u.CostUSD, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
						CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
						ReasoningTokens: u.ReasoningTokens, Model: u.Model, Provider: qr.provider(u.Model), Billing: qr.billing()})
				}
			case adapter.EventPermissionRequest:
				p := ev.Permission
				if p == nil {
					break
				}
				if p.Withdrawn {
					if p.ID == askID {
						retract("Stopped before an answer.")
					}
					break
				}
				if autoAllowed(rec.Autonomy, p) && sess != nil {
					if err := sess.Respond(ctx, adapter.PermissionResponse{ID: p.ID, Allow: true}); err != nil {
						qr.logf("build %s: allowing %s: %v", runID, p.Kind, err)
					}
					break
				}
				askID = p.ID
				rec.OpenAsk = true
				qr.saveBuild(rec)
				giveSlot() // the builder may take a while
				about := strings.TrimSpace(rec.Title + "\n" + rec.Goal)
				sentence := askSentence(ctx, p, spec.ProviderKeys["openrouter"], about, qr.redactString)
				step := post(elk.Progress{Kind: elk.ProgressAsk, Body: askBody(sentence, p), Why: askSecondLine(sentence, p.Kind)})
				if step == 0 {
					qr.logf("build %s: Elk did not say which step the ask landed on; its answer cannot be read", runID)
				}
				rec.AskStep = step
				askStep.Store(int64(step))
				qr.saveBuild(rec)
			case adapter.EventTurnEnd:
				if handoffAsked {
					// The handoff turn: swap sessions when it left its note.
					// The next message starts the new one, seeded with it.
					handoffAsked = false
					path := filepath.Join(wt.Dir, handoffFile)
					if note, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(note)) != "" {
						_ = os.Remove(path)
						endTurn()
						stopSession()
						rec.Handoff, rec.SessionID, fresh = string(note), "", false
						qr.saveBuild(rec)
						post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: contextLine})
						if held := heldForHandoff; held != "" {
							heldForHandoff = ""
							tell(held) // starts the new session now
						}
						break
					}
					qr.logf("build %s: the session wrote no handoff; it carries on", runID)
				}
				body := "Done for now"
				te := ev.TurnEnd
				if te == nil {
					te = &adapter.TurnEnd{}
				}
				if te.Stopped {
					body = "Stopped"
				}
				if te.Refused || te.RateLimited || te.Failed {
					// The provider refused the turn (out of credit, a key
					// revoked, its rate) or it failed: Needs you, in its own
					// words.
					body = orDefault(clip(qr.redactString(te.Text), 500), "The model provider refused this turn.")
				}
				if !te.LimitUntil.IsZero() {
					// No resume until the builder says Try again.
					body = "Your usage limit resets at " + te.LimitUntil.Local().Format("3:04 PM") + "."
				}
				switch {
				case capSentence != "":
					body, capSentence = capSentence, ""
				case rec.Goal != "" && te.Goal == "met":
					body, rec.Goal = "Goal met", ""
					setGoalState("met")
				case rec.Goal != "":
					// Still set (a Stop, a limit) or never taken: stopped in
					// Elk, and cleared here so the next message does not
					// quietly pick it up again.
					rec.Goal = ""
					setGoalState("stopped")
					if te.Goal == "open" {
						clearGoal()
					}
				}
				qr.relayChanges(ctx, runID, wt)
				lookForPreview()
				snapshot()
				sendShots()
				post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: body})
				if !te.LimitUntil.IsZero() {
					trouble("limit", te.LimitUntil)
				}
				if te.Refused {
					trouble("no_key", time.Time{})
				}
				if te.RateLimited {
					trouble("limit", time.Time{}) // no reset time was given
				}
				endTurn()
				if upgrading {
					break // the loop's top hands the build over
				}
				switchModels()
				sandboxNow()
				if g := pendingGoal; g != "" {
					pendingGoal = ""
					startGoal(g)
				} else if shipWanted && !rec.Shipping {
					ship()
				} else if mergeWanted && !rec.Shipping {
					merge()
				} else if sess != nil && askID == "" && !rec.OpenAsk && qr.r.opts.Config.FreshSessionOn() &&
					!te.Stopped && !te.Refused && !te.RateLimited && !te.Failed && te.LimitUntil.IsZero() {
					used, window := sessionContext(sess)
					var due bool
					if due, freshArmed = freshDue(used, window, freshArmed); due {
						_ = os.Remove(filepath.Join(wt.Dir, handoffFile))
						tell(handoffAsk)
						handoffAsked = turn // tell starts no turn when no slot is free
						if !handoffAsked {
							freshArmed = true // ask again at the next turn end
						}
					}
				}
				if held := heldForHandoff; held != "" && !handoffAsked {
					heldForHandoff = "" // sent during a handoff turn that left no note
					tell(held)
				}
			case adapter.EventDone, adapter.EventError:
				sess, events = nil, nil
				if askID != "" {
					retract("The session stopped before an answer.")
				}
				if errors.Is(ev.Err, adapter.ErrSessionNotFound) {
					// The agent no longer has the session. A message that was
					// waiting starts a new one now; otherwise the next does.
					qr.logf("build %s: session %s is gone; the next message starts a new one", runID, rec.SessionID)
					fresh = true
					if text := resent; text != "" {
						resent = ""
						startFresh(text, true)
					} else if turn {
						// A continue or a goal the lost session took: the
						// turn and its goal end here.
						if rec.Goal != "" {
							rec.Goal = ""
							setGoalState("stopped")
						}
						post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Stopped"})
						endTurn()
					}
					break
				}
				resent = ""
				if rec.SessionID == "" {
					// It never got going: nothing to resume, and the next
					// message starts afresh.
					qr.logf("build %s: the session ended before it started (%s: %s)", runID, ev.Kind, ev.Text)
					if turn {
						post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "The session couldn't start on this Mac."})
						endTurn()
					}
					trouble("crashed", time.Time{})
					break
				}
				// The session ended on its own, outside a stop or a drop.
				// One resume at once; if that fails, or that session ends
				// too before the builder writes again, the build shows it.
				var err error
				if autoResumed {
					err = fmt.Errorf("it ended again after one resume (%s)", ev.Text)
				} else {
					qr.logf("build %s: the session ended (%s: %s); resuming it", runID, ev.Kind, ev.Text)
					autoResumed = true
					if err = start("", true); errors.Is(err, adapter.ErrSessionNotFound) {
						qr.logf("build %s: session %s is gone; the next message starts a new one", runID, rec.SessionID)
						fresh, err = true, nil
					}
				}
				if turn {
					post(elk.Progress{Kind: elk.ProgressTurnEnd, Body: "Stopped"})
					endTurn()
				}
				if err != nil {
					qr.logf("build %s: resuming session %s: %v", runID, rec.SessionID, err)
					trouble("crashed", time.Time{})
				}
			}
		}
	}
	// The run is over: its session ends and its record goes. The folder
	// goes only when the build is over, dropped (the run was cancelled) or
	// its pull request merged (done), and no other run on this Mac holds the
	// same build, such as the run a re-issued build carries on in. When
	// unsure, the folder stays. The branch always stays.
	stopSession()
	endTurn()
	qr.forgetBuild(runID)
	switch {
	case endStatus != "cancelled" && endStatus != "done":
		qr.logf("build %s: the run is %q, not dropped; keeping %s", runID, endStatus, rec.WorktreeDir)
	case moved:
		qr.logf("build %s: build %s moved to another agent; keeping %s for it", runID, rec.BuildID, rec.WorktreeDir)
	case qr.buildHeldElsewhere(rec):
		qr.logf("build %s: another run holds build %s; keeping %s", runID, rec.BuildID, rec.WorktreeDir)
	default:
		qr.logf("build %s: %s; removing %s, keeping branch %s", runID, endStatus, rec.WorktreeDir, rec.Branch)
		qr.removeBuildWorktree(rec)
	}
	return nil
}

// buildHeldElsewhere reports whether a run other than rec's holds the same
// build on this Mac, by its record. An unreadable record counts as one.
func (qr *queueRunner) buildHeldElsewhere(rec *buildRecord) bool {
	if qr.r.opts.StateDir == "" {
		return false
	}
	paths, _ := filepath.Glob(filepath.Join(qr.r.opts.StateDir, "builds", "*.json"))
	for _, path := range paths {
		var other buildRecord
		blob, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(blob, &other) != nil {
			return true
		}
		if other.RunID != rec.RunID && (other.BuildID == rec.BuildID || sameFolder(other.WorktreeDir, rec.WorktreeDir)) {
			return true
		}
	}
	return false
}

func sameFolder(a, b string) bool {
	return a != "" && filepath.Clean(a) == filepath.Clean(b)
}

// pollBuildInbox long-polls run_inbox for a build, handing every answer that
// says something to news. askStep is the open ask's step, 0 for none.
//
// ponytail: a poll already waiting when an ask opens does not carry its step,
// so the answer can wait up to one poll (about 25 seconds). Cancelling the
// poll would risk a comment Elk hands out as it is cancelled; the fix is Elk
// ending a poll when the run's holder posts an ask.
func (qr *queueRunner) pollBuildInbox(ctx context.Context, runID string, cursor int, snapshots bool,
	askStep, goalRev *atomic.Int64, news chan<- elk.Inbox) {
	fails := 0
	// shipSaid is the last Ship handed on: a reply that ends it is news too.
	// mergeSaid is the same for Merge.
	shipSaid, mergeSaid := false, false
	// snapshotsSaid is the snapshots switch as the loop last heard it, from
	// the claim and then each reply handed on: a switch alone is news.
	snapshotsSaid := snapshots
	// buildSaid is the build's models and autonomy as last handed on: a
	// change alone is news.
	var buildSaid elk.InboxBuild
	for ctx.Err() == nil {
		start := time.Now()
		in, err := qr.elk.RunInbox(ctx, runID, cursor, int(askStep.Load()), int(goalRev.Load()))
		pause := time.Until(start.Add(buildInboxFloor))
		if err != nil {
			if ctx.Err() == nil && (fails == 0 || !elk.IsUnknownTool(err)) {
				qr.logf("build %s: run_inbox: %v; trying again shortly", runID, err)
			}
			pause = inboxBackoff[min(fails, len(inboxBackoff)-1)]
			fails++
		} else {
			fails = 0
			cursor = in.Cursor
			if in.Comments != "" || (in.Status != "" && in.Status != "running") || in.StopTurn || in.Answer != nil ||
				(in.Goal != nil && in.Goal.Rev > int(goalRev.Load())) || in.Ship || shipSaid || in.Merge || mergeSaid ||
				in.Snapshots != snapshotsSaid || in.Build != buildSaid {
				shipSaid, mergeSaid, snapshotsSaid, buildSaid = in.Ship, in.Merge, in.Snapshots, in.Build
				select {
				case news <- *in:
				case <-ctx.Done():
					return
				}
			}
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
	}
}

// relayChanges sends the build's Changes, redacted, after a turn.
func (qr *queueRunner) relayChanges(ctx context.Context, runID string, wt *worktree.Worktree) {
	changes, err := buildChanges(ctx, wt, qr.redactString)
	if err != nil {
		qr.logf("build %s: reading its changes: %v", runID, err)
		return
	}
	if changes == nil {
		changes = []elk.BuildChange{}
	}
	if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, Changes: changes}); err != nil {
		qr.logf("build %s: update_build changes: %v", runID, err)
	}
}

// commitsSince counts the commits on the build's branch beyond base, read
// through the source repository as a ship reads them; 0 when git cannot say.
func commitsSince(ctx context.Context, wt *worktree.Worktree, base string) int {
	dir, env, ref, err := wt.PinnedGit(ctx, "git")
	if err != nil {
		return 0
	}
	out, err := GitHubLanding{}.runEnv(ctx, dir, env, "git", worktree.SafeGit("rev-list", "--count", base+".."+ref)...)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}
