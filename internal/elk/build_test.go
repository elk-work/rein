package elk_test

import (
	"context"
	"reflect"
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
