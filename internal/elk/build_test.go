package elk_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/elk/elktest"
)

// The build half of the wire contract (Elk V2 Sprint 1a, plan Task 3).

func TestClaimRunReadsTheBuild(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("claim_run", elktest.Reply{Text: workOrder, Structured: map[string]any{
		"run_id": "run-77",
		"build": map[string]any{"id": "bld-1", "branch": "elk/add-dark-mode-1a2b", "repository": "dummy", "session_id": nil,
			"camp_instructions": "Ship small."},
	}})
	wo, err := newClient(t, s).ClaimRun(context.Background(), elk.ClaimRequest{Queue: "q"})
	if err != nil {
		t.Fatal(err)
	}
	want := elk.BuildOrder{ID: "bld-1", Branch: "elk/add-dark-mode-1a2b", Repository: "dummy", CampInstructions: "Ship small."}
	if wo.Build == nil || !reflect.DeepEqual(*wo.Build, want) {
		t.Fatalf("build = %+v, want %+v", wo.Build, want)
	}

	s.Text("claim_run", workOrder)
	wo, _ = newClient(t, s).ClaimRun(context.Background(), elk.ClaimRequest{Queue: "q"})
	if wo.Build != nil {
		t.Errorf("an ordinary run read as a build: %+v", wo.Build)
	}
}

// An opencode build's plan model rides the claim's build (scout #4323); the
// do model stays the claim's top-level model.
func TestClaimRunReadsThePlanModel(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("claim_run", elktest.Reply{Text: workOrder, Structured: map[string]any{
		"run_id": "run-77", "model": "openrouter/amazon/ergo-1.0",
		"build": map[string]any{"id": "bld-1", "branch": "b", "repository": "dummy",
			"plan_model": " anthropic/claude-opus-5 "},
	}})
	wo, err := newClient(t, s).ClaimRun(context.Background(), elk.ClaimRequest{Queue: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if wo.Build == nil || wo.Build.PlanModel != "anthropic/claude-opus-5" || wo.Model != "openrouter/amazon/ergo-1.0" {
		t.Fatalf("build = %+v, model %q", wo.Build, wo.Model)
	}
}

// A build's autonomy rides the claim, and its models and autonomy as they
// stand ride every run_inbox reply; an Elk that says none reads as "".
func TestBuildAutonomyAndModelsWire(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("claim_run", elktest.Reply{Text: workOrder, Structured: map[string]any{
		"run_id": "run-77", "build": map[string]any{"id": "bld-1", "branch": "b", "repository": "dummy", "autonomy": "ask"}}})
	c := newClient(t, s)
	wo, err := c.ClaimRun(context.Background(), elk.ClaimRequest{Queue: "q"})
	if err != nil || wo.Build.Autonomy != "ask" {
		t.Fatalf("build = %+v, %v", wo.Build, err)
	}
	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{"cursor": 1, "status": "running",
		"build": map[string]any{"plan_model": "openrouter/a/b", "do_model": "openrouter/c/d", "autonomy": "auto"}}})
	in, err := c.RunInbox(context.Background(), "run-1", 0, 0, 0)
	want := elk.InboxBuild{PlanModel: "openrouter/a/b", DoModel: "openrouter/c/d", Autonomy: "auto"}
	if err != nil || in.Build != want {
		t.Fatalf("inbox build = %+v, %v", in.Build, err)
	}
	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{"cursor": 1, "status": "running"}})
	if in, _ = c.RunInbox(context.Background(), "run-1", 0, 0, 0); in.Build != (elk.InboxBuild{}) {
		t.Errorf("inbox build = %+v from an Elk that said none", in.Build)
	}
}

func TestRunInboxStopAndAnswer(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{
		"comments": "", "cursor": 3, "status": "running", "model": nil, "stop_turn": true,
		"answer": map[string]any{"step": 9, "kind": "answer", "body": "allow"},
	}})
	c := newClient(t, s)
	in, err := c.RunInbox(context.Background(), "run-1", 2, 7, -1)
	if err != nil {
		t.Fatal(err)
	}
	if !in.StopTurn || in.Answer == nil || *in.Answer != (elk.InboxAnswer{Step: 9, Kind: "answer", Body: "allow"}) {
		t.Fatalf("inbox = %+v answer %+v", in, in.Answer)
	}
	if got := s.CallsTo("run_inbox")[0].Args["ask_step"]; got != float64(7) {
		t.Errorf("ask_step = %v, want 7", got)
	}
	_, _ = c.RunInbox(context.Background(), "run-1", 2, 0, -1)
	if _, sent := s.CallsTo("run_inbox")[1].Args["ask_step"]; sent {
		t.Error("ask_step sent with no ask open")
	}
}

