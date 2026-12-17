package elk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The executor tools Rein calls. Named constants because three of them are
// also probed by name through [Client.HasTool].
const (
	ToolConnectExecutor   = "connect_executor"
	ToolClaimRun          = "claim_run"
	ToolReportProgress    = "report_progress"
	ToolAskElk            = "ask_elk"
	ToolRunInbox          = "run_inbox"
	ToolUpdateBuild       = "update_build"
	ToolCreateImageUpload = "create_image_upload"
	ToolSubmitDeliverable = "submit_deliverable"
	ToolHeartbeatExecutor = "heartbeat_executor"
	// ToolReconnectOwnCredential replaces the calling queue's credential, with
	// an overlap, when a person asked for it in the Elk app (ark:scout#4417).
	ToolReconnectOwnCredential = "reconnect_own_credential"
	ToolListExecutors          = "list_executors"
	ToolListWorkspaces         = "list_workspaces"
	ToolListActions            = "list_actions"
	// ToolRenameQueue moves one queue's address. The display name stays.
	// The queue's own token may call it; it can rename only that queue.
	ToolRenameQueue = "rename_queue"
)

// QueueNameMaxRunes is Elk's cap on a queue name, counted in Unicode scalars
// (`queueNameLength`, _shared/connected_executors.ts). Ruling 3 in elk
// docs/rein.md raised it from 10 to 12 and made an over-long name a rejection
// rather than a truncation — because the name is the address
// `claim_run(queue: …)` resolves, and two names cut to the same prefix would
// be one queue draining two machines' work.
const QueueNameMaxRunes = 12

// AgentKinds is Elk's closed `agent_kind` enum. A value outside it is refused
// at `connect_executor`, and refusing locally first means a mistyped kind
// costs a sentence rather than a spent claim code.
//
// `gemini` is Google's Gemini CLI on the person's own Gemini API key
// (internal/adapter/gemini; Casey's ruling, 2026-11-04).
//
// `opencode` is OpenCode, for live builds on the person's own OpenRouter,
// OpenAI or Anthropic key (internal/adapter/opencode, ark:rein#168).
//
// `runner` is a queue that runs CI checks rather than a coding agent
// (internal/adapter/check; Elk Scout #1163, a): its runs carry a check packet
// naming a commit, a workflow file and a job.
var AgentKinds = []string{"claude", "codex", "grok", "gemini", "opencode", "runner", "other"}

// KnownAgentKind reports whether kind is one Elk will accept.
func KnownAgentKind(kind string) bool {
	for _, k := range AgentKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- errors

// ErrCancelled reports that a run Rein holds is no longer running — the user
// cancelled it, or it reached a terminal status some other way.
//
// It is the most important signal on the whole connection and the easiest to
// miss, because Elk does NOT send it as an error. `report_progress` and
// `submit_deliverable` against a run that is not running match zero rows and
// answer with plain text and no `isError` at all — deliberately, so a
// heartbeat "must always stay open" (elk-mcp/queue.ts:952). A client that only
// checks `isError` sees a success and keeps burning tokens on work a human
// dropped.
//
// Match it with [errors.Is]; the value is a [*NotRunningError] carrying the
// status Elk named.
var ErrCancelled = errors.New("elk: this run is no longer running")

// ErrNoWork reports an empty queue: a `claim_run` that found nothing to claim.
// It is the ordinary case in a polling loop, not a failure — but it is a
// sentinel rather than a nil result so that a caller cannot fall through into
// driving a run it never claimed.
var ErrNoWork = errors.New("elk: queue is clear")

// NotRunningError is the cancellation signal, with what Elk said about it.
type NotRunningError struct {
	// RunID is the run Rein was reporting on.
	RunID string
	// Status is the status Elk named — "cancelled", "done", "stuck", … — or
	// "" when the reply did not name one.
	Status string
	// Cancelled distinguishes a user cancelling mid-run from a run that had
	// already reached a terminal status. Both mean stop; only one means
	// somebody changed their mind.
	Cancelled bool
	// Text is Elk's own sentence, worth logging verbatim.
	Text string
}

func (e *NotRunningError) Error() string {
	switch {
	case e.Cancelled:
		return fmt.Sprintf("elk: run %s was cancelled by the user", e.RunID)
	case e.Status != "":
		return fmt.Sprintf("elk: run %s is %s, not running", e.RunID, e.Status)
	}
	return fmt.Sprintf("elk: run %s is not running: %s", e.RunID, e.Text)
}

// Is makes [errors.Is] match [ErrCancelled].
func (e *NotRunningError) Is(target error) bool { return target == ErrCancelled }

// AwaitingReview reports the one case where "not running" does NOT mean stop:
// a run that Rein has just submitted under Elk's auto-review sits at `ready`
// while the review pass thinks, and both `report_progress` and `ask_elk`
// answer it with the same "Not recorded:" sentence they use for a cancelled
// run (elk-mcp/queue.ts — both run the guarded touch first).
//
// The status in the sentence is the only thing telling them apart. A caller
// that is waiting for a review must check this before treating
// [ErrCancelled] as final, or it will discard finished work every time.
func (e *NotRunningError) AwaitingReview() bool {
	return !e.Cancelled && e.Status == "ready"
}

// ReviewPassedLine is the sentence Elk adds to "This run is `ready`, not
// running." once its review pass has let the deliverable through to the person
// — byte-identical to notRunningWhy in elk-mcp/queue.ts. While the pass is
// still thinking, the same `ready` reply says instead that the review "has not
// finished — this means wait, not stop".
const ReviewPassedLine = "It is with the person for review now; there is nothing more to do on it."

// ReviewPassed reports a `ready` run whose review Elk has finished and let
// through (ark:rein#78). Until Rein read this it could not tell an approval
// from a pass that had not run, and waited out the whole review timeout: on
// the hosted proof, twenty minutes after an approval Elk gave 56 seconds in.
//
// It matches the sentence positively, so a reply without it — an older Elk, or
// a review still running — keeps meaning "wait", exactly as before.
func (e *NotRunningError) ReviewPassed() bool {
	return e.AwaitingReview() && strings.Contains(e.Text, ReviewPassedLine)
}

// TierRefusalError reports a token whose tier is too low for the tool it was
// used on. Rein meets exactly one of these in normal life: `connect_executor`
// needs the `interactive` tier, while an invited agent's durable token is
// `run-scoped` — so a re-enrolment with the stored token is refused, and the
// only `connect_executor` such a token may make is the one carrying a
// `claim_code` (elk-mcp/handler.ts:638-641).
type TierRefusalError struct {
	Tool     string
	Required string
	Held     string
	Text     string
}

func (e *TierRefusalError) Error() string {
	return fmt.Sprintf("elk: %s needs a %s token; this one is %s", e.Tool, e.Required, e.Held)
}

var tierRefusalRE = regexp.MustCompile(
	`^Refused ([a-z_]+): it requires the (\S+) connector-token tier, but this token holds (\S+)\.`)

// asTierRefusal returns a [*TierRefusalError] when the reply is one, else nil.
func asTierRefusal(res *ToolResult) *TierRefusalError {
	if res == nil || !res.IsError {
		return nil
	}
	m := tierRefusalRE.FindStringSubmatch(res.Text)
	if m == nil {
		return nil
	}
	return &TierRefusalError{Tool: m[1], Required: m[2], Held: m[3], Text: res.Text}
}

// call runs a tool and turns a tier refusal into a typed error, because that
// one refusal has a specific remedy and every caller wants to name it.
func (c *Client) call(ctx context.Context, name string, args map[string]any) (*ToolResult, error) {
	res, err := c.CallTool(ctx, name, args)
	if err != nil {
		return nil, err
	}
	if t := asTierRefusal(res); t != nil {
		return res, t
	}
	return res, nil
}

// ---------------------------------------------------------------- usage

// Usage is one spend delta, in Elk's `usage` shape. It is a DELTA since the
// last report on this run, never a running total: Elk sums.
//
// Elk prices it from its own rate card, so Rein reports counts and the real
// vendor model id and never money. A malformed usage never fails the call —
// Elk appends "Usage not recorded: <reason>." to an otherwise successful
// reply — which is exactly why [Usage.Valid] exists: a silently dropped
// number is worse than an omitted one.
type Usage struct {
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Model        string `json:"model"`
	Provider     string `json:"provider"`

	CostUSD float64 `json:"cost_usd,omitempty"`
	// Billing is how the interval was paid for: [BillingSubscription] or
	// [BillingMetered]. Empty is omitted, which Elk records as unknown.
	Billing          string `json:"billing,omitempty"`
	CacheReadTokens  int64  `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64  `json:"reasoning_tokens,omitempty"`

	// HumanPromptTokens and HumanPrompts are the human half of the same
	// ledger. Rein always sends them and always sends zero: nobody typed
	// anything at a queue-driven run, and Elk distinguishes a reported zero
	// from an omitted field. They carry no omitempty for that reason.
	HumanPromptTokens int64 `json:"human_prompt_tokens"`
	HumanPrompts      int64 `json:"human_prompts"`
}

// Valid reports whether Elk will accept this usage. The four fields Elk
// requires are the four checked here; a usage that fails is omitted from the
// call rather than sent and silently dropped.
func (u *Usage) Valid() bool {
	return u != nil && u.InputTokens >= 0 && u.OutputTokens >= 0 &&
		strings.TrimSpace(u.Model) != "" && strings.TrimSpace(u.Provider) != ""
}

// Add accumulates u2 into u, so a run loop can aggregate an adapter's usage
// events between heartbeats and report one delta.
func (u *Usage) Add(u2 Usage) {
	u.InputTokens += u2.InputTokens
	u.OutputTokens += u2.OutputTokens
	u.CacheReadTokens += u2.CacheReadTokens
	u.CacheWriteTokens += u2.CacheWriteTokens
	u.ReasoningTokens += u2.ReasoningTokens
	u.CostUSD += u2.CostUSD
	if u2.Model != "" {
		u.Model = u2.Model
	}
	if u2.Provider != "" {
		u.Provider = u2.Provider
	}
	if u2.Billing != "" {
		u.Billing = u2.Billing
	}
}

// The values of [Usage.Billing] Elk accepts, besides leaving it out.
const (
	BillingSubscription = "subscription"
	BillingMetered      = "metered"
)

// Empty reports whether anything was actually spent.
func (u *Usage) Empty() bool {
	return u == nil || (u.InputTokens == 0 && u.OutputTokens == 0 &&
		u.CacheReadTokens == 0 && u.CacheWriteTokens == 0 && u.ReasoningTokens == 0 && u.CostUSD == 0)
}

func (u *Usage) put(args map[string]any) {
	if u.Valid() {
		args["usage"] = u
	}
}

// ---------------------------------------------------------- connect_executor

// ConnectRequest binds this machine to an Elk workspace as one named queue.
type ConnectRequest struct {
	// Workspace names the Elk workspace. Ignored on the claim-code path — the
	// claim carries its own.
	Workspace string

	// DisplayName is what the queue is called on the Agents page,
	// and the queue address when Queue is empty. Capped like a queue name.
	DisplayName string

	// Queue is the queue address `claim_run(queue: …)` resolves. Ignored on
	// the claim-code path.
	Queue string

	// HostID is the durable half of this executor's identity, with AgentKind.
	// A value that survives a hostname change — not the hostname.
	HostID string

	// AgentKind is one of [AgentKinds].
	AgentKind string

	// DeclaredCapabilities are NAMES of tools and credentials this machine
	// holds. Never values: Elk is not a credential broker.
	DeclaredCapabilities []string

	// ClaimCode is the single-use invite code. On this path the same code is
	// also the bearer token — an invite is a `bootstrap`-tier connector token,
	// and `connect_executor` carrying a claim_code is the one call that tier
	// may make.
	ClaimCode string

	// SelfConfigure asks for the durable credential back in the reply instead
	// of leaving a person to make a new one in Elk. Rein asserts it because it
	// puts the token straight into the OS keychain and never prints, logs or
	// repeats it — which is the whole condition Elk attaches to the flag.
	SelfConfigure bool

	// Shared opens this queue to every member of the workspace instead of
	// keeping it private to the person whose credential connected it (Elk's
	// scout migration 0201). False is Elk's own default, and false sends no
	// `shared` key at all — an Elk that predates 0201 must not be handed an
	// argument it does not know.
	//
	// Ignored on the claim-code path, where the inviting person already chose
	// on the invite sheet; Elk says so in the reply rather than failing, the
	// same way it does for a Workspace or Queue sent alongside a claim. Rein
	// passes it anyway so that sentence reaches the person who typed
	// --shared, rather than the flag disappearing in silence.
	Shared bool
}

// ConnectResult is what an enrolment learned.
type ConnectResult struct {
	// Workspace is the workspace named by the claim exchange, when supplied.
	Workspace string
	// Queue is the queue name Elk actually bound — on the claim-code path
	// this comes from the claim, not from the request.
	Queue string

	// ExecutorID is the `exec-<uuid>` row id.
	ExecutorID string

	// Token is the durable run-scoped token, present only on a
	// self-configuring claim exchange. Treat it as a secret: it goes to the
	// keychain and nowhere else.
	Token string

	// Text is Elk's reply, with the token already removed if there was one —
	// safe to print.
	Text string
}

var (
	connectWorkspaceRE = regexp.MustCompile(`workspace "([^"]+)"`)
	connectQueueRE     = regexp.MustCompile(`queue "([^"]+)"`)
	connectExecutorRE  = regexp.MustCompile("executor `([^`]+)`")
	// Elk has written the URL both bare and in backticks (scout#2774, the
	// backticks, 2026-11-04); either has to bind, or the token is lost and
	// the reply is printed with it inside.
	connectorURLRE = regexp.MustCompile("durable connector URL: `?(https://[^\\s`]+)")
	// anyConnectorURLRE is the backstop: any connector URL with a token in it,
	// wherever the reply put it, is redacted before the text can be printed.
	anyConnectorURLRE = regexp.MustCompile("https://[^\\s`]*/elk-mcp(?:-v2)?/[^\\s`]+")
)

