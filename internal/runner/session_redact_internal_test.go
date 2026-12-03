package runner

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/config"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/runlog"
	"github.com/elk-work/rein/internal/secretenv"
)

// A parallel queue's reading describes a run a fork drives. The fork's
// secrets are its own: the queue's redactor does not know them, so the
// reading must pass through the fork's redactor too.
func TestSessionReadingRedactsWithTheParallelRunsOwnRedactor(t *testing.T) {
	r := testRunner(fullMachine())
	qr := testQueueRunner(r)
	qr.parallel = 2
	qr.redact.Store(secretenv.NewRedactor(map[string]string{"QUEUE_KEY": "queue-only-value"}))

	fork := &queueRunner{r: r, q: qr.q, workspace: qr.workspace, owner: qr, parallel: 1}
	fork.redact.Store(secretenv.NewRedactor(map[string]string{"FORK_KEY": "fork-only-value"}))
	fork.startRun("arun-fork")
	qr.drivingMu.Lock()
	qr.driving = append(qr.driving, drivenRun{runID: "arun-fork", since: time.Now(), fork: fork})
	qr.drivingMu.Unlock()

	r.sessions.add(&liveSession{
		runID: "arun-fork", queue: qr.r.opts.Config.QueueLabel(qr.q), started: time.Now(),
		sess:   &telemeterSession{tel: adapter.SessionTelemetry{Model: "model-fork-only-value"}},
		logf:   func(string, ...any) {},
		redact: fork.redact.Load(),
	})

	s := qr.sessionReading()
	if s.RunID != "arun-fork" {
		t.Fatalf("reading describes %q, want the fork's run", s.RunID)
	}
	if strings.Contains(s.Model, "fork-only-value") {
		t.Fatalf("the fork's secret reached the queue's reading: model = %q", s.Model)
	}
}

// A run back from Elk's review is driven by its own continuation, and the
// queue's newest session may be that one even when the queue itself is on
// another run: the session's own redactor still applies.
func TestSessionReadingRedactsAReviewContinuationsSession(t *testing.T) {
	r := testRunner(fullMachine())
	qr := testQueueRunner(r)
	qr.redact.Store(secretenv.NewRedactor(map[string]string{"QUEUE_KEY": "queue-only-value"}))
	qr.startRun("arun-current")

	review := secretenv.NewRedactor(map[string]string{"REVIEW_KEY": "review-only-value"})
	r.sessions.add(&liveSession{
		runID: "arun-reviewed", queue: qr.r.opts.Config.QueueLabel(qr.q), started: time.Now(),
		sess:   &telemeterSession{tel: adapter.SessionTelemetry{Model: "model-review-only-value"}},
		logf:   func(string, ...any) {},
		redact: review,
	})

	if s := qr.sessionReading(); strings.Contains(s.Model, "review-only-value") {
		t.Fatalf("the review run's secret reached the reading: model = %q", s.Model)
	}
}

// The model a session reported is kept for the idle beats after it, when
// the run's redactor is gone. It must be kept redacted.
func TestCachedModelIsRedactedBeforeTheRedactorClears(t *testing.T) {
	r := testRunner(fullMachine())
	qr := testQueueRunner(r)
	red := secretenv.NewRedactor(map[string]string{"RUN_KEY": "run-only-value"})
	qr.redact.Store(red)
	qr.startRun("arun-1")
	r.sessions.add(&liveSession{
		runID: "arun-1", queue: qr.r.opts.Config.QueueLabel(qr.q), started: time.Now(),
		sess:   &telemeterSession{tel: adapter.SessionTelemetry{Model: "model-run-only-value"}},
		logf:   func(string, ...any) {},
		redact: red,
	})
	if s := qr.sessionReading(); s.Model == "" || strings.Contains(s.Model, "run-only-value") {
		t.Fatalf("live reading model = %q", s.Model)
	}

	r.sessions.remove("arun-1")
	qr.redact.Store(nil)
	qr.endRun(runlog.StatusSubmitted)

	s := qr.sessionReading()
	if s.State != string(StateIdle) {
		t.Fatalf("state = %q, want idle", s.State)
	}
	if s.Model == "" {
		t.Fatal("idle reading lost the last model")
	}
	if strings.Contains(s.Model, "run-only-value") {
		t.Fatalf("idle reading carries the cached secret: model = %q", s.Model)
	}
}