func TestReportProgressTakesTheBuildKinds(t *testing.T) {
	for _, k := range []elk.ProgressKind{elk.ProgressAsk, elk.ProgressTurnEnd} {
		if !k.Valid() {
			t.Errorf("%s is not a valid kind", k)
		}
	}
}

func TestUpdateBuild(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Text("update_build", "Build updated.")
	c := newClient(t, s)
	until := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	limit := "limit"
	err := c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", SessionID: "sess",
		Changes: []elk.BuildChange{{Path: "a.go", Added: 2, Removed: 1, Patch: "@@"}, {Path: "big", Added: 9}},
		Trouble: &limit, TroubleUntil: until})
	if err != nil {
		t.Fatal(err)
	}
	args := s.CallsTo("update_build")[0].Args
	if args["run_id"] != "run-1" || args["session_id"] != "sess" || args["trouble"] != "limit" ||
		args["trouble_until"] != "2026-12-03T15:00:00Z" {
		t.Errorf("args = %v", args)
	}
	changes, _ := args["changes"].([]any)
	if len(changes) != 2 || changes[1].(map[string]any)["patch"] != nil {
		t.Errorf("changes = %#v, want two with the second's patch null", args["changes"])
	}

	clear := ""
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", Trouble: &clear})
	args = s.CallsTo("update_build")[1].Args
	if v, ok := args["trouble"]; !ok || v != nil {
		t.Errorf("clearing trouble sent %v (present %v), want an explicit null", v, ok)
	}
	if _, ok := args["changes"]; ok {
		t.Error("changes sent when there were none")
	}
}

func TestReportedStep(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("report_progress", elktest.Reply{Text: "Progress recorded.", Structured: map[string]any{"step": 12}})
	res, err := newClient(t, s).ReportProgress(context.Background(), elk.Progress{RunID: "run-1", Kind: elk.ProgressRetract, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if got := elk.ReportedStep(res); got != 12 {
		t.Errorf("step = %d", got)
	}
	if elk.ReportedStep(nil) != 0 {
		t.Error("no reply has a step")
	}
}

// Sprint 1b: a build's goal (scout 0914).
func TestBuildGoalWire(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("claim_run", elktest.Reply{Text: workOrder, Structured: map[string]any{"run_id": "run-77",
		"build": map[string]any{"id": "bld-1", "branch": "elk/x", "repository": "dummy", "session_id": nil,
			"goal": "Tests pass", "goal_rev": 2}}})
	c := newClient(t, s)
	wo, err := c.ClaimRun(context.Background(), elk.ClaimRequest{Queue: "q"})
	if err != nil || wo.Build.Goal != "Tests pass" || wo.Build.GoalRev != 2 {
		t.Fatalf("build = %+v, %v", wo.Build, err)
	}

	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{
		"comments": "", "cursor": 3, "status": "running", "goal": map[string]any{"rev": 3, "text": ""}}})
	in, err := c.RunInbox(context.Background(), "run-1", 2, 0, 0)
	if err != nil || in.Goal == nil || *in.Goal != (elk.InboxGoal{Rev: 3, Text: ""}) {
		t.Fatalf("inbox = %+v goal %+v, %v", in, in.Goal, err)
	}
	if got, sent := s.CallsTo("run_inbox")[0].Args["goal_rev"]; !sent || got != float64(0) {
		t.Errorf("goal_rev = %v (sent %v), want 0 sent: Elk hands goals only to a poll that passes it", got, sent)
	}
	_, _ = c.RunInbox(context.Background(), "run-1", 2, 0, -1)
	if _, sent := s.CallsTo("run_inbox")[1].Args["goal_rev"]; sent {
		t.Error("goal_rev sent on an ordinary run's poll")
	}

	if !elk.ProgressGoalCheck.Valid() {
		t.Error("goal_check is not a valid kind")
	}
	s.Text("update_build", "Build updated.")
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", GoalState: "met"})
	if got := s.CallsTo("update_build")[0].Args["goal_state"]; got != "met" {
		t.Errorf("goal_state = %v", got)
	}
}

// Sprint 1b: Ship (scout 0914).
func TestBuildShipWire(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{"cursor": 1, "status": "running", "ship": true}})
	c := newClient(t, s)
	if in, err := c.RunInbox(context.Background(), "run-1", 0, 0, 0); err != nil || !in.Ship {
		t.Fatalf("inbox = %+v, %v", in, err)
	}
	s.Text("update_build", "Build updated.")
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", PRURL: "https://github.com/o/r/pull/1"})
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", ShipDone: true})
	calls := s.CallsTo("update_build")
	if calls[0].Arg("pr_url") != "https://github.com/o/r/pull/1" || calls[0].Args["ship_done"] != nil {
		t.Errorf("pr_url call = %v", calls[0].Args)
	}
	if calls[1].Args["ship_done"] != true || calls[1].Args["pr_url"] != nil {
		t.Errorf("ship_done call = %v", calls[1].Args)
	}
	if got := elk.ActionIDIn("Claimed Elk run `r` (contract v2).\n\n**Action id:** `act-9`\n"); got != "act-9" {
		t.Errorf("action id = %q", got)
	}
}