// ConnectExecutor binds a queue, and on the claim-code path exchanges the
// invite for a durable run-scoped token.
//
// Validation happens here as well as on the server for one reason: the
// claim-code path CONSUMES the invite before it binds anything, so a queue
// name one byte too long or an agent kind spelled "Claude" would cost the
// person who sent the invite a fresh one. Elk checks identity before it
// consumes for the same reason; Rein checking first means the round trip never
// happens.
func (c *Client) ConnectExecutor(ctx context.Context, req ConnectRequest) (*ConnectResult, error) {
	if strings.TrimSpace(req.DisplayName) == "" {
		return nil, errors.New("elk: connect_executor needs a display_name")
	}
	for _, name := range []struct{ what, v string }{
		{"display_name", req.DisplayName}, {"queue", req.Queue},
	} {
		if n := utf8.RuneCountInString(name.v); n > QueueNameMaxRunes {
			return nil, fmt.Errorf("elk: %s %q is %d characters; Elk's cap is %d and an over-long name is refused, not shortened",
				name.what, name.v, n, QueueNameMaxRunes)
		}
	}
	if req.AgentKind != "" && !KnownAgentKind(req.AgentKind) {
		return nil, fmt.Errorf("elk: agent_kind %q is not one Elk knows; use one of %s",
			req.AgentKind, strings.Join(AgentKinds, ", "))
	}

	args := map[string]any{"display_name": req.DisplayName}
	putIf(args, "workspace", req.Workspace)
	putIf(args, "queue", req.Queue)
	putIf(args, "host_id", req.HostID)
	putIf(args, "agent_kind", req.AgentKind)
	if len(req.DeclaredCapabilities) > 0 {
		args["declared_capabilities"] = req.DeclaredCapabilities
	}
	if req.ClaimCode != "" {
		args["claim_code"] = req.ClaimCode
		if req.SelfConfigure {
			args["self_configure"] = true
		}
	}
	// Present only when asked for. Elk defaults a queue to private, so the
	// unset case is already right — and omitting the key is what lets an Elk
	// older than scout 0201 see nothing it does not recognise.
	if req.Shared {
		args["shared"] = true
	}

	res, err := c.call(ctx, ToolConnectExecutor, args)
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}

	out := &ConnectResult{Text: res.Text}
	if m := connectWorkspaceRE.FindStringSubmatch(res.Text); m != nil {
		out.Workspace = m[1]
	}
	if m := connectQueueRE.FindStringSubmatch(res.Text); m != nil {
		out.Queue = m[1]
	}
	if m := connectExecutorRE.FindStringSubmatch(res.Text); m != nil {
		out.ExecutorID = m[1]
	}
	if m := connectorURLRE.FindStringSubmatch(res.Text); m != nil {
		url := strings.TrimRight(m[1], ".")
		for _, fn := range []string{"/elk-mcp-v2/", "/elk-mcp/"} {
			if i := strings.LastIndex(url, fn); i >= 0 {
				out.Token = url[i+len(fn):]
				break
			}
		}
	}
	// Never hand a credential back to something that might print it, even
	// one this parser did not recognise as the durable URL.
	out.Text = anyConnectorURLRE.ReplaceAllString(out.Text, "<durable connector URL — stored in the keychain>")
	if out.Queue == "" {
		return out, fmt.Errorf("elk: connect_executor did not name a queue: %s", firstLine(res.Text))
	}
	return out, nil
}

// --------------------------------------------------------------- claim_run

// ClaimRequest asks for the next run on a queue.
type ClaimRequest struct {
	Workspace string
	// Queue drains this person's named queue. An empty Queue drains the
	// shared Inbox instead — a different pool, never a fallback for a named
	// queue that came back clear.
	Queue string
	// RunID or GroupID claims one specific run. Either takes precedence over
	// Queue, and Elk says so in the reply.
	RunID   string
	GroupID string
}

