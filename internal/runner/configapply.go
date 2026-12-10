package runner

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/elk-work/rein/internal/config"
)

// queuePending is a config edit waiting on one queue. The in-flight run
// keeps the queue's old settings; the edit lands when that run finishes.
type queuePending struct {
	remove bool
	q      config.Queue
	cfg    config.Config
}

// queuesTouched names the queues a loadable edit actually changes, as
// workspace/name. A comment-only rewrite touches none. A default_repo
// change touches only queues that fall through to it. Added and removed
// queues are included.
func queuesTouched(cur, next config.Config) []string {
	curFP := map[string]string{}
	for _, q := range cur.Queues {
		curFP[queueKey(cur, q)] = queueFingerprint(cur, q)
	}
	nextFP := map[string]string{}
	for _, q := range next.Queues {
		nextFP[queueKey(next, q)] = queueFingerprint(next, q)
	}
	var keys []string
	seen := map[string]bool{}
	for k, fp := range curFP {
		if nextFP[k] != fp {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k := range nextFP {
		if !seen[k] && curFP[k] != nextFP[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func queueKey(cfg config.Config, q config.Queue) string {
	return cfg.WorkspaceFor(q) + "/" + q.Name
}

// queueFingerprint is everything about a queue that changes how its next
// run is driven. %#v covers the queue's own fields, so a wrangler line or
// a permission mode is not missed by a report that only lists repos.
func queueFingerprint(cfg config.Config, q config.Queue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ws=%s\n", cfg.WorkspaceFor(q))
	fmt.Fprintf(&b, "%#v\n", q)
	repos := cfg.RepositoriesFor(q)
	names := make([]string, 0, len(repos))
	for name := range repos {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, "repo %s=%s\n", name, repos[name])
	}
	if usesMachineDefault(cfg, q) {
		fmt.Fprintf(&b, "default=%s\n", cfg.DefaultRepo)
	}
	fmt.Fprintf(&b, "elk=%s\nwork=%s\n", cfg.Elk.MCPURL, cfg.WorkDir)
	fmt.Fprintf(&b, "withhold=%s\ncaps=%s\n", strings.Join(cfg.WithholdCapabilities, ","), strings.Join(cfg.Capabilities, ","))
	mcpNames := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		mcpNames = append(mcpNames, name)
	}
	sort.Strings(mcpNames)
	for _, name := range mcpNames {
		fmt.Fprintf(&b, "mcp %s=%#v\n", name, cfg.MCPServers[name])
	}
	return b.String()
}

// hotApplyRefused is the refusal for a config edit this process applies
// itself. Losing one repository while another remains is the operator's
// request, not a strand. A queue left with no repository and no default, a
// file that would serve nothing, or a new Wrangler problem, is refused.
// Binary upgrades keep StrandedBy, which still refuses any lost repository.
func hotApplyRefused(cur, next ConfigReport) []string {
	if next.Error != "" {
		return []string{"it cannot load config.toml"}
	}
	if len(next.Queues) == 0 && len(cur.Queues) > 0 {
		return []string{"it would serve no queue"}
	}
	type key struct{ ws, name string }
	after := make(map[key]QueueReport, len(next.Queues))
	for _, q := range next.Queues {
		after[key{q.Workspace, q.Name}] = q
	}
	var out []string
	for _, q := range cur.Queues {
		n, ok := after[key{q.Workspace, q.Name}]
		if !ok {
			out = append(out, q.Queue+" would not be served")
			continue
		}
		if len(n.Repositories) == 0 && n.Default == "" && (len(q.Repositories) > 0 || q.Default != "") {
			out = append(out, q.Queue+" would have no repository and no default")
		}
		had := map[string]bool{}
		for _, p := range q.Problems {
			had[p] = true
		}
		for _, p := range n.Problems {
			if !had[p] && strings.Contains(p, "Wrangler") {
				out = append(out, q.Queue+": "+p)
			}
		}
	}
	return out
}

// usesMachineDefault reports whether a run that names no repository is cut
// from default_repo. That is every unscoped queue with no repo of its own,
// including one that can also see the [repos] map: a work order with no
// repository still falls through to the default (ResolveRepo). A scoped
// queue does not, even when the machine has a default (ark:rein#226).
func usesMachineDefault(cfg config.Config, q config.Queue) bool {
	if q.Repo != "" {
		return false
	}
	return !cfg.RepositoryScopeRequired(q)
}

// applyConfigEdit lands a loadable, non-stranding config edit on the queues
// it touches. It does not drain the process: other workspaces keep claiming.
// A touched queue stops claiming immediately, finishes the run it already
// holds on the old settings, then takes the new ones. A binary upgrade still
// drains the whole process (drainFor).
func (r *Runner) applyConfigEdit() {
	next, err := config.LoadFile(r.opts.ConfigPath)
	if err != nil {
		r.logf("config: cannot load the changed config.toml: %v", err)
		return
	}
	keys := queuesTouched(r.opts.Config, next)
	if len(keys) == 0 {
		// A comment, or a file put back while an edit was still waiting.
		// Drop a pending edit the file no longer carries, and put back a
		// queue that already installed settings the file has reverted.
		r.reconcileIdleTo(next)
		r.qrsMu.Lock()
		waiting := r.pendingCfg != nil
		r.qrsMu.Unlock()
		if !waiting {
			r.opts.Config = next
		}
		r.logf("config: config.toml changed; no queue's settings changed")
		return
	}
	r.logf("config: config.toml changed; applying it to %s", strings.Join(keys, ", "))

	r.qrsMu.Lock()
	r.pendingCfg = &next
	r.pendingKeys = append([]string(nil), keys...)
	runners := append([]*queueRunner(nil), r.qrs...)
	r.qrsMu.Unlock()

	touched := map[string]bool{}
	for _, k := range keys {
		touched[k] = true
	}
	for _, qr := range runners {
		key := qr.workspace + "/" + qr.q.Name
		if !touched[key] {
			continue
		}
		nq, ok := next.QueueIn(qr.workspace, qr.q.Name)
		p := &queuePending{cfg: next, q: nq}
		if !ok {
			p.remove = true
		}
		qr.pendingMu.Lock()
		qr.pending = p
		qr.pendingMu.Unlock()
		qr.claimsPaused.Store(true)
		if ids := qr.inFlightRunIDs(); len(ids) > 0 {
			r.logf("config: waiting for run %s on %s", strings.Join(ids, ", "), key)
			continue
		}
		r.logf("config: %s has no run in flight; applying now", key)
		if exit, err := qr.applyConfigChange(); err != nil {
			r.logf("config: %s not applied yet: %v", key, err)
		} else if exit {
			qr.removed.Store(true)
		}
	}
	r.adoptConfigIfSettled()
}

// reconcileIdleTo drops a pending edit the file no longer carries, and puts
// back a queue that already installed settings the file has reverted, when
// that queue holds no run.
func (r *Runner) reconcileIdleTo(next config.Config) {
	r.qrsMu.Lock()
	runners := append([]*queueRunner(nil), r.qrs...)
	r.qrsMu.Unlock()
	for _, qr := range runners {
		if qr.removed.Load() {
			continue
		}
		key := qr.workspace + "/" + qr.q.Name
		nq, ok := next.QueueIn(qr.workspace, qr.q.Name)
		qr.pendingMu.Lock()
		p := qr.pending
		qr.pendingMu.Unlock()
		serving := queueFingerprint(qr.config(), qr.q)
		fileFP := ""
		if ok {
			fileFP = queueFingerprint(next, nq)
		}
		if p != nil && ok && fileFP == serving {
			qr.pendingMu.Lock()
			qr.pending = nil
			qr.pendingMu.Unlock()
			qr.claimsPaused.Store(false)
			r.logf("config: %s kept its settings; the file no longer changes them", key)
			continue
		}
		if ok && fileFP != serving && len(qr.inFlightRunIDs()) == 0 {
			qr.pendingMu.Lock()
			qr.pending = &queuePending{cfg: next, q: nq}
			qr.pendingMu.Unlock()
			qr.claimsPaused.Store(true)
			if _, err := qr.applyConfigChange(); err != nil {
				r.logf("config: %s not put back yet: %v", key, err)
			}
		}
	}
	r.qrsMu.Lock()
	still := false
	for _, qr := range r.qrs {
		if !qr.removed.Load() && qr.claimsPaused.Load() {
			still = true
		}
	}
	if !still {
		r.pendingCfg = nil
		r.pendingKeys = nil
	}
	r.qrsMu.Unlock()
}

// adoptConfigIfSettled installs the pending file once every touched queue
// has taken it (or had nothing in flight and already applied). Until then
// the running config stays what in-flight runs resolved against.
func (r *Runner) adoptConfigIfSettled() {
	r.qrsMu.Lock()
	defer r.qrsMu.Unlock()
	if r.pendingCfg == nil {
		return
	}
	for _, qr := range r.qrs {
		// A queue already taken out has stopped claiming. It must not
		// hold the new file back from the queues that are still here.
		if qr.removed.Load() {
			continue
		}
		if qr.claimsPaused.Load() {
			return
		}
	}
	r.opts.Config = *r.pendingCfg
	r.queues = append([]config.Queue(nil), r.opts.Config.Queues...)
	r.pendingCfg = nil
	if r.serveCtx == nil {
		return
	}
	for _, q := range r.opts.Config.Queues {
		key := queueKey(r.opts.Config, q)
		if r.queueRunningLocked(key) {
			continue
		}
		r.startQueueLocked(r.serveCtx, q)
	}
}

func (r *Runner) queueRunningLocked(key string) bool {
	for _, qr := range r.qrs {
		if qr.removed.Load() {
			continue
		}
		if qr.workspace+"/"+qr.q.Name == key {
			return true
		}
	}
	return false
}

// startQueueLocked serves a queue added while the daemon is already up.
// The caller holds qrsMu. The new loop ends with the same context as the
// others; it does not restart the process.
func (r *Runner) startQueueLocked(ctx context.Context, q config.Queue) {
	if r.host == nil || r.opts.Store == nil {
		r.logf("config: %s was added but this process cannot start it yet", q.Name)
		return
	}
	qr, err := r.newQueueRunner(q)
	if err != nil {
		r.logf("config: %s was added but did not start: %v", q.Name, err)
		// The token may arrive a moment later (enrol writes the file first).
		// Forgetting the hash makes the next check try this queue again.
		r.upgradeMu.Lock()
		r.cfgHashSet = false
		r.upgradeMu.Unlock()
		return
	}
	r.qrs = append(r.qrs, qr)
	r.extraWG.Add(1)
	go func() {
		defer r.extraWG.Done()
		_ = qr.serve(ctx)
	}()
}

// applyConfigChange installs this queue's pending edit when it holds no
// run. It reports exit when the queue was removed and its loop should
// return. A failed apply leaves the pause set, so the queue does not claim
// on settings that have already been replaced.
func (qr *queueRunner) applyConfigChange() (bool, error) {
	if !qr.applying.CompareAndSwap(false, true) {
		return false, nil
	}
	defer qr.applying.Store(false)
	if !qr.claimsPaused.Load() || len(qr.inFlightRunIDs()) > 0 {
		return false, nil
	}
	qr.pendingMu.Lock()
	p := qr.pending
	qr.pending = nil
	qr.pendingMu.Unlock()
	if p == nil {
		qr.claimsPaused.Store(false)
		return false, nil
	}
	if p.remove {
		// Stay paused so this loop cannot claim on the way out. adopt
		// does not wait on a queue that has already been removed.
		qr.removed.Store(true)
		qr.claimsPaused.Store(true)
		qr.r.adoptConfigIfSettled()
		return true, nil
	}
	if qr.r.host == nil || qr.r.opts.Store == nil {
		qr.restorePending(p)
		return false, fmt.Errorf("queue %s cannot take the new settings in this process", qr.q.Name)
	}
	fresh, err := qr.r.newQueueRunnerFrom(p.cfg, p.q)
	if err != nil {
		qr.restorePending(p)
		return false, err
	}
	qr.q = fresh.q
	qr.mode = fresh.mode
	qr.host = fresh.host
	qr.mcp = fresh.mcp
	qr.parallel = fresh.parallel
	qr.workspace = fresh.workspace
	qr.elk = fresh.elk
	qr.elkToken = fresh.elkToken
	qr.bound = p.cfg
	qr.boundSet = true
	qr.claimsPaused.Store(false)
	qr.r.adoptConfigIfSettled()
	return false, nil
}

func (qr *queueRunner) restorePending(p *queuePending) {
	qr.pendingMu.Lock()
	if qr.pending == nil {
		qr.pending = p
	}
	qr.pendingMu.Unlock()
	qr.claimsPaused.Store(true)
}

func (qr *queueRunner) inFlightRunIDs() []string {
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if qr.claiming.Load() {
		add("claim-in-progress")
	}
	qr.telMu.Lock()
	add(qr.tel.runID)
	qr.telMu.Unlock()
	for _, d := range qr.drivingRuns() {
		add(d.runID)
	}
	qr.reviewMu.Lock()
	for id := range qr.reviewing {
		add(id)
	}
	qr.reviewMu.Unlock()
	sort.Strings(ids)
	return ids
}

// claimsHeld reports whether this queue is paused for a config edit.
// Untouched queues stay false, and beginClaim stays open for them.
func (qr *queueRunner) claimsHeld() bool {
	return qr.claimsPaused.Load()
}

// pendingQueueKeys is the queues the last config edit touched. Tests read it.
func (r *Runner) pendingQueueKeys() []string {
	r.qrsMu.Lock()
	defer r.qrsMu.Unlock()
	return append([]string(nil), r.pendingKeys...)
}