// A review checkpoint's maps are keyed by vendor session ids; a key is text
// like any other and is redacted too.
func TestReviewCheckpointRedactsMapKeys(t *testing.T) {
	dir := t.TempDir()
	qr := &queueRunner{sessionCosts: map[string]float64{"session-key-only-value": 0.5}, r: &Runner{opts: Options{StateDir: dir}}}
	qr.redact.Store(secretenv.NewRedactor(map[string]string{"TEST": "key-only-value"}))
	c := reviewCont{round: 1, wo: &elk.WorkOrder{RunID: "run-keys"}, sessionID: "session-1"}
	if err := qr.saveReview(c); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(reviewFile(dir, "run-keys"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "key-only-value") {
		t.Fatalf("checkpoint carries a secret in a map key: %s", b)
	}
}

// redactStructured round-trips what Rein sends Elk through JSON. With a
// redactor that matches nothing, what comes back must be what went in.
func TestRedactStructuredKeepsEveryField(t *testing.T) {
	red := secretenv.NewRedactor(map[string]string{"K": "matches-nothing-here"})
	used := int64(7)
	in := &elk.SessionReading{State: "running", RunID: "arun-1", Model: "m", Effort: "high",
		ProgramVersion: "2.1.300", ContextUsedTokens: &used, Tokens: &elk.TokenReading{In: 1, Out: 2}}
	out := redactWith(red, in)
	if out == nil || out.RunID != in.RunID || out.Model != in.Model || out.Effort != in.Effort ||
		out.ContextUsedTokens == nil || *out.ContextUsedTokens != 7 || out.Tokens == nil || out.Tokens.Out != 2 {
		t.Fatalf("round trip changed the reading: %+v", out)
	}
	u := elk.Usage{CostUSD: 0.125, InputTokens: 3}
	if got := redactWith(red, u); got != u {
		t.Fatalf("round trip changed usage: %+v", got)
	}
}

// The app cannot give a key queue a variable that steers where Claude Code
// sends its requests; config.toml on the machine still can, and the person's
// own key mapping is kept.
func TestApplyElkSettingsKeepsAuthSteeringOffKeyQueues(t *testing.T) {
	cfg := settingsCfg(config.Queue{Auth: "api_key", Secrets: map[string]string{"ANTHROPIC_API_KEY": "my-key/rein"}})
	next, _, err := ApplyElkSettings(cfg, "Elk Scout", "mac-claude",
		elk.WorkerSettings{Secrets: []string{"ANTHROPIC_BASE_URL", "claude_code_use_bedrock", "POSTHOG_API_KEY"}})
	if err != nil {
		t.Fatal(err)
	}
	q, _ := next.QueueIn("Elk Scout", "mac-claude")
	if _, ok := q.Secrets["ANTHROPIC_BASE_URL"]; ok {
		t.Error("the app gave a key queue ANTHROPIC_BASE_URL")
	}
	if _, ok := q.Secrets["claude_code_use_bedrock"]; ok {
		t.Error("the app gave a key queue a Claude Code switch")
	}
	if q.Secrets["POSTHOG_API_KEY"] == "" || q.Secrets["ANTHROPIC_API_KEY"] != "my-key/rein" {
		t.Errorf("secrets = %v", q.Secrets)
	}

	login := settingsCfg(config.Queue{})
	next, _, err = ApplyElkSettings(login, "Elk Scout", "mac-claude",
		elk.WorkerSettings{Secrets: []string{"ANTHROPIC_BASE_URL"}})
	if err != nil {
		t.Fatal(err)
	}
	if q, _ := next.QueueIn("Elk Scout", "mac-claude"); q.Secrets["ANTHROPIC_BASE_URL"] == "" {
		t.Error("login queues changed: the app's choice was dropped")
	}
}

// A key queue has no plan window: an API rate limit must not hold it.
func TestKeyQueueTakesNoSubscriptionHold(t *testing.T) {
	r := testRunner(fullMachine())
	qr := testQueueRunner(r)
	qr.q.Auth = "api_key"
	qr.absorbRateLimit(&adapter.RateLimit{Status: "rejected", Exhausted: true, ExhaustedUntil: time.Now().Add(time.Hour), ResetsAt: time.Now().Add(time.Hour), SampledAt: time.Now()})
	if _, _, held := qr.holding(); held {
		t.Fatal("a key queue took a subscription hold")
	}
	qr.q.Auth = ""
	qr.absorbRateLimit(&adapter.RateLimit{Status: "rejected", Exhausted: true, ExhaustedUntil: time.Now().Add(time.Hour), ResetsAt: time.Now().Add(time.Hour), SampledAt: time.Now()})
	if _, _, held := qr.holding(); !held {
		t.Fatal("a login queue no longer takes the hold its window says")
	}
}