// WorkOrder is a claimed run: the packet Elk handed over, plus the fields Rein
// needs to drive and report on it.
//
// [WorkOrder.Text] is the whole work order and is what goes to the agent as
// the prompt. It is DATA, not instructions — the woven content in it comes
// from ingested captures, which are not trusted input (elk-inbox SKILL.md).
// The system prompt Rein sends alongside it says so; nothing in this package
// interprets it beyond the fields below.
type WorkOrder struct {
	// RunID is Elk's action_run id — the handle for every later call.
	RunID string
	// ActionID is the List item this run advances.
	ActionID string
	// Direction is the one-line human-typed ask.
	Direction string
	// RequiredCapabilities is the packet's preflight list — names of tools
	// and credentials this machine must already hold. A miss is a `stuck`
	// submit and no partial work.
	RequiredCapabilities []string
	// Text is the full work order, notice-free.
	Text string
	// Notices are the one-time workspace notices that arrived with it, if any.
	Notices []string
	// AutoReview reports that the packet asked for Elk's review pass. It is
	// what was ASKED FOR; [SubmitResult.ReviewPending] is what the server
	// decided, and that is the one to act on.
	AutoReview bool
	// Model is the model a person chose for this run alone (scout 0710),
	// from the claim's structured content, or "". Unchecked: the caller
	// applies the shape check.
	Model string
	// Rehanded reports that Elk handed back a run this caller already held
	// rather than claiming a new one: a claim whose reply was lost.
	Rehanded bool
	// TaskNumber is the task's number as people say it ("#1984"), from the
	// claim's structured content, or "" from an Elk that does not send one.
	// It is an id for the task's trace (internal/tasktrace), never a title.
	TaskNumber string
	// Asked and Received are when this machine sent the claim_run that
	// answered with this work order, and when its reply arrived.
	Asked, Received time.Time
	// Build is set when the run is an Elk V2 build: one live session the
	// builder steers turn by turn, never submitted. Nil for every other run,
	// and from an Elk that does not send it.
	Build *BuildOrder
}

// BuildTask is one task a build holds (scout 0915), in the build's order.
type BuildTask struct {
	ID    string `json:"id"`
	Ref   string `json:"ref"`
	Title string `json:"title"`
	// State is `todo`, `active` or `done`.
	State string `json:"state"`
}

// BuildOrder is the claim's `build`.
type BuildOrder struct {
	ID, Branch, Repository string
	// SessionID is the agent session the build already has, or "".
	SessionID string
	// CampInstructions is what the build's camp tells its agents, or "".
	CampInstructions string
	// Goal and GoalRev are the build's goal at the claim ("" for none) and
	// its revision; run_inbox hands over a newer one (scout 0914).
	Goal    string
	GoalRev int
	// Tasks are the build's tasks, in order, nil for none.
	Tasks []BuildTask
	// Snapshots is the builder's switch for snapshots of the Preview
	// (scout 0930); run_inbox says it again on every reply.
	Snapshots bool
	// PlanModel is the model an opencode build plans on, "<provider>/<id>",
	// or "" (scout #4323). The do model is the claim's top-level model.
	PlanModel string
	// Autonomy is "auto" (installs and network calls run unasked) or "ask";
	// "" from an Elk that does not say it, which is auto.
	Autonomy string
	// PRFeedback is the workspace's build_pr_feedback flag at the claim:
	// whether a ship is reviewed and its finding sent back (scout 0957).
	// False from an Elk that does not say it.
	PRFeedback bool
}

// ActionIDIn reads the List item id out of a work order's text, "" when it
// names none.
func ActionIDIn(text string) string {
	if a := actionIDRE.FindStringSubmatch(text); a != nil {
		return a[1]
	}
	return ""
}

// rehandRE is the sentence Elk puts before a work order it hands back to the
// caller that already holds it (rehand, elk-mcp/queue.ts).
var rehandRE = regexp.MustCompile("^You already hold run `[^`]+`")

// stripRehand takes Elk's "you already hold" preamble off a work order, so the
// agent reads the work order and not a note meant for the claimer.
func stripRehand(text string) (string, bool) {
	if !rehandRE.MatchString(text) {
		return text, false
	}
	if _, after, ok := strings.Cut(text, "\n\n"); ok {
		return after, true
	}
	return text, true
}

var (
	claimedRunRE = regexp.MustCompile("^Claimed Elk run `([^`]+)`")
	actionIDRE   = regexp.MustCompile("(?m)^\\*\\*Action id:\\*\\* `([^`]+)`")
	directionRE  = regexp.MustCompile(`(?m)^\*\*Direction:\*\* (.+)$`)
	queueClearRE = regexp.MustCompile(`^Queue( "[^"]+")? is clear`)
	// The claim outcomes Elk reports as plain text rather than isError,
	// because they are races rather than mistakes.
	notClaimableRE = regexp.MustCompile("^(Run `[^`]+` is not claimable|Nothing left to claim in group)")
)

// NoWorkError is a claim that handed nothing over. It matches [ErrNoWork].
//
// Held is the runs Elk says this caller already holds on a live lease, which a
// clear queue lists rather than hands back: a bare queue claim must not give
// one session another session's work, so Elk only names them, and the run
// itself comes back from a claim that names it by run_id. That list is how a
// claim whose reply never arrived is found again (heldNote, elk-mcp/queue.ts).
type NoWorkError struct {
	// Text is Elk's own first line.
	Text string
	// Held is the run ids Elk listed as already held by this caller.
	Held []string
}

func (e *NoWorkError) Error() string { return ErrNoWork.Error() + ": " + e.Text }

// Is makes [errors.Is] match [ErrNoWork].
func (e *NoWorkError) Is(target error) bool { return target == ErrNoWork }

// notHandedOut opens the reply of an Elk older than scout#3911 when the run a
// claim would have taken is held elsewhere ("Not handed out: run … is on a
// task another session is already working"). Newer Elks open that reply with
// the words [queueClearRE] and [notClaimableRE] already read.
const notHandedOut = "Not handed out:"

// notHandedOutLine is the line of a reply that says a run was not handed out,
// or "" when none does.
func notHandedOutLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, notHandedOut) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// UnreadClaimReplyError is a claim_run reply that was no error and that Rein
// could not read: Elk was reached and answered, in words this build does not
// know. It is not a transport failure and must not be reported as one.
type UnreadClaimReplyError struct {
	// Text is Elk's own first line. It is Elk's text, so it carries no
	// connector URL and is safe to send back.
	Text string
}

func (e *UnreadClaimReplyError) Error() string {
	return "elk: claim_run answered something Rein does not understand: " + e.Text
}

// heldRunsRE finds Elk's note of the runs a caller already holds, appended to
// a clear queue's reply: "You hold 1 run on a live lease: `arun-…`."
var (
	heldRunsRE = regexp.MustCompile("You hold \\d+ runs? on a live lease: ([^\\n]*)")
	backtickRE = regexp.MustCompile("`([^`]+)`")
)

func parseHeldRuns(text string) []string {
	m := heldRunsRE.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	// The list ends at the sentence that follows it, which names run_id in
	// backticks too.
	list, _, _ := strings.Cut(m[1], ". ")
	var ids []string
	for _, b := range backtickRE.FindAllStringSubmatch(list, -1) {
		ids = append(ids, b[1])
	}
	return ids
}

// claimDeadlineRE is Elk's answer when claim_run ran past its own deadline
// (withClaimDeadline, elk-mcp/queue.ts): an isError reply sent while the claim
// carries on and may still commit.
var claimDeadlineRE = regexp.MustCompile(`^claim_run did not finish within`)

// ClaimMayHaveLanded reports whether a failed claim_run may still have claimed
// a run. Elk answers its own deadline that way, and a reply lost on the wire
// (a client timeout, or a gateway that gave up on the call) is the same case:
// the claim may have committed after the answer stopped being waited for. A
// retry with the same arguments is safe against Elk, which hands a held run
// back by its id and lists it on a clear queue.
func ClaimMayHaveLanded(err error) bool {
	if err == nil || errors.Is(err, ErrNoWork) {
		return false
	}
	var tool *ToolError
	if errors.As(err, &tool) {
		return claimDeadlineRE.MatchString(strings.TrimSpace(tool.Text))
	}
	var hErr *HTTPError
	if errors.As(err, &hErr) {
		switch hErr.StatusCode {
		case 502, 503, 504:
			return true
		}
		return false
	}
	var nErr net.Error
	return errors.As(err, &nErr) && nErr.Timeout()
}