// Merge (scout 1014): read off run_inbox, ended by merge_done.
func TestBuildMergeWire(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{"cursor": 1, "status": "running", "merge": true}})
	c := newClient(t, s)
	in, err := c.RunInbox(context.Background(), "run-1", 0, 0, 0)
	if err != nil || !in.Merge || in.Ship {
		t.Fatalf("inbox = %+v, %v", in, err)
	}
	s.Text("update_build", "Build updated.")
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", MergeDone: true})
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", ShipDone: true})
	calls := s.CallsTo("update_build")
	if calls[0].Args["merge_done"] != true || calls[0].Args["ship_done"] != nil || calls[0].Args["pr_url"] != nil {
		t.Errorf("merge_done call = %v", calls[0].Args)
	}
	if calls[1].Args["merge_done"] != nil {
		t.Errorf("ship_done call carries merge_done: %v", calls[1].Args)
	}
}

// An Elk from before Merge never says it: no merge.
func TestBuildMergeAbsentIsFalse(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("run_inbox", elktest.Reply{Text: "x", Structured: map[string]any{"cursor": 1, "status": "running", "ship": true}})
	c := newClient(t, s)
	if in, err := c.RunInbox(context.Background(), "run-1", 0, 0, 0); err != nil || in.Merge {
		t.Fatalf("inbox = %+v, %v", in, err)
	}
}

func TestUpdateBuildPreview(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Text("update_build", "Build updated.")
	c := newClient(t, s)
	port, none := 5173, 0
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", PreviewPort: &port, PreviewURL: "http://127.0.0.1:5173/"})
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", PreviewPort: &none})
	calls := s.CallsTo("update_build")
	if calls[0].Args["preview_port"] != float64(5173) || calls[0].Arg("preview_url") != "http://127.0.0.1:5173/" {
		t.Errorf("preview = %v", calls[0].Args)
	}
	if v, ok := calls[1].Args["preview_url"]; !ok || v != nil || calls[1].Args["preview_port"] != nil {
		t.Errorf("cleared preview = %v, want both null", calls[1].Args)
	}
}

// Sprint 2: the build's tasks at the claim (scout 0915).
func TestClaimRunReadsTheBuildsTasks(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("claim_run", elktest.Reply{Text: workOrder, Structured: map[string]any{"run_id": "run-77",
		"build": map[string]any{"id": "bld-1", "branch": "elk/x", "repository": "dummy", "tasks": []any{
			map[string]any{"id": "act-7", "ref": "#7", "title": "Toggle", "state": "active"},
			map[string]any{"id": "act-8", "ref": nil, "title": "Default", "state": "todo"}}}}})
	wo, err := newClient(t, s).ClaimRun(context.Background(), elk.ClaimRequest{Queue: "q"})
	want := []elk.BuildTask{{ID: "act-7", Ref: "#7", Title: "Toggle", State: "active"}, {ID: "act-8", Title: "Default", State: "todo"}}
	if err != nil || !reflect.DeepEqual(wo.Build.Tasks, want) {
		t.Fatalf("tasks = %+v, %v", wo.Build.Tasks, err)
	}
}

// Sprint 3: the snapshots switch rides the claim and every run_inbox reply.
func TestInboxReadsSnapshots(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("claim_run", elktest.Reply{Text: workOrder, Structured: map[string]any{"run_id": "run-77",
		"build": map[string]any{"id": "bld-1", "branch": "b", "repository": "dummy", "snapshots": true}}})
	c := newClient(t, s)
	wo, err := c.ClaimRun(context.Background(), elk.ClaimRequest{Workspace: "Elk Scout", Queue: "mac-claude"})
	if err != nil || wo.Build == nil || !wo.Build.Snapshots {
		t.Fatalf("build = %#v, %v; want snapshots on", wo.Build, err)
	}
	s.Reply("run_inbox", elktest.Reply{Structured: map[string]any{"cursor": 1, "status": "running", "snapshots": true}})
	in, err := c.RunInbox(context.Background(), "run-77", 0, 0, 0)
	if err != nil || !in.Snapshots {
		t.Fatalf("inbox = %#v, %v; want snapshots on", in, err)
	}
	s.Reply("run_inbox", elktest.Reply{Structured: map[string]any{"cursor": 1, "status": "running"}})
	if in, _ = c.RunInbox(context.Background(), "run-77", 0, 0, 0); in.Snapshots {
		t.Error("a reply without snapshots read as on")
	}
}

