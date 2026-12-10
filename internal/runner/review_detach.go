package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/runlog"
	"github.com/elk-work/rein/internal/worktree"
)

// cleanupStack runs functions in reverse order, the way defers do. A review
// handoff takes the stack with it, so the worktree, the log and the run's
// proxy stay until Elk's review — and any revision — is finished, while the
// serve goroutine goes back to claiming.
type cleanupStack struct {
	mu  sync.Mutex
	fns []func()
}

func (c *cleanupStack) add(fn func()) {
	if fn == nil || c == nil {
		return
	}
	c.mu.Lock()
	c.fns = append(c.fns, fn)
	c.mu.Unlock()
}

// run runs whatever was added, once. A second call is a no-op.
func (c *cleanupStack) run() {
	if c == nil {
		return
	}
	c.mu.Lock()
	fns := c.fns
	c.fns = nil
	c.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

// driveState is whose fields the cleanup closures use. It starts as the
// queue's own runner and becomes the review continuation when the wait
// leaves the serve goroutine, so closeLog and reap hit the run they belong
// to rather than whatever that queue claimed next.
type driveState struct {
	cur      *queueRunner
	detached bool
}

// reviewCont is one run paused at Elk's review, with everything a revision
// round needs. It outlives the serve goroutine's drive call.
type reviewCont struct {
	verdict   string
	restored  bool
	round     int
	a         adapter.Adapter
	spec      adapter.RunSpec
	wo        *elk.WorkOrder
	wt        *worktree.Worktree
	repo      RepoResolution
	pending   *elk.Usage
	sentBack  string
	rec       runRecord
	sessionID string
	clean     *cleanupStack
}

// detachReview moves the review wait off the serve goroutine (ark:rein#65).
//
// v0.8.3 gave the slot back for the wait, which let another queue's run
// start. The wait itself stayed on this goroutine, and this goroutine is the
// queue's serve loop, so the queue claimed nothing of its own until the
// review answered — a Wrangler cycle behind a build under review, for up to
// the review timeout. The continuation polls, and runs a revision if Elk
// asks for one, on its own goroutine. The loop claims the next run.
func (qr *queueRunner) detachReview(ctx context.Context, c reviewCont, st *driveState) {
	child := qr.forkReview(c.wo.RunID)
	st.cur = child
	st.detached = true
	// On the queue's own runner, which is the one that claims and the one
	// serve waits on: qr is a fork when the run was driven beside the loop
	// (parallel.go).
	root := qr.root()
	untrack := root.trackReview(c.wo.RunID, child)
	root.reviews.Add(1)
	go func() {
		defer root.reviews.Done()
		defer untrack()
		child.continueReview(ctx, c)
	}()
}

// forkReview is a queueRunner that owns one run's mutable fields and shares
// the machine: the gate, the Elk client, the subscription. It must not be a
// copy of qr — that would copy locks that are already in use.
//
// Its parent is the queue's own runner even when qr is itself a fork driving
// a parallel run: the heartbeat reads the queue, not the fork.
func (qr *queueRunner) forkReview(runID string) *queueRunner {
	root := qr.root()
	child := &queueRunner{
		sessionCosts:  qr.sessionCosts,
		r:             qr.r,
		q:             qr.q,
		workspace:     qr.workspace,
		elk:           qr.elk,
		elkToken:      qr.elkToken,
		mode:          qr.mode,
		host:          qr.host,
		mcp:           qr.mcp,
		log:           qr.log,
		logStatus:     qr.logStatus,
		resultSummary: qr.resultSummary,
		trace:         qr.trace,
		reviewParent:  root,
		handedRunID:   runID,
		subOwner:      root,
		owner:         root,
		parallel:      1,
		bound:         qr.bound,
		boundSet:      qr.boundSet,
	}
	child.redact.Store(qr.redact.Load())
	// A run with Elk's review was submitted, so Elk has long since started it.
	child.started.Store(true)
	qr.humanMu.Lock()
	child.human = qr.human
	qr.humanMu.Unlock()
	qr.telMu.Lock()
	child.tel = qr.tel
	qr.telMu.Unlock()
	return child
}

// trackReview records that runID is already being reviewed on this queue, so
// a later claim of the same id — a test double that keeps handing it over, or
// a lease reclaim that races the poll — does not start a second agent on it.
func (qr *queueRunner) trackReview(runID string, fork *queueRunner) func() {
	qr.reviewMu.Lock()
	if qr.reviewing == nil {
		qr.reviewing = map[string]reviewHeld{}
	}
	qr.reviewing[runID] = reviewHeld{since: time.Now(), fork: fork}
	qr.reviewMu.Unlock()
	return func() {
		qr.reviewMu.Lock()
		delete(qr.reviewing, runID)
		qr.reviewMu.Unlock()
	}
}

// reviewHeld is one run on a review continuation: since when, and the fork
// that holds its per-run state.
type reviewHeld struct {
	since time.Time
	fork  *queueRunner
}

// reviewFork is the fork holding runID's review continuation, or nil.
func (qr *queueRunner) reviewFork(runID string) *queueRunner {
	qr.reviewMu.Lock()
	defer qr.reviewMu.Unlock()
	return qr.reviewing[runID].fork
}

// alreadyReviewing reports whether this queue's review continuation still
// holds runID.
func (qr *queueRunner) alreadyReviewing(runID string) bool {
	qr.reviewMu.Lock()
	defer qr.reviewMu.Unlock()
	_, ok := qr.reviewing[runID]
	return ok
}

// continueReview is the rest of driveWithReview, off the serve goroutine:
// poll until Elk's review says something, and run the agent again when it
// asks for revisions. Cleanup — the worktree, the log, the proxy — runs here,
// when the run is actually over.
func (qr *queueRunner) continueReview(ctx context.Context, c reviewCont) {
	defer func() {
		qr.slot.release()
		if !qr.keepReview {
			// A stop that cut a revision short, with nothing kept to carry
			// it across the restart, hands the claim back (handback.go).
			qr.handBackInterrupted(ctx, c.wo, c.wt, c.pending)
		}
		c.clean.run()
		if !qr.keepReview {
			path := reviewFile(qr.r.opts.StateDir, c.wo.RunID)
			if path != "" {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					qr.logf("removing pending review: %v", err)
				}
			}
		}
	}()
	round := c.round
	spec := c.spec
	verdict := ""
	sentBack := c.sentBack
	rec := c.rec
	sessionID := c.sessionID
	// The serve goroutine already logged this wait and gave the slot back.
	announced := true
	defer func() { qr.onCost = nil }()
	for {
		// Set again below for the length of one revision, until it is
		// submitted and the checkpoint is saved at the top of this loop.
		qr.onCost = nil
		if !announced {
			qr.logf("run %s: submitted; Elk is reviewing it. Waiting up to %s (round %d), with the slot given back",
				c.wo.RunID, qr.reviewTimeout(), round)
			qr.log.Runner(runlog.KindReview, "submitted; waiting up to %s for Elk's review (round %d), with the slot given back",
				qr.reviewTimeout(), round)
			qr.slot.release()
		}
		announced = false

		c.round, c.spec, c.sessionID, c.sentBack, c.rec = round, spec, sessionID, sentBack, rec
		if err := qr.saveReview(c); err != nil {
			qr.keepReview = true
			qr.logf("run %s: could not persist pending review; keeping worktree: %v", c.wo.RunID, err)
			return
		}
		var outcome reviewOutcome
		if c.verdict != "" {
			verdict, outcome = c.verdict, reviewRevisions
		} else {
			verdict, outcome = qr.awaitReview(ctx, c.wo)
		}
		switch outcome {
		case reviewInterrupted:
			// Rein is stopping while Elk still has the run (ark:rein#81). The
			// run stays `ready` in Elk, which is a legitimate place to leave
			// it; saying the review "asked for nothing" was not true.
			qr.keepReview = qr.r.opts.StateDir != ""
			next := "no persistent state directory is configured"
			if qr.keepReview {
				next = "the review will resume on the next start"
			}
			qr.logf("run %s: Rein stopped before Elk's review answered; the run stays ready in Elk; %s", c.wo.RunID, next)
			qr.log.Runner(runlog.KindReview, "Rein stopped before Elk's review answered; the run stays ready")
			return
		case reviewCancelled:
			qr.logf("run %s: cancelled while Elk was reviewing — nothing further submitted", c.wo.RunID)
			qr.logStatus = runlog.StatusCancelled
			qr.log.Runner(runlog.KindReview, "cancelled while Elk was reviewing")
			return
		case reviewSettled:
			qr.logf("run %s: Elk's review asked for nothing; the run is the user's now", c.wo.RunID)
			qr.log.Runner(runlog.KindReview, "Elk's review asked for nothing; the run is the user's now")
			return
		}

		if round >= qr.maxReviewRounds() {
			// This deliverable replaces the agent's last one on the run, so
			// that one travels with it — last, as the agent wrote it. Work
			// that merged before the review gave up is otherwise invisible
			// to the person who now has to decide about it.
			// The stop names its cause (review_stop_reason.go), not only that
			// someone should look.
			reason, code := reviewStopReason(verdict)
			err := qr.submitStuckCode(ctx, c.wo,
				fmt.Sprintf("Elk's review still wants changes after %d rounds", round),
				stuckBody("Rein stopped rather than loop. The last thing Elk asked for:\n\n"+
					blockquote(verdict)+"\n\n"+reason,
					qr.runDetails(c.wt, c.repo, spec, sessionID),
					"### What the agent submitted last", sentBack), code, c.pending)
			if err != nil {
				qr.logf("run %s: %v", c.wo.RunID, err)
			}
			return
		}
		c.verdict = verdict
		if err := qr.saveReview(c); err != nil {
			qr.keepReview = true
			qr.logf("saving review verdict: %v", err)
			return
		}
		if stop, err := qr.retakeSlot(ctx, c.wo, round+1, c.pending); stop {
			qr.keepReview = ctx.Err() != nil && qr.r.opts.StateDir != ""
			if ctx.Err() != nil && !qr.keepReview && qr.logStatus != runlog.StatusCancelled {
				// Elk reopened the run and it is running under this claim
				// with nothing to carry it across the restart.
				qr.logStatus = runlog.StatusInterrupted
			}
			if err != nil {
				qr.logf("run %s: %v", c.wo.RunID, err)
			}
			return
		}
		if y := qr.r.yield; y != nil {
			if why := y.holdFresh(ctx); why != "" {
				// A revision is agent work like any other: this machine's
				// GitHub job goes first, and the run goes back to Elk.
				qr.logf("run %s: Elk asked for revisions, but %s", c.wo.RunID, strings.TrimPrefix(why, "not claiming: "))
				qr.yieldBack(ctx, c.wo, c.wt, c.pending)
				return
			}
		}
		qr.logf("run %s: Elk asked for revisions; running the agent again (round %d)", c.wo.RunID, round+1)
		qr.log.Runner(runlog.KindReview, "Elk asked for revisions; running the agent again (round %d)", round+1)
		if err := qr.report(ctx, c.wo.RunID, elk.ProgressStep,
			fmt.Sprintf("Elk's review asked for revisions (round %d of %d). Working them now.",
				round+1, qr.maxReviewRounds()), "", "", c.pending); errors.Is(err, elk.ErrCancelled) {
			qr.logStatus = runlog.StatusCancelled
			return
		} else if err != nil && c.restored {
			qr.keepReview = true
			qr.logf("confirming saved revision claim: %v", err)
			return
		}
		if c.restored {
			if err := qr.restoreReviewRuntime(&c); err != nil {
				qr.keepReview = true
				qr.logf("restoring review runtime: %v", err)
				return
			}
			spec = c.spec
			c.restored = false
		}
		c.verdict = ""
		spec = qr.revisionSpec(c.a, spec, c.wo, sessionID, verdict)

		round++
		if qr.trace == nil {
			// A review picked up again after Rein restarted: the run's
			// earlier spans were sent by the process that claimed it.
			qr.trace = qr.newRunTrace(c.wo, time.Now())
		}
		qr.trace.revision(round)
		qr.logStatus = runlog.StatusInterrupted
		// Elk receives a key run's cost as the revision goes. If Rein is
		// killed outright partway through, the restart reruns this revision
		// from the checkpoint and counts the session's cost from the map it
		// finds there, so that map is saved again each time Elk accepts
		// usage that carried cost. What
		// is saved with it is the checkpoint as it stood before the revision
		// began, verdict and all, so a restart still reruns the revision. It
		// holds for every session the revision runs, the deliverable's
		// follow-ups included.
		qr.onCost = qr.saveCostsFor(c, verdict)
		res, err := qr.runSession(ctx, c.a, spec, c.wo, c.wt, c.repo, c.pending)
		if err != nil {
			qr.logf("run %s: %v", c.wo.RunID, err)
			return
		}
		if res.done {
			return
		}
		spec.Model = res.model
		rec.add(res.out)
		res, err = qr.secureDeliverable(ctx, c.a, spec, c.wo, c.wt, c.repo, res, verdict, sentBack, &rec, c.pending)
		if err != nil {
			qr.logf("run %s: %v", c.wo.RunID, err)
			return
		}
		if res.done {
			return
		}
		sub, err := qr.submitWithProof(ctx, c.a, spec, c.wo, c.wt, c.repo, &res, &rec, c.pending)
		if err != nil {
			qr.logf("run %s: %v", c.wo.RunID, err)
			return
		}
		if sub == nil || !sub.ReviewPending {
			return
		}
		sentBack = agentAccount(res.out)
		sessionID = res.sessionID
	}
}

// saveCostsFor is the [queueRunner.onCost] of one revision: it saves the
// review checkpoint as it stood before the revision began, with the verdict
// that asked for it, so a restart reruns the revision; only the session cost
// map is newer.
func (qr *queueRunner) saveCostsFor(c reviewCont, verdict string) func() {
	c.verdict = verdict
	return func() {
		if err := qr.saveReview(c); err != nil {
			qr.logf("run %s: saving the review's reported cost: %v", c.wo.RunID, err)
		}
	}
}