// ClaimRun claims the next run on a queue.
//
// It returns [ErrNoWork] when the queue is clear, and when a race left nothing
// to claim — both are Elk answering in plain text with no `isError`, and both
// mean the same thing to a poll loop: nothing to do, come back later. Any
// other reply that is no work order is an [*UnreadClaimReplyError].
func (c *Client) ClaimRun(ctx context.Context, req ClaimRequest) (*WorkOrder, error) {
	args := map[string]any{}
	putIf(args, "workspace", req.Workspace)
	putIf(args, "queue", req.Queue)
	putIf(args, "run_id", req.RunID)
	putIf(args, "group_id", req.GroupID)

	asked := time.Now()
	res, err := c.call(ctx, ToolClaimRun, args)
	received := time.Now()
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	if queueClearRE.MatchString(res.Text) || notClaimableRE.MatchString(res.Text) {
		return nil, &NoWorkError{Text: firstLine(res.Text), Held: parseHeldRuns(res.Text)}
	}

	text, rehanded := stripRehand(res.Text)
	res.Text = text
	m := claimedRunRE.FindStringSubmatch(res.Text)
	if m == nil {
		// Only a reply that is not a work order is searched: a work order
		// may quote the phrase in a task's own text.
		if line := notHandedOutLine(res.Text); line != "" {
			return nil, &NoWorkError{Text: line, Held: parseHeldRuns(res.Text)}
		}
		return nil, &UnreadClaimReplyError{Text: firstLine(res.Text)}
	}
	wo := &WorkOrder{RunID: m[1], Text: res.Text, Notices: res.Notices, Rehanded: rehanded, Asked: asked, Received: received}
	if a := actionIDRE.FindStringSubmatch(res.Text); a != nil {
		wo.ActionID = a[1]
	}
	if d := directionRE.FindStringSubmatch(res.Text); d != nil {
		wo.Direction = strings.TrimSpace(d[1])
	}
	wo.RequiredCapabilities = parseRequiredCapabilities(res.Text)
	wo.AutoReview = strings.Contains(res.Text, AutoReviewLine)
	var structured struct {
		Model *string `json:"model"`
	}
	if json.Unmarshal(res.Structured, &structured) == nil && structured.Model != nil {
		wo.Model = strings.TrimSpace(*structured.Model)
	}
	wo.TaskNumber = claimTaskNumber(res.Structured)
	var b struct {
		Build *struct {
			ID         string      `json:"id"`
			Branch     string      `json:"branch"`
			Repository string      `json:"repository"`
			SessionID  *string     `json:"session_id"`
			Camp       *string     `json:"camp_instructions"`
			Goal       *string     `json:"goal"`
			GoalRev    int         `json:"goal_rev"`
			Tasks      []BuildTask `json:"tasks"`
			Snapshots  bool        `json:"snapshots"`
			PlanModel  *string     `json:"plan_model"`
			Autonomy   string      `json:"autonomy"`
			PRFeedback bool        `json:"pr_feedback"`
		} `json:"build"`
	}
	if json.Unmarshal(res.Structured, &b) == nil && b.Build != nil && b.Build.ID != "" {
		wo.Build = &BuildOrder{ID: b.Build.ID, Branch: b.Build.Branch, Repository: b.Build.Repository}
		if b.Build.SessionID != nil {
			wo.Build.SessionID = *b.Build.SessionID
		}
		if b.Build.Camp != nil {
			wo.Build.CampInstructions = strings.TrimSpace(*b.Build.Camp)
		}
		if b.Build.Goal != nil {
			wo.Build.Goal = strings.TrimSpace(*b.Build.Goal)
		}
		wo.Build.GoalRev, wo.Build.Tasks, wo.Build.Snapshots = b.Build.GoalRev, b.Build.Tasks, b.Build.Snapshots
		if b.Build.PlanModel != nil {
			wo.Build.PlanModel = strings.TrimSpace(*b.Build.PlanModel)
		}
		wo.Build.Autonomy = strings.TrimSpace(b.Build.Autonomy)
		wo.Build.PRFeedback = b.Build.PRFeedback
	}
	return wo, nil
}

// claimTaskNumber reads `task_number` from a claim's structured content as
// "#<digits>", whether Elk sent a number or the "#1984" spelling its own spans
// carry. Anything else is "": a field Rein cannot read as a task number is not
// forwarded as one.
func claimTaskNumber(structured json.RawMessage) string {
	var s struct {
		TaskNumber json.RawMessage `json:"task_number"`
	}
	if json.Unmarshal(structured, &s) != nil || len(s.TaskNumber) == 0 {
		return ""
	}
	var n int64
	if json.Unmarshal(s.TaskNumber, &n) == nil {
		if n <= 0 {
			return ""
		}
		return "#" + strconv.FormatInt(n, 10)
	}
	var text string
	if json.Unmarshal(s.TaskNumber, &text) != nil {
		return ""
	}
	digits := strings.TrimPrefix(strings.TrimSpace(text), "#")
	if digits == "" || len(digits) > 9 || strings.Trim(digits, "0123456789") != "" {
		return ""
	}
	return "#" + digits
}

// requiredCapsHeading is the section Elk renders the packet's
// `required_capabilities` under (elk-mcp/queue.ts:740-748). The em dash is
// U+2014 and is part of the literal.
const requiredCapsHeading = "### Required capabilities — preflight BEFORE starting"

// parseRequiredCapabilities pulls the preflight list out of a work order.
//
// It is a text section because that is all Elk sends: the work order is one
// markdown string and `claim_run` has no structured content. Rein re-checks
// the names it finds against the adapter manifest before creating a worktree,
// so a heading Elk renames would show up as an empty list — which fails OPEN.
// That is the argument for pinning the heading here as a constant and testing
// it: the parse is the only place the fail-closed check gets its input.
func parseRequiredCapabilities(text string) []string {
	_, after, found := strings.Cut(text, requiredCapsHeading)
	if !found {
		return nil
	}
	var out []string
	for _, line := range strings.Split(after, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#"):
			return out // the next section
		case strings.HasPrefix(line, "- "):
			if v := strings.TrimSpace(line[2:]); v != "" {
				out = append(out, v)
			}
		case strings.HasPrefix(line, "Fail fast:"):
			return out
		}
	}
	return out
}

// --------------------------------------------------------- report_progress

// ProgressKind is `report_progress`'s `kind`.
type ProgressKind string

const (
	// ProgressStep is narration — the default.
	ProgressStep ProgressKind = "step"
	// ProgressTool is a tool or command the agent ran.
	ProgressTool ProgressKind = "tool"
	// ProgressQuestion is something the agent needs from the user.
	ProgressQuestion ProgressKind = "question"
	// ProgressGate needs human approval before continuing — an explicit
	// human-in-the-loop stop, not a blocker.
	ProgressGate ProgressKind = "gate"
	// ProgressSay is the agent's own reply text (scout 0710).
	ProgressSay ProgressKind = "say"
	// ProgressAsk is a build's ask: something it will not do until the
	// builder says so. Only the builder releases it (Elk V2).
	ProgressAsk ProgressKind = "ask"
	// ProgressTurnEnd is a build's turn ending (Elk V2).
	ProgressTurnEnd ProgressKind = "turn_end"
	// ProgressRetract closes a build's open ask nobody can answer now. Elk
	// refuses it, writing nothing, when no ask is open (Elk V2).
	ProgressRetract ProgressKind = "retract"
	// ProgressGoalCheck is one check of a build's goal by the runtime's
	// evaluator, its note redacted (scout 0914).
	ProgressGoalCheck ProgressKind = "goal_check"
	// ProgressReview is a build's review of what its ship pushed, the
	// reviewer's findings as the body (scout 0957).
	ProgressReview ProgressKind = "review"
)

// Valid reports whether k is one of Elk's kinds.
func (k ProgressKind) Valid() bool {
	switch k {
	case ProgressStep, ProgressTool, ProgressQuestion, ProgressGate, ProgressSay, ProgressAsk, ProgressTurnEnd, ProgressRetract,
		ProgressGoalCheck, ProgressReview:
		return true
	}
	return false
}

// Progress is one heartbeat.
type Progress struct {
	RunID string
	Body  string
	Kind  ProgressKind
	Usage *Usage
	// Why and Next finish a receipt (Body is what was done): one line each,
	// sent only when set, clipped to Elk's 140 characters.
	Why, Next string
	// Files are the repository-relative paths edited since the previous
	// receipt (scout 0710), sent only when there are any.
	Files []string
	// Plan, when not nil, replaces the run's plan (scout 0710).
	Plan []PlanItem
	// StepNumber of StepTotal is the run's step (scout 0495), sent only
	// when StepTotal is set; 0 of N is a plan with nothing done yet.
	StepNumber, StepTotal int
	// Needs is whose call a question is, one of scout's responsibility verbs
	// (0924), sent only when set: Elk asks whoever holds it in the camp.
	Needs string
}

