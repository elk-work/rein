package runner

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// A build's review after Ship (scout 0957): a second session, read-only, in
// the build's own folder, reads what the ship pushed and says whether it has
// a defect that must be fixed. The finding goes to Elk as pr_feedback, and Elk
// decides whether the builder's agent hears it; this Mac never starts a fix
// turn itself.

// reviewPrompt is the reviewer's whole instruction, %s the pull request's
// base.
const reviewPrompt = "Review `git diff %s...HEAD`. List only defects that would break behaviour, security or data. " +
	"End with MUST_FIX: yes or MUST_FIX: no."

// reviewTimeout bounds a review: it runs beside the build, never in its way.
const reviewTimeout = 20 * time.Minute

// reviewKinds are the agents whose read_only this Mac trusts not to write or
// push: Claude Code's plan mode and Codex's read-only sandbox, both measured
// (internal/adapter/claude/claude.go permissionFlag, codex.go
// permissionFlags). Not Grok (its read-only sandbox profile is not measured
// against a push), Gemini (a worktree's .gemini/settings.json can widen plan
// mode, rein#135's review) or OpenCode (live builds in mode full only).
var reviewKinds = map[string]bool{"claude": true, "codex": true}

// maxFeedbackText is under update_build's pr_feedback text bound, 4000
// characters (scout 0957, elk-mcp BUILD_MAX_FEEDBACK_TEXT), which it refuses
// past rather than cuts: bytes here are never fewer than its UTF-16 units.
const maxFeedbackText = 3990

// reviewBuild reviews wt's diff from base in a read-only session started
// from spec, the build's own (its auth, environment and queue settings), on
// model. findings is the reviewer's whole answer; mustFix is its verdict
// read strictly ([parseVerdict]); usage is what the review spent.
func reviewBuild(ctx context.Context, a adapter.Adapter, spec adapter.RunSpec, wt, base, model string) (findings string, mustFix bool, usage adapter.Usage, err error) {
	spec.WorktreeDir, spec.Model = wt, model
	spec.Prompt = fmt.Sprintf(reviewPrompt, base)
	spec.PermissionMode = adapter.PermissionReadOnly
	spec.Live, spec.Sandbox = false, false
	spec.SystemPrompt, spec.ResumeID, spec.SessionID, spec.BaseSHA = "", "", "", ""
	// None of the build's Elk tools, and no provider keys: it only reads.
	spec.MCPServers, spec.WranglerConnectorAccount, spec.DeniedTools = nil, "", nil
	spec.ProviderKeys, spec.PlanModel = nil, ""
	spec.Env = maps.Clone(spec.Env)
	spec.Timeouts.Total = reviewTimeout
	sess, err := a.Start(ctx, spec)
	if err != nil {
		return "", false, usage, err
	}
	events, done := sess.Events(), ctx.Done()
	for events != nil {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
			} else if p := ev.Permission; ev.Kind == adapter.EventPermissionRequest && p != nil && !p.Withdrawn {
				_ = sess.Respond(ctx, adapter.PermissionResponse{ID: p.ID, Reason: "This review only reads."})
			}
		case <-done:
			// The build ended or the daemon is stopping: the session goes
			// with it, never left reading a folder that is going away.
			done = nil
			_ = sess.Interrupt(context.WithoutCancel(ctx))
		}
	}
	res, err := sess.Wait()
	if err == nil && !res.OK() {
		err = fmt.Errorf("review session ended %s", res.Status)
	}
	if err != nil {
		return "", false, res.Usage, err
	}
	findings = strings.TrimSpace(res.Summary)
	if findings == "" {
		return "", false, res.Usage, fmt.Errorf("the review said nothing")
	}
	mustFix, _ = parseVerdict(findings)
	return findings, mustFix, res.Usage, nil
}

// parseVerdict reads the review's last line: mustFix only for exactly
// `MUST_FIX: yes`; ok is whether the line was a verdict at all.
func parseVerdict(review string) (mustFix, ok bool) {
	review = strings.TrimRight(review, " \t\r\n")
	switch review[strings.LastIndex(review, "\n")+1:] {
	case "MUST_FIX: yes":
		return true, true
	case "MUST_FIX: no":
		return false, true
	}
	return false, false
}