// A snapshot upload is signed by create_image_upload and read from its
// structured reply only; a refusal is an error carrying Elk's sentence.
func TestCreateSnapshotUpload(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Reply("create_image_upload", elktest.Reply{Text: "PUT the PNG.", Structured: map[string]any{
		"path": "ws-1/bld-1/a.png", "upload_url": "https://x.supabase.co/upload/sign/a?token=t"}})
	c := newClient(t, s)
	path, u, err := c.CreateSnapshotUpload(context.Background(), "run-77", "")
	if err != nil || path != "ws-1/bld-1/a.png" || u != "https://x.supabase.co/upload/sign/a?token=t" {
		t.Fatalf("upload = %q %q %v", path, u, err)
	}
	args := s.CallsTo("create_image_upload")[0].Args
	if _, ok := args["source"]; args["run_id"] != "run-77" || args["content_type"] != "image/png" || args["snapshot"] != true || ok {
		t.Errorf("args = %v", args)
	}
	// A device screenshot says so (Task B3); a Preview snapshot says nothing.
	// An Elk that does not echo the source back would file it as a Preview
	// snapshot teammates see: that is a refusal, and nothing is uploaded.
	if _, _, err := c.CreateSnapshotUpload(context.Background(), "run-77", "device"); err == nil ||
		!strings.Contains(err.Error(), "device") || strings.Contains(err.Error(), "token=t") {
		t.Errorf("no echo of source = %v, want a refusal", err)
	}
	if args := s.CallsTo("create_image_upload")[1].Args; args["source"] != "device" || args["snapshot"] != true {
		t.Errorf("device args = %v", args)
	}
	s.Reply("create_image_upload", elktest.Reply{Text: "PUT the PNG.", Structured: map[string]any{
		"path": "ws-1/bld-1/b.png", "upload_url": "https://x/b?token=t", "source": "preview"}})
	if _, _, err := c.CreateSnapshotUpload(context.Background(), "run-77", "device"); err == nil {
		t.Error("an echo of another source was taken")
	}
	s.Reply("create_image_upload", elktest.Reply{Text: "PUT the PNG.", Structured: map[string]any{
		"path": "ws-1/bld-1/c.png", "upload_url": "https://x/c?token=t", "source": "device"}})
	if p, _, err := c.CreateSnapshotUpload(context.Background(), "run-77", "device"); err != nil || p != "ws-1/bld-1/c.png" {
		t.Errorf("an echoed device upload = %q %v", p, err)
	}
	s.Reply("create_image_upload", elktest.Reply{Text: "Snapshots are off for this build.", IsError: true})
	if _, _, err := c.CreateSnapshotUpload(context.Background(), "run-77", ""); err == nil || !strings.Contains(err.Error(), "Snapshots are off") {
		t.Errorf("a refusal = %v", err)
	}
	// The reply's text carries the signed URL: the error never repeats it.
	s.Text("create_image_upload", "Upload URL: https://x/y?token=secret-sig")
	if _, _, err := c.CreateSnapshotUpload(context.Background(), "run-77", ""); err == nil {
		t.Error("a reply with no structured path was taken")
	} else if strings.Contains(err.Error(), "secret-sig") {
		t.Errorf("the error carries the upload token: %v", err)
	}
}

func TestUpdateBuildSnapshot(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Text("update_build", "Snapshot saved.")
	c := newClient(t, s)
	if err := c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", Snapshot: "ws-1/bld-1/a.png"}); err != nil {
		t.Fatal(err)
	}
	if got := s.CallsTo("update_build")[0].Args["snapshot"]; got != "ws-1/bld-1/a.png" {
		t.Errorf("snapshot = %v", got)
	}
	_ = c.UpdateBuild(context.Background(), elk.BuildUpdate{RunID: "run-1", GoalState: "met"})
	if _, ok := s.CallsTo("update_build")[1].Args["snapshot"]; ok {
		t.Error("snapshot sent when there was none")
	}
}

// Sprint 3: a question names whose call it is as needs, sent only when set.
func TestReportProgressSendsNeeds(t *testing.T) {
	s := elktest.New(t, testToken)
	s.Text("report_progress", "Progress recorded.")
	c := newClient(t, s)
	_, _ = c.ReportProgress(context.Background(), elk.Progress{RunID: "run-1", Kind: elk.ProgressQuestion, Body: "Blue?", Needs: "taste"})
	_, _ = c.ReportProgress(context.Background(), elk.Progress{RunID: "run-1", Kind: elk.ProgressQuestion, Body: "Blue?"})
	calls := s.CallsTo("report_progress")
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].Args["needs"] != "taste" {
		t.Errorf("needs = %v", calls[0].Args["needs"])
	}
	if _, ok := calls[1].Args["needs"]; ok {
		t.Error("needs sent with no kind")
	}
}