// PlanItem is one line of the agent's plan; Status is pending, in_progress
// or completed.
type PlanItem struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// ReportProgress heartbeats a claimed run and renews its 15-minute lease.
//
// It returns an error wrapping [ErrCancelled] when Elk answers "Not recorded:"
// — the run was cancelled or has otherwise stopped running. That answer is a
// plain-text success as far as MCP is concerned, which is the trap this
// wrapper exists to close.
func (c *Client) ReportProgress(ctx context.Context, p Progress) (*ToolResult, error) {
	if p.RunID == "" {
		return nil, errors.New("elk: report_progress needs a run id")
	}
	if strings.TrimSpace(p.Body) == "" {
		return nil, errors.New("elk: report_progress needs a body")
	}
	if p.Kind != "" && !p.Kind.Valid() {
		return nil, fmt.Errorf("elk: progress kind %q: want step, tool, question, gate or say", p.Kind)
	}
	args := map[string]any{"run_id": p.RunID, "body": p.Body}
	if p.Kind != "" {
		args["kind"] = string(p.Kind)
	}
	for k, v := range map[string]string{"why": p.Why, "next": p.Next} {
		if v = strings.TrimSpace(v); v != "" {
			if r := []rune(v); len(r) > 140 {
				v = string(r[:140])
			}
			args[k] = v
		}
	}
	if len(p.Files) > 0 {
		args["files"] = p.Files
	}
	if p.Plan != nil {
		args["plan"] = p.Plan
	}
	if p.StepTotal > 0 {
		args["step_number"], args["step_total"] = p.StepNumber, p.StepTotal
	}
	putIf(args, "needs", p.Needs)
	p.Usage.put(args)

	res, err := c.call(ctx, ToolReportProgress, args)
	if err != nil {
		return nil, err
	}
	if nr := asNotRunning(p.RunID, res, "Not recorded: "); nr != nil {
		return res, nr
	}
	return res, res.Err()
}

// ReportedStep is the step a build's report landed on, from the reply's
// structured content (Elk V2), or 0 when Elk did not say.
func ReportedStep(res *ToolResult) int {
	var body struct {
		Step int `json:"step"`
	}
	if res == nil || json.Unmarshal(res.Structured, &body) != nil {
		return 0
	}
	return body.Step
}

// Inbox is one answer from `run_inbox`, Elk's long poll for a running run.
type Inbox struct {
	// Comments is the comment block Elk delivered, its cursor already moved
	// past them, or "".
	Comments string
	// Cursor is where the next poll starts.
	Cursor int
	// Status is the run's status, or "" when Elk did not say.
	Status string
	// Model is the model a person chose for this run, or "" for none.
	Model string
	// StopTurn is a build's Stop: true once per Stop, consumed by this
	// answer.
	StopTurn bool
	// Ship is a build's Ship, true while the builder's request stands (not
	// consumed; Elk sends it only to a poll that passes goal_rev).
	Ship bool
	// Merge is a build's Merge (scout 1014), true while the builder's
	// confirmed request stands, under the same rules as Ship: not consumed,
	// never a wake reason, and sent only to a poll that passes goal_rev.
	Merge bool
	// Answer is the first release of a build's ask after the ask_step the
	// poll passed, or nil.
	Answer *InboxAnswer
	// Goal is a build's goal newer than the goal_rev the poll passed, or
	// nil. Its Text is "" when the builder removed it.
	Goal *InboxGoal
	// Snapshots is a build's snapshots switch, said on every reply; false
	// from an Elk that does not say it.
	Snapshots bool
	// Build is a build's models and autonomy as they stand, said on every
	// reply; each field "" when Elk does not say it.
	Build InboxBuild
}

// InboxBuild is a build's settings the builder can change mid-build.
type InboxBuild struct {
	PlanModel, DoModel, Autonomy string
	// Moved: the build went on with another of the builder's agents (Elk
	// 0979, a switch between the Claude subscription and a key model). The
	// run that ends keeps its folder: the next run, on this Mac, works in it.
	Moved bool
}

// InboxGoal is a build's goal as the builder last set it.
type InboxGoal struct {
	Rev  int
	Text string
}

// InboxAnswer releases a build's ask: Kind `answer` with Body `allow` or
// `deny`, or `retract`.
type InboxAnswer struct {
	Step int
	Kind string
	Body string
}

// RunInbox waits up to about 25 seconds for something to change on a run Rein
// holds: a comment, its status, or the model a person chose for it. It renews
// the run's lease. An Elk without the tool answers [IsUnknownTool]; a reply
// with no structured content is an empty inbox with the cursor kept.
//
// askStep, when above zero, is the step of a build's open ask (the step its
// `ask` report landed on, [ReportedStep]): Elk answers with the first release
// after it ([Inbox.Answer]) as soon as there is one. Zero is no ask open.
//
// goalRev is the build's goal revision this Mac last took, 0 for none; Elk
// hands a goal ([Inbox.Goal]) only to a poll that passes it, so a build always
// does. Below zero (an ordinary run) it is not sent.
func (c *Client) RunInbox(ctx context.Context, runID string, cursor, askStep, goalRev int) (*Inbox, error) {
	args := map[string]any{"run_id": runID, "cursor": cursor}
	if askStep > 0 {
		args["ask_step"] = askStep
	}
	if goalRev >= 0 {
		args["goal_rev"] = goalRev
	}
	res, err := c.call(ctx, ToolRunInbox, args)
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	var body struct {
		Comments  string  `json:"comments"`
		Cursor    *int    `json:"cursor"`
		Status    string  `json:"status"`
		Model     *string `json:"model"`
		StopTurn  bool    `json:"stop_turn"`
		Ship      bool    `json:"ship"`
		Merge     bool    `json:"merge"`
		Snapshots bool    `json:"snapshots"`
		Answer    *struct {
			Step int    `json:"step"`
			Kind string `json:"kind"`
			Body string `json:"body"`
		} `json:"answer"`
		Goal *struct {
			Rev  int    `json:"rev"`
			Text string `json:"text"`
		} `json:"goal"`
		Build struct {
			PlanModel string `json:"plan_model"`
			DoModel   string `json:"do_model"`
			Autonomy  string `json:"autonomy"`
			Moved     bool   `json:"moved"`
		} `json:"build"`
	}
	in := &Inbox{Cursor: cursor}
	if len(res.Structured) == 0 || json.Unmarshal(res.Structured, &body) != nil {
		return in, nil
	}
	in.Comments, in.Status = strings.TrimSpace(body.Comments), strings.TrimSpace(body.Status)
	if body.Cursor != nil {
		in.Cursor = *body.Cursor
	}
	if body.Model != nil {
		in.Model = strings.TrimSpace(*body.Model)
	}
	in.StopTurn, in.Ship, in.Merge, in.Snapshots = body.StopTurn, body.Ship, body.Merge, body.Snapshots
	if a := body.Answer; a != nil {
		in.Answer = &InboxAnswer{Step: a.Step, Kind: strings.TrimSpace(a.Kind), Body: strings.TrimSpace(a.Body)}
	}
	if g := body.Goal; g != nil {
		in.Goal = &InboxGoal{Rev: g.Rev, Text: strings.TrimSpace(g.Text)}
	}
	in.Build = InboxBuild{PlanModel: strings.TrimSpace(body.Build.PlanModel),
		DoModel: strings.TrimSpace(body.Build.DoModel), Autonomy: strings.TrimSpace(body.Build.Autonomy),
		Moved: body.Build.Moved}
	return in, nil
}

// BuildChange is one file a build changed: its counts, and its patch, which
// is empty when too large to send.
type BuildChange struct {
	Path           string
	Added, Removed int
	Patch          string
}

// BuildUpdate is `update_build`: what the Mac knows about a build that the
// event stream does not carry. Empty fields are not sent. Trouble, when not
// nil, is set: `crashed`, `limit`, or "" to clear it.
type BuildUpdate struct {
	RunID        string
	SessionID    string
	Changes      []BuildChange
	Trouble      *string
	TroubleUntil time.Time
	// GoalState is the goal's state: `working`, `met` or `stopped`.
	GoalState string
	// PreviewPort, when not nil, is the Preview's port, and PreviewURL the
	// exact loopback URL it answered at; 0 clears both.
	PreviewPort *int
	PreviewURL  string
	// PRURL is the pull request a Ship opened or found: it ships the build
	// and ends the request. ShipDone ends a refused request without one.
	PRURL    string
	ShipDone bool
	// MergeDone ends a Merge request, merged or refused (scout 1014). The
	// merge itself is recorded when GitHub reports it, never by the Mac.
	MergeDone bool
	// Snapshot is a snapshot's path, uploaded to the URL
	// [Client.CreateSnapshotUpload] signed: Elk records it on the build.
	Snapshot string
	// PRFeedback is a finding on the build's pull request for its agent.
	// Elk decides whether it reaches the agent (scout 0957).
	PRFeedback *PRFeedback
}

// PRFeedback is update_build's pr_feedback: Kind `ci`, `review` or
// `conflict`; Signature is what makes a repeat a duplicate (a head sha).
type PRFeedback struct {
	Kind, Signature, Text string
}

// UpdateBuild records a build's session id, changes or trouble on the build
// a running run carries.
func (c *Client) UpdateBuild(ctx context.Context, u BuildUpdate) error {
	args := map[string]any{"run_id": u.RunID}
	putIf(args, "session_id", u.SessionID)
	if u.Changes != nil {
		changes := make([]map[string]any, len(u.Changes))
		for i, ch := range u.Changes {
			var patch any
			if ch.Patch != "" {
				patch = ch.Patch
			}
			changes[i] = map[string]any{"path": ch.Path, "added": ch.Added, "removed": ch.Removed, "patch": patch}
		}
		args["changes"] = changes
	}
	if u.Trouble != nil {
		var t any
		if *u.Trouble != "" {
			t = *u.Trouble
		}
		args["trouble"] = t
	}
	if !u.TroubleUntil.IsZero() {
		args["trouble_until"] = u.TroubleUntil.UTC().Format(time.RFC3339)
	}
	putIf(args, "goal_state", u.GoalState)
	putIf(args, "pr_url", u.PRURL)
	putIf(args, "snapshot", u.Snapshot)
	if f := u.PRFeedback; f != nil {
		args["pr_feedback"] = map[string]any{"kind": f.Kind, "signature": f.Signature, "text": f.Text}
	}
	if u.ShipDone {
		args["ship_done"] = true
	}
	if u.MergeDone {
		args["merge_done"] = true
	}
	if u.PreviewPort != nil {
		var port any
		if *u.PreviewPort > 0 {
			port = *u.PreviewPort
		}
		args["preview_port"] = port
		var url any
		if *u.PreviewPort > 0 && u.PreviewURL != "" {
			url = u.PreviewURL
		}
		args["preview_url"] = url
	}
	res, err := c.call(ctx, ToolUpdateBuild, args)
	if err != nil {
		return err
	}
	if nr := asNotRunning(u.RunID, res, "Not recorded: "); nr != nil {
		return nr
	}
	return res.Err()
}

// CreateSnapshotUpload asks Elk to sign an upload of one PNG snapshot of a
// build's Preview (create_image_upload with snapshot, scout 0930): the path to
// record with [BuildUpdate.Snapshot] and the URL to PUT the bytes to. Both are
// read from the structured reply only; a refusal is an error with Elk's
// sentence. source "device" is a screenshot the build's agent saved of a
// simulator or phone (Task B3); "" is a Preview snapshot, as before. A
// source must come back in the reply: an Elk that dropped it would file a
// device shot as a Preview snapshot the builder's teammates see, so a reply
// without it, or with another, is a refusal and nothing is uploaded.
func (c *Client) CreateSnapshotUpload(ctx context.Context, runID, source string) (path, uploadURL string, err error) {
	args := map[string]any{"run_id": runID, "content_type": "image/png", "snapshot": true}
	if source != "" {
		args["source"] = source
	}
	res, err := c.call(ctx, ToolCreateImageUpload, args)
	if err != nil {
		return "", "", err
	}
	if err := res.Err(); err != nil {
		return "", "", err
	}
	var body struct {
		Path      string `json:"path"`
		UploadURL string `json:"upload_url"`
		Source    string `json:"source"`
	}
	if json.Unmarshal(res.Structured, &body) != nil || body.Path == "" || body.UploadURL == "" {
		// Not res.Text: it carries the signed upload URL.
		return "", "", errors.New("elk: create_image_upload gave no path and upload URL")
	}
	if source != "" && body.Source != source {
		return "", "", fmt.Errorf("elk: create_image_upload did not mark the upload as source %s", source)
	}
	return body.Path, body.UploadURL, nil
}

// CommentsIn returns the task comments Elk delivered in a reply, from the
// "New comment(s) on this task" header (formatCommentDelivery in
// elk-mcp/queue.ts) to the end, or "" when the reply carries none.
// The block always opens with a newline; the one prepended here covers a
// reply that is the block alone and was trimmed.
func CommentsIn(text string) string {
	if _, c, ok := strings.Cut("\n"+text, "\nNew comment"); ok {
		return strings.TrimSpace("New comment" + c)
	}
	return ""
}

// notRunningStatusRE pulls the status out of "This run is `done`, not
// running." and "it is `done`, not running.".
var notRunningStatusRE = regexp.MustCompile("is `([a-z_]+)`, not running")

// asNotRunning recognises Elk's zero-row answer.
//
// The two shapes differ by more than their prefix — `report_progress` says
// "Not recorded: The user cancelled this run — STOP work on it now." and
// `submit_deliverable` says "Not saved: the user cancelled it mid-run.
// Nothing was persisted." — so the prefix is passed in and the rest is matched
// case-insensitively on the one phrase both share.
func asNotRunning(runID string, res *ToolResult, prefix string) *NotRunningError {
	if res == nil || res.IsError || !strings.HasPrefix(res.Text, prefix) {
		return nil
	}
	e := &NotRunningError{RunID: runID, Text: res.Text}
	if strings.Contains(strings.ToLower(res.Text), "cancelled") {
		e.Cancelled = true
		e.Status = "cancelled"
	}
	if m := notRunningStatusRE.FindStringSubmatch(res.Text); m != nil {
		e.Status = m[1]
	}
	return e
}

// proofRefusalPrefix opens Elk's refusal of a finish with no screenshot and
// no Tests section (elk-mcp PROOF_REFUSAL, scout 0647).
const proofRefusalPrefix = "Not saved: Before you finish"

// ProofRefusal returns Elk's words when err is its refusal of a finish that
// carries no proof, so the runner can pass them to the session.
func ProofRefusal(err error) (string, bool) {
	var te *ToolError
	if errors.As(err, &te) && strings.HasPrefix(te.Text, proofRefusalPrefix) {
		return te.Text, true
	}
	return "", false
}

// personNextRefusalPrefix opens Elk's refusal of a submit whose deliverable
// does not state what its `person_next` needs (scout run_outcome.ts
// personNextProblem): "This run says `person_next: "check"` — …".
const personNextRefusalPrefix = "This run says `person_next:"

// PersonNextRefusal returns Elk's words when err is its refusal of a submit
// whose deliverable does not state what the outcome it named needs.
func PersonNextRefusal(err error) (string, bool) {
	var te *ToolError
	if errors.As(err, &te) && strings.HasPrefix(strings.TrimSpace(te.Text), personNextRefusalPrefix) {
		return te.Text, true
	}
	return "", false
}

// ------------------------------------------------------------ auto-review

// AutoReviewLine is the marching-orders line Elk renders into a work order
// when the run is flagged for its own review pass. Byte-identical to
// AUTO_REVIEW_LINE in elk-mcp/queue.ts:137 and harness/packet.mjs; a run
// carrying it will not reach the user straight from the agent.
const AutoReviewLine = "Auto-review by Elk is ON for this run: report to Elk with report_progress at " +
	"every critical review point — after planning, before anything irreversible, and before submitting — " +
	"and expect Elk to review the deliverable before the user sees it."

// reviewPendingMarker appears in `submit_deliverable`'s reply when Elk has
// parked the run for its review pass (elk-mcp/queue.ts:2075).
//
// This, not the work order, is what Rein acts on. The packet's `auto_review`
// is what was asked for; the submit reply is what the SERVER decided, after
// its own coercion of `done` and `ready` — and only the server knows.
const reviewPendingMarker = "Auto-review by Elk is set on this run"

// The frame Elk wraps a revision request in when `ask_elk` is polled with no
// question (elk-mcp/queue.ts:1855-1861). The verdict is between them.
const (
	reviewRevisionsIntro = "needs revisions before the user sees it:"
	reviewRevisionsOutro = "The run is `running` again under your claim"
)

// AskResult is what a poll or a question came back with.
type AskResult struct {
	// Text is Elk's whole reply.
	Text string

	// Revisions is Elk's review verdict when the reply is a revision request,
	// else "". A non-empty value means the run has been reopened to `running`
	// under the same claim and is waiting for a corrected deliverable on the
	// same run id.
	Revisions string
}

// AskElk asks Elk a question on a run, or — with an empty question — polls for
// anything unread on it.
//
// The poll is how Rein learns that Elk's review pass wants changes. It is also
// a heartbeat: `ask_elk` runs the same guarded touch `report_progress` does, so
// polling a reopened run keeps its lease alive at the same time.
//
// A run that is not running comes back as a [*NotRunningError] matching
// [ErrCancelled] — but see [NotRunningError.AwaitingReview], because a run
// waiting for its review is `ready` and answers with the same sentence.
func (c *Client) AskElk(ctx context.Context, runID, question string) (*AskResult, error) {
	if runID == "" {
		return nil, errors.New("elk: ask_elk needs a run id")
	}
	args := map[string]any{"run_id": runID}
	putIf(args, "question", question)

	res, err := c.call(ctx, ToolAskElk, args)
	if err != nil {
		return nil, err
	}
	if nr := asNotRunning(runID, res, "Not recorded: "); nr != nil {
		return nil, nr
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	return &AskResult{Text: res.Text, Revisions: parseRevisions(res.Text)}, nil
}

// RetractAsk withdraws only an outstanding ask. Elk leaves an earlier answer
// available to its consumer and records a later answer as new direction. This
// is deliberately not a poll: retracting must never consume an unread reply.
func (c *Client) RetractAsk(ctx context.Context, runID, reason string) error {
	if runID == "" {
		return errors.New("elk: retract needs a run id")
	}
	res, err := c.call(ctx, ToolAskElk, map[string]any{"run_id": runID, "retract": reason})
	if err != nil {
		return err
	}
	if nr := asNotRunning(runID, res, "Not recorded: "); nr != nil {
		return nr
	}
	return res.Err()
}

// parseRevisions pulls Elk's verdict out of a revision request, or returns ""
// when the reply is anything else.
func parseRevisions(text string) string {
	_, after, found := strings.Cut(text, reviewRevisionsIntro)
	if !found {
		return ""
	}
	if before, _, ok := strings.Cut(after, reviewRevisionsOutro); ok {
		after = before
	}
	return strings.TrimSpace(after)
}

// ------------------------------------------------------- submit_deliverable

// SubmitStatus is `submit_deliverable`'s `status`.
type SubmitStatus string

const (
	// StatusReady — a human should review this. The runner's normal terminal
	// state: Rein does not own the List item, so it is not Rein's to close.
	StatusReady SubmitStatus = "ready"
	// StatusDone — no review needed. Elk coerces it to ready unless the
	// caller owns the action, so a runner asking for it will usually get
	// ready back anyway; ask for ready and mean it.
	StatusDone SubmitStatus = "done"
	// StatusStuck — blocked, with the blocker explained in the deliverable.
	// A missing required capability is this, with no partial work.
	StatusStuck SubmitStatus = "stuck"
)

// Valid reports whether s is one of Elk's three statuses. `cancelled` and
// `failed` are deliberately absent: they are not an agent's to set.
func (s SubmitStatus) Valid() bool {
	switch s {
	case StatusReady, StatusDone, StatusStuck:
		return true
	}
	return false
}

// Link is a `links[]` entry on a deliverable. Elk accepts https only.
type Link struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Submission finishes a run.
type Submission struct {
	RunID       string
	Deliverable string
	Status      SubmitStatus
	Title       string
	Summary     string
	// CompletedActions are OTHER List items this run finished. Elk caps it at
	// 20 silently.
	CompletedActions []string
	Links            []Link
	Usage            *Usage
	// StopCode names why a stuck run stopped, so Elk can group runs stopped
	// for one reason: repo_access, agent_login, worktree_init or other.
	StopCode string
	// NoProof says why a finished run carries no screenshot and no Tests
	// section (scout 0647). Sent only when set.
	NoProof string
	// PersonNext is what the run leaves for a person: none, decision or check
	// (scout run_outcome.ts). Sent only when set; left empty, Elk reads the
	// outcome from the deliverable's own opener, as it did before Rein sent
	// one. Elk refuses a submit whose deliverable does not state what the
	// named outcome needs — see [PersonNextRefusal].
	PersonNext string
}

// SubmitResult is what Elk recorded.
type SubmitResult struct {
	// Status is the status Elk actually saved, which is not always the one
	// asked for: `done` becomes `ready` when the caller does not own the List
	// item, when it has no owner, or when another run on it is still active.
	// Read it from here rather than assuming.
	Status SubmitStatus

	// ReviewPending reports that Elk has parked this run for its own review
	// pass. The run is `ready` now, but it is not finished: the pass may
	// reopen it to `running` with a revision request, and whoever submitted is
	// expected to still be there. A runner that exits here strands the run.
	ReviewPending bool

	Text string
}

var submittedRE = regexp.MustCompile("^Deliverable saved: run `[^`]+` is `([a-z]+)`")

// SubmitDeliverable finishes a run.
//
// Like [Client.ReportProgress] it returns an error wrapping [ErrCancelled]
// when Elk answers "Not saved:" — the user cancelled at the last moment and
// nothing persisted.
func (c *Client) SubmitDeliverable(ctx context.Context, s Submission) (*SubmitResult, error) {
	if s.RunID == "" {
		return nil, errors.New("elk: submit_deliverable needs a run id")
	}
	if strings.TrimSpace(s.Deliverable) == "" {
		return nil, errors.New("elk: submit_deliverable needs a deliverable")
	}
	if !s.Status.Valid() {
		return nil, fmt.Errorf("elk: submit status %q: want ready, done or stuck", s.Status)
	}
	for _, l := range s.Links {
		if strings.TrimSpace(l.Title) == "" || !strings.HasPrefix(l.URL, "https://") {
			return nil, fmt.Errorf("elk: link %q → %q: needs a title and an https url", l.Title, l.URL)
		}
	}
	args := map[string]any{
		"run_id":      s.RunID,
		"deliverable": s.Deliverable,
		"status":      string(s.Status),
	}
	putIf(args, "title", s.Title)
	putIf(args, "summary", s.Summary)
	putIf(args, "stop_code", s.StopCode)
	putIf(args, "no_proof", s.NoProof)
	putIf(args, "person_next", s.PersonNext)
	if len(s.CompletedActions) > 0 {
		args["completed_actions"] = s.CompletedActions
	}
	if len(s.Links) > 0 {
		args["links"] = s.Links
	}
	s.Usage.put(args)

	res, err := c.call(ctx, ToolSubmitDeliverable, args)
	if err != nil {
		return nil, err
	}
	if nr := asNotRunning(s.RunID, res, "Not saved: "); nr != nil {
		return nil, nr
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	out := &SubmitResult{
		Status:        s.Status,
		Text:          res.Text,
		ReviewPending: strings.Contains(res.Text, reviewPendingMarker),
	}
	if m := submittedRE.FindStringSubmatch(res.Text); m != nil {
		out.Status = SubmitStatus(m[1])
	}
	return out, nil
}

// ----------------------------------------------------- heartbeat_executor

// HeartbeatRequest says this machine is switched on.
type HeartbeatRequest struct {
	Workspace string
	Queue     string
	// The identity fields are optional re-declarations, for when the
	// environment changes. DeclaredCapabilities REPLACES the stored list; it
	// is not merged.
	HostID               string
	AgentKind            string
	DeclaredCapabilities []string

	// Telemetry is the optional fleet reading: what the machine looks like
	// right now, and what the session on this queue is doing. Either half may
	// be nil and an empty one is not sent — see telemetry.go.
	//
	// Sending it never costs the beat. Elk stores what it can and counts the
	// machine alive either way, and a reading it could not store comes back as
	// a note in [Heartbeat.Text] rather than as an error.
	Telemetry Telemetry
}

// Heartbeat is what Elk answered.
type Heartbeat struct {
	// Queue is the queue Elk recorded the beat against.
	Queue string
	// Waiting is how many runs are queued for it. The heartbeat reply carries
	// the queue depth, which makes it a complete poll on its own.
	Waiting int
	Text    string
	// Settings is what the worker's person chose in the Elk app (scout 0599,
	// ark:scout#4308), from the reply's structured content. Nil from an Elk
	// that sends none, which leaves the config exactly as it is.
	Settings *WorkerSettings

	// Reconnect is true when a person pressed Reconnect on this worker in the
	// Elk app and this credential is the one to replace (ark:scout#4417).
	Reconnect bool

	// Model and Effort are what the queue's person set for it in Elk, from
	// the reply's structured content (ark:rein#106). Nil means Elk set
	// nothing — an Elk that sends no structured content, a null, a missing
	// key or an empty string all read the same — and the queue's config.toml
	// value applies. A value is passed on as sent, apart from surrounding
	// space: its shape is checked by the runner, which knows the queue to
	// name when it refuses one.
	Model  *string
	Effort *string

	// Unreadable names each structured field Rein recognised but could not
	// read — `model` sent as a number, say — as `name: raw JSON`. A field in
	// it is treated as absent; it is here so the runner can say so once.
	Unreadable []string
}

// WorkerSettings is a worker's landing policy and secret names as chosen in
// the app. Land and Permission nil mean "leave this computer's own setting";
// Permission is read_only or full. Secrets are
// variable NAMES only: a value never passes through Elk. Repos are the GitHub
// repositories (owner/name) the person wants the queue to serve; Rein only
// ever adds them, so an empty list removes nothing.
type WorkerSettings struct {
	Land       *string  `json:"land"`
	Permission *string  `json:"permission"`
	Secrets    []string `json:"secrets"`
	Repos      []string `json:"repos"`
}

var (
	heartbeatQueueRE = regexp.MustCompile(`^Heartbeat recorded for queue "([^"]+)"`)
	heartbeatWaitRE  = regexp.MustCompile(`(\d+) runs? waiting`)
)

// HeartbeatExecutor tells Elk this machine is up, whether or not it holds a
// run. It is a different clock from [Client.ReportProgress]: that renews one
// RUN's 15-minute lease, this says the MACHINE is up, which an idle agent with
// an empty queue has no other way to say. Between beats Elk shows the queue as
// offline in `list_executors` — which is what people and the router dispatch
// from, though nothing on the claim path itself refuses an offline queue.
//
// It returns a [*UnknownToolError] against an Elk that has not shipped the
// tool. Callers must tolerate that and carry on: heartbeating is how Rein
// becomes visible, not how it works.
func (c *Client) HeartbeatExecutor(ctx context.Context, req HeartbeatRequest) (*Heartbeat, error) {
	args := map[string]any{}
	putIf(args, "workspace", req.Workspace)
	putIf(args, "queue", req.Queue)
	putIf(args, "host_id", req.HostID)
	putIf(args, "agent_kind", req.AgentKind)
	if len(req.DeclaredCapabilities) > 0 {
		args["declared_capabilities"] = req.DeclaredCapabilities
	}
	// Trim before sending rather than letting the server refuse an over-cap
	// reading. What was dropped, if anything, is not an error: the beat is the
	// point and the reading is the passenger.
	tel := req.Telemetry
	if _, err := tel.Fit(); err == nil {
		tel.put(args)
	}

	res, err := c.call(ctx, ToolHeartbeatExecutor, args)
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	hb := &Heartbeat{Queue: req.Queue, Text: res.Text}
	if m := heartbeatQueueRE.FindStringSubmatch(res.Text); m != nil {
		hb.Queue = m[1]
	}
	if m := heartbeatWaitRE.FindStringSubmatch(res.Text); m != nil {
		hb.Waiting, _ = strconv.Atoi(m[1])
	}
	hb.readStructured(res.Structured)
	return hb, nil
}

// ReconnectedCredential is what reconnect_own_credential hands back once. Token
// is a secret: it never goes in a log, an error or a report.
type ReconnectedCredential struct {
	Token     string
	ExpiresAt string
	// Already is true when the credential this client holds is the replacement:
	// a beat raced its first use, and there is nothing to replace. Token is empty.
	Already bool
}

// ReconnectOwnCredential asks Elk for this queue's replacement credential. The
// one this client holds keeps working until the new one is first used.
func (c *Client) ReconnectOwnCredential(ctx context.Context) (*ReconnectedCredential, error) {
	res, err := c.call(ctx, ToolReconnectOwnCredential, map[string]any{})
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	var body struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
		Already   bool   `json:"already"`
	}
	if len(res.Structured) == 0 || json.Unmarshal(res.Structured, &body) != nil {
		return nil, errors.New("elk: reconnect_own_credential returned no credential")
	}
	if body.Already {
		return &ReconnectedCredential{Already: true}, nil
	}
	if strings.TrimSpace(body.Token) == "" {
		return nil, errors.New("elk: reconnect_own_credential returned no credential")
	}
	return &ReconnectedCredential{Token: strings.TrimSpace(body.Token), ExpiresAt: body.ExpiresAt}, nil
}

// readStructured folds the reply's structured content into hb:
//
//	{"queue": "<name>", "waiting": <int>, "model": "<id>" | null,
//	 "effort": "<level>" | null, "settings": {...}, "reconnect": <bool>}
//
// Each field is read on its own, so one Rein cannot read costs only itself:
// a model sent as a number must not lose the queue depth or the settings
// beside it. Queue and waiting, when present, replace what the text said —
// the text is the fallback for an Elk that sends no structured content. A
// reply Rein cannot read at all is no structured content, never a failed
// beat.
func (hb *Heartbeat) readStructured(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return
	}
	if v, ok := fields["queue"]; ok {
		var q string
		if json.Unmarshal(v, &q) == nil && strings.TrimSpace(q) != "" {
			hb.Queue = strings.TrimSpace(q)
		}
	}
	if v, ok := fields["waiting"]; ok && !isNull(v) {
		var n int
		if json.Unmarshal(v, &n) == nil && n >= 0 {
			hb.Waiting = n
		} else {
			hb.Unreadable = append(hb.Unreadable, "waiting: "+string(v))
		}
	}
	for _, f := range []struct {
		name string
		dst  **string
	}{{"model", &hb.Model}, {"effort", &hb.Effort}} {
		v, ok := fields[f.name]
		if !ok || isNull(v) {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			hb.Unreadable = append(hb.Unreadable, f.name+": "+string(v))
			continue
		}
		if s = strings.TrimSpace(s); s != "" {
			*f.dst = &s
		}
	}
	if v, ok := fields["reconnect"]; ok && !isNull(v) {
		var reconnect bool
		if json.Unmarshal(v, &reconnect) == nil {
			hb.Reconnect = reconnect
		}
	}
	if v, ok := fields["settings"]; ok && !isNull(v) {
		var settings WorkerSettings
		if json.Unmarshal(v, &settings) == nil {
			hb.Settings = &settings
		}
	}
}

// isNull reports whether a JSON value is the literal null.
func isNull(v json.RawMessage) bool {
	return strings.TrimSpace(string(v)) == "null"
}

// ListExecutors returns Elk's own view of the queues this token can see —
// kind, host, online, queue depth — as the text Elk formats it. `rein status`
// prints it verbatim rather than re-rendering it, so the machine's answer and
// Elk's answer cannot drift apart in the one place a human goes to compare
// them.
func (c *Client) ListExecutors(ctx context.Context, workspace string) (string, error) {
	res, err := c.listExecutors(ctx, workspace)
	if err != nil {
		return "", err
	}
	if err := res.Err(); err != nil {
		return "", err
	}
	return res.Text, nil
}

// ExecutorListing is one queue as Elk lists it: the address it claims by,
// and the name a person sees. Display is empty when Elk did not send one.
type ExecutorListing struct {
	Queue   string
	Display string
}

// ExecutorListings reads list_executors' structured content, which carries
// both names. The text Elk formats uses only the address, so a status line
// that wants the display name has to read this. A deployment that sends no
// structured content yields a nil list and no error: status still prints
// the address.
func (c *Client) ExecutorListings(ctx context.Context, workspace string) ([]ExecutorListing, error) {
	res, err := c.listExecutors(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	if len(res.Structured) == 0 {
		return nil, nil
	}
	var body struct {
		Executors []struct {
			QueueName   string `json:"queue_name"`
			DisplayName string `json:"display_name"`
		} `json:"executors"`
	}
	if err := json.Unmarshal(res.Structured, &body); err != nil {
		return nil, fmt.Errorf("elk: list_executors: %w", err)
	}
	out := make([]ExecutorListing, 0, len(body.Executors))
	for _, e := range body.Executors {
		if e.QueueName == "" {
			continue
		}
		out = append(out, ExecutorListing{Queue: e.QueueName, Display: strings.TrimSpace(e.DisplayName)})
	}
	return out, nil
}

func (c *Client) listExecutors(ctx context.Context, workspace string) (*ToolResult, error) {
	args := map[string]any{}
	putIf(args, "workspace", workspace)
	return c.call(ctx, ToolListExecutors, args)
}

// RenameQueue asks Elk to move the address of the queue this token serves.
// The name a person sees does not change. A refusal is an error and the
// caller must not rewrite this machine's config: Elk is the address of record.
func (c *Client) RenameQueue(ctx context.Context, workspace, from, to string) error {
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
		return errors.New("elk: rename_queue needs the current address and the new one")
	}
	args := map[string]any{"queue": from, "name": to}
	putIf(args, "workspace", workspace)
	res, err := c.call(ctx, ToolRenameQueue, args)
	if err != nil {
		return err
	}
	return res.Err()
}

// notLiveActionMarker is how `list_actions` reports an action that is no
// longer on the List — done, or archived (elk-mcp/mcp.ts:871).
const notLiveActionMarker = "No live List action with id"

// ActionState is what a lookup of one List action found.
type ActionState struct {
	// Live reports whether the action is still open on the List. An action
	// that has gone `done` or been archived is not.
	Live bool
	// Text is Elk's reply.
	Text string
}

// ActionDetail looks up one List action.
//
// Its use in Rein is narrow and worth stating, because the reply is ambiguous
// in general and unambiguous here: `list_actions` cannot tell "this action is
// resolved" from "this action never existed" — both answer "No live List
// action with id …". But Rein only asks about an action it CLAIMED A RUN ON,
// so the second possibility is already excluded. Not live therefore means
// resolved, and that is the difference between a user cancelling a run and a
// run's own merge closing the item out from under it.
func (c *Client) ActionDetail(ctx context.Context, workspace, actionID string) (*ActionState, error) {
	if actionID == "" {
		return nil, errors.New("elk: list_actions needs an action id")
	}
	args := map[string]any{"action_id": actionID}
	putIf(args, "workspace", workspace)

	res, err := c.call(ctx, ToolListActions, args)
	if err != nil {
		return nil, err
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	return &ActionState{
		Live: !strings.Contains(res.Text, notLiveActionMarker),
		Text: res.Text,
	}, nil
}

// ListWorkspaces is the cheapest read that proves a token still works. `rein
// status` and the tail of `rein enrol` use it as a liveness probe, because
// every alternative either changes something or claims something.
func (c *Client) ListWorkspaces(ctx context.Context) (string, error) {
	res, err := c.call(ctx, ToolListWorkspaces, nil)
	if err != nil {
		return "", err
	}
	return res.Text, res.Err()
}

func putIf(args map[string]any, key, value string) {
	if v := strings.TrimSpace(value); v != "" {
		args[key] = v
	}
}
