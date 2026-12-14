package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/elk"
)

// fakeElk is an upstream Elk MCP that records what reached it.
type fakeElk struct {
	mu      sync.Mutex
	auth    []string
	methods []string
	tools   []string
	// buildRun is each call's BuildRunHeader, as Elk saw it.
	buildRun []string
	status   int
	bodies   []string
	// listRaw, when set, is the whole tools/list answer, as it is.
	listRaw string
	// result, when set, is every tools/call's result.
	result any
}

func (f *fakeElk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &m)
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.buildRun = append(f.buildRun, r.Header.Get(BuildRunHeader))
	f.methods = append(f.methods, m.Method)
	f.tools = append(f.tools, m.Params.Name)
	f.bodies = append(f.bodies, string(body))
	status := f.status
	f.mu.Unlock()
	if status != 0 {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if m.Method == "tools/list" && f.listRaw != "" {
		_, _ = w.Write([]byte(f.listRaw))
		return
	}
	var result any = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
	if f.result != nil && m.Method == "tools/call" {
		result = f.result
	}
	if m.Method == "tools/list" {
		result = map[string]any{"tools": []any{
			map[string]any{"name": "list_actions"},
			map[string]any{"name": "submit_deliverable"},
			map[string]any{"name": "create_action"},
			map[string]any{"name": "rotate_own_token"},
		}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
}

func proxyFor(t *testing.T, up *fakeElk) *elkProxy {
	t.Helper()
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	p, err := startElkProxy(ts.URL, "queue-secret-token", adapter.RunConnectorDeniedTools, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("the proxy passed on a sign-in challenge")
	}
	return resp.StatusCode, string(b)
}

func TestTheProxyForwardsWithTheQueuesTokenAndHidesIt(t *testing.T) {
	up := &fakeElk{}
	p := proxyFor(t, up)
	if strings.Contains(p.URL(), "queue-secret-token") || !strings.HasPrefix(p.URL(), "http://127.0.0.1:") {
		t.Fatalf("proxy URL = %q", p.URL())
	}
	code, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_actions","arguments":{}}}`)
	if code != 200 || !strings.Contains(body, `"ok"`) {
		t.Fatalf("an allowed call: %d %s", code, body)
	}
	if len(up.auth) != 1 || up.auth[0] != "Bearer queue-secret-token" {
		t.Errorf("Elk saw Authorization %q, want the queue's token", up.auth)
	}
}

func TestTheProxyRefusesReinsOwnToolsAndForwardsNothing(t *testing.T) {
	up := &fakeElk{}
	p := proxyFor(t, up)
	for _, tool := range []string{"submit_deliverable", "claim_run", "rotate_own_token", "deploy_app"} {
		code, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+tool+`"}}`)
		if code != 200 || !strings.Contains(body, `"error"`) || !strings.Contains(body, tool) || !strings.Contains(body, `"id":7`) {
			t.Errorf("%s: %d %s, want a JSON-RPC error for id 7", tool, code, body)
		}
	}
	// A batch carrying one denied call is refused whole.
	post(t, p.URL(), `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_actions"}},`+
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"submit_deliverable"}}]`)
	if len(up.methods) != 0 {
		t.Errorf("a refused request reached Elk: %v %v", up.methods, up.tools)
	}
	// Unreadable JSON cannot be shown harmless, so it is not forwarded either.
	if code, _ := post(t, p.URL(), `{"method":"tools/call","params":`); code != http.StatusBadRequest {
		t.Errorf("unreadable request: %d, want 400", code)
	}
	if len(up.methods) != 0 {
		t.Errorf("an unreadable request reached Elk")
	}
}

func TestTheProxyLeavesReinsOwnToolsOutOfTheList(t *testing.T) {
	p := proxyFor(t, &fakeElk{})
	_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	for _, want := range []string{"list_actions", "create_action"} {
		if !strings.Contains(body, want) {
			t.Errorf("tools/list lost %s: %s", want, body)
		}
	}
	for _, bad := range []string{"submit_deliverable", "rotate_own_token"} {
		if strings.Contains(body, bad) {
			t.Errorf("tools/list offers %s: %s", bad, body)
		}
	}
	// The same through a server-sent event.
	filtered, _ := p.filterToolsList([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"tools\":[{\"name\":\"claim_run\"},{\"name\":\"list_actions\"}]}}\n\n"), "text/event-stream")
	out := string(filtered)
	if strings.Contains(out, "claim_run") || !strings.Contains(out, "list_actions") {
		t.Errorf("SSE tools/list not filtered: %s", out)
	}
}

func TestTheProxyAnswersOnlyItsOwnPathAndPOST(t *testing.T) {
	up := &fakeElk{}
	p := proxyFor(t, up)
	base := strings.TrimSuffix(p.URL(), "/"+p.secret)
	if code, _ := post(t, base+"/guess", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != http.StatusNotFound {
		t.Errorf("a wrong path answered %d", code)
	}
	resp, err := http.Get(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET answered %d", resp.StatusCode)
	}
	if len(up.methods) != 0 {
		t.Errorf("a refused request reached Elk")
	}
	p.Close()
	if _, err := http.Post(p.URL(), "application/json", strings.NewReader(`{}`)); err == nil {
		t.Error("the proxy still answers after the run")
	}
}

func TestARefusedQueueTokenIsNotASignInPrompt(t *testing.T) {
	p := proxyFor(t, &fakeElk{status: http.StatusUnauthorized})
	code, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if code != http.StatusBadGateway || !strings.Contains(body, "refused this queue's credential") {
		t.Errorf("got %d %s", code, body)
	}
}

func TestTheProxyReadsKeysExactlyAsElkDoes(t *testing.T) {
	// Go struct decoding ignores case; Elk's handler does not. A request
	// that reads as an allowed tool to one and a denied tool to the other
	// must be refused.
	up := &fakeElk{}
	p := proxyFor(t, up)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"submit_deliverable","Name":"list_actions"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"Name":"list_actions","name":"submit_deliverable"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_actions","name":"submit_deliverable"}}`,
		`{"jsonrpc":"2.0","id":1,"Method":"tools/list","method":"tools/call","params":{"name":"claim_run"}}`,
	} {
		post(t, p.URL(), body)
	}
	if len(up.methods) != 0 {
		t.Errorf("a disguised call to Rein's own tool reached Elk: %v %v", up.methods, up.tools)
	}
}

// A build's proxy: exactly two Elk tools, each stamped with the build's own
// run (Sprint 2).

func buildProxy(t *testing.T, up *fakeElk) *elkProxy {
	t.Helper()
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	p, err := startElkProxy(ts.URL, "queue-secret-token", nil, BuildConnectorTools, "run-build-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestProxyAllowListRefusesOthers(t *testing.T) {
	up := &fakeElk{}
	p := buildProxy(t, up)
	_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"create_action","arguments":{}}}`)
	if !strings.Contains(body, "That tool is not available in a build.") || strings.Contains(body, "Rein") {
		t.Errorf("refusal = %s", body)
	}
	if len(up.tools) != 0 {
		t.Errorf("a refused call reached Elk: %q", up.tools)
	}
	up.listRaw = `{"jsonrpc":"2.0","id":4,"result":{"tools":[{"name":"read_task"},{"name":"list_actions"},{"name":"submit_deliverable"},{"name":"create_action"}]}}`
	_, body = post(t, p.URL(), `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	var out struct {
		Result struct{ Tools []struct{ Name string } }
	}
	_ = json.Unmarshal([]byte(body), &out)
	var names []string
	for _, tl := range out.Result.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "read_task,"+setBuildSteps+","+askPerson {
		t.Errorf("listed %q, want read_task of the four, then Rein's own set_build_steps and ask_person", names)
	}
	up.listRaw = `{"jsonrpc":"2.0","id":5,"result":{"tools":[{"name":"finish_build_task"},{"name":"create_action"},{"name":"send_to_assistant"}]}}`
	_, body = post(t, p.URL(), `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`)
	if !strings.Contains(body, "finish_build_task") || !strings.Contains(body, "send_to_assistant") || strings.Contains(body, "create_action") ||
		!strings.Contains(body, `"name":"set_build_steps"`) || !strings.Contains(body, `"name":"ask_person"`) {
		t.Errorf("list = %s, want exactly the two and set_build_steps", body)
	}
}

// The allow-list is V2's door 2, pinned whole, so a write tool cannot slip in
// beside the reads, and every call reaches Elk on the queue's own token with
// the build's run named, which Elk holds to this machine's live claim.
func TestBuildAllowListIsPinned(t *testing.T) {
	want := []string{"finish_build_task", "send_to_assistant", "suite_history",
		"search_elk", "read_task", "read_capture", "read_wiki", "save_screenshot", setBuildSteps, askPerson}
	if !slices.Equal(BuildConnectorTools, want) {
		t.Fatalf("BuildConnectorTools = %q, want %q", BuildConnectorTools, want)
	}
	up := &fakeElk{}
	p := buildProxy(t, up)
	for _, name := range []string{"read_capture", "search_elk"} {
		_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":{"id":"x"}}}`)
		if strings.Contains(body, "not available") {
			t.Errorf("%s refused: %s", name, body)
		}
	}
	for _, name := range []string{"edit_action", "create_action", "capture_to_elk", "move_capture", "delete_capture", "list_actions"} {
		if _, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`"}}`); !strings.Contains(body, "That tool is not available in a build.") {
			t.Errorf("%s = %s, want refused", name, body)
		}
	}
	if strings.Join(up.tools, ",") != "read_capture,search_elk" {
		t.Errorf("Elk saw %q, want only the two reads", up.tools)
	}
	for i, h := range up.buildRun {
		if h != "run-build-1" {
			t.Errorf("call %d named build run %q, want the build's own", i, h)
		}
	}
	for i, a := range up.auth {
		if a != "Bearer queue-secret-token" {
			t.Errorf("call %d reached Elk with %q, want the queue's own token", i, a)
		}
	}
}

func TestProxyListFailsClosed(t *testing.T) {
	up := &fakeElk{listRaw: `{"jsonrpc":"2.0","id":1,"result":{"tools":"not a list"`}
	p := buildProxy(t, up)
	_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if !strings.Contains(body, `"error"`) || strings.Contains(body, "not a list") {
		t.Errorf("an unreadable list = %s, want an error", body)
	}
}

func TestProxyRefusesEmptyName(t *testing.T) {
	up := &fakeElk{}
	p := buildProxy(t, up)
	for _, call := range []string{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":""}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`} {
		if _, body := post(t, p.URL(), call); !strings.Contains(body, "That tool is not available in a build.") {
			t.Errorf("%s = %s", call, body)
		}
	}
	if len(up.tools) != 0 {
		t.Errorf("Elk saw %q", up.tools)
	}
}

// Review Focus 4: one Mac queue carries many builds; the run is the proxy's.
func TestProxyStampsRunID(t *testing.T) {
	up := &fakeElk{result: map[string]any{"content": []any{}, "structuredContent": map[string]any{"tasks": []any{
		map[string]any{"id": "act-7", "ref": "#7", "title": "Toggle", "state": "done"}}}}}
	p := buildProxy(t, up)
	var got []elk.BuildTask
	p.onTasks = func(ts []elk.BuildTask) { got = ts }
	post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"finish_build_task","arguments":{"run_id":"run-other","task_id":"act-7"}}}`)
	post(t, p.URL(), `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_to_assistant","arguments":{"request":"x"}}}`)
	for i, b := range up.bodies {
		if !strings.Contains(b, `"run_id":"run-build-1"`) || strings.Contains(b, "run-other") {
			t.Errorf("call %d reached Elk as %s", i, b)
		}
	}
	if len(got) != 1 || got[0].ID != "act-7" || got[0].State != "done" {
		t.Errorf("tasks from the finish reply = %+v", got)
	}
}

// set_build_steps is answered by the proxy itself: a valid pair reaches the
// build, a pair outside Elk's 0495 bounds is refused, and Elk sees neither.
func TestProxyAnswersSetBuildSteps(t *testing.T) {
	up := &fakeElk{}
	p := buildProxy(t, up)
	var got [][2]int
	p.onSteps = func(done, total int) { got = append(got, [2]int{done, total}) }
	call := func(args string) string {
		_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_build_steps","arguments":`+args+`}}`)
		return body
	}
	for _, ok := range []string{`{"done":0,"total":4}`, `{"done":4,"total":4,"run_id":"run-other"}`} {
		if body := call(ok); !strings.Contains(body, "recorded.") || strings.Contains(body, `"isError":true`) {
			t.Errorf("%s = %s", ok, body)
		}
	}
	for _, bad := range []string{`{"done":0,"total":0}`, `{"done":5,"total":3}`, `{"done":1,"total":1000}`,
		`{"done":-1,"total":3}`, `{"total":3}`, `{"done":null,"total":3}`, `{"done":1.5,"total":3}`, `{"done":"1","total":3}`, `{}`} {
		if body := call(bad); !strings.Contains(body, "Not recorded") || !strings.Contains(body, `"isError":true`) {
			t.Errorf("%s = %s, want a refusal", bad, body)
		}
	}
	if len(got) != 2 || got[0] != [2]int{0, 4} || got[1] != [2]int{4, 4} {
		t.Errorf("steps heard = %v", got)
	}
	if len(up.tools) != 0 {
		t.Errorf("Elk saw %q", up.tools)
	}
}

// An ordinary run's connector does not serve it: Elk answers, as for any
// tool it does not know.
func TestProxyLeavesSetBuildStepsToElkOutsideABuild(t *testing.T) {
	up := &fakeElk{}
	p := proxyFor(t, up)
	post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_build_steps","arguments":{"done":0,"total":2}}}`)
	if len(up.tools) != 1 || up.tools[0] != "set_build_steps" {
		t.Errorf("Elk saw %q", up.tools)
	}
}

// ask_person is answered by the proxy itself: a question reaches the build,
// an empty or overlong one is refused, and Elk sees none of them.
func TestProxyAnswersAskPerson(t *testing.T) {
	up := &fakeElk{}
	p := buildProxy(t, up)
	var got []string
	taking := true
	p.onQuestion = func(q askedQuestion) bool {
		if taking {
			got = append(got, q.Text)
		}
		return taking
	}
	call := func(args string) string {
		_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_person","arguments":`+args+`}}`)
		return body
	}
	if body := call(`{"question":"  Blue or green? ","run_id":"run-other"}`); !strings.Contains(body, "Asked. Stop here; the answer arrives as the next message.") ||
		strings.Contains(body, `"isError":true`) {
		t.Errorf("ask_person = %s", body)
	}
	long, _ := json.Marshal(map[string]string{"question": strings.Repeat("é", maxQuestionRunes+1)})
	for _, bad := range []string{`{"question":"  "}`, `{}`, `{"question":7}`, `{"question":null}`, string(long)} {
		if body := call(bad); !strings.Contains(body, "Not asked") || !strings.Contains(body, `"isError":true`) {
			t.Errorf("%.40s = %s, want a refusal", bad, body)
		}
	}
	taking = false
	if body := call(`{"question":"Still there?"}`); !strings.Contains(body, "Not asked: the build is ending.") {
		t.Errorf("a build that cannot take it = %s", body)
	}
	_, body := post(t, p.URL(), `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_person","arguments":{"question":"x"}}},{"jsonrpc":"2.0","id":2,"method":"tools/list"}]`)
	if !strings.Contains(body, "on its own") {
		t.Errorf("a batched ask_person = %s", body)
	}
	if len(got) != 1 || got[0] != "Blue or green?" {
		t.Errorf("questions heard = %q", got)
	}
	if len(up.tools) != 0 || len(up.methods) != 0 {
		t.Errorf("Elk saw %q %q", up.methods, up.tools)
	}
}

// An ordinary run's connector does not serve it: Elk answers.
func TestProxyLeavesAskPersonToElkOutsideABuild(t *testing.T) {
	up := &fakeElk{}
	p := proxyFor(t, up)
	post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_person","arguments":{"question":"x"}}}`)
	if len(up.tools) != 1 || up.tools[0] != "ask_person" {
		t.Errorf("Elk saw %q", up.tools)
	}
}

// ask_person may name whose call it is, from scout's seven responsibility
// verbs; the question stays the only required argument.
func TestAskPersonSchemaOffersKinds(t *testing.T) {
	up := &fakeElk{listRaw: `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`}
	p := buildProxy(t, up)
	_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var list struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]struct {
						Enum []string `json:"enum"`
					} `json:"properties"`
					Required []string `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	for _, tool := range list.Result.Tools {
		if tool.Name != askPerson {
			continue
		}
		kind, ok := tool.InputSchema.Properties["kind"]
		if !ok || strings.Join(kind.Enum, ",") != "owns,taste,technical,market,does,reviews,ships" {
			t.Errorf("kind = %+v, want the seven verbs in order", kind)
		}
		if strings.Join(tool.InputSchema.Required, ",") != "question" {
			t.Errorf("required = %q", tool.InputSchema.Required)
		}
		return
	}
	t.Fatalf("no ask_person in %s", body)
}

// A kind outside the seven is refused and nothing is posted; a null or empty
// kind is no kind, since some runtimes fill optional strings that way.
func TestAskPersonRefusesAnUnknownKind(t *testing.T) {
	p := buildProxy(t, &fakeElk{})
	var got []askedQuestion
	p.onQuestion = func(q askedQuestion) bool { got = append(got, q); return true }
	call := func(args string) string {
		_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_person","arguments":`+args+`}}`)
		return body
	}
	for _, bad := range []string{`{"question":"Blue?","kind":"design"}`, `{"question":"Blue?","kind":7}`, `{"question":"Blue?","kind":"Taste"}`} {
		if body := call(bad); !strings.Contains(body, "Not asked: kind must be one of owns, taste, technical, market, does, reviews or ships.") ||
			!strings.Contains(body, `"isError":true`) {
			t.Errorf("%s = %s, want the kind refusal", bad, body)
		}
	}
	if len(got) != 0 {
		t.Fatalf("refused questions were posted: %+v", got)
	}
	for _, args := range []string{`{"question":"Blue?","kind":"taste"}`, `{"question":"Blue?","kind":null}`, `{"question":"Blue?","kind":""}`} {
		if body := call(args); !strings.Contains(body, "Asked. Stop here") {
			t.Errorf("%s = %s", args, body)
		}
	}
	want := []askedQuestion{{"Blue?", "taste"}, {"Blue?", ""}, {"Blue?", ""}}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("heard %+v, want %+v", got, want)
	}
}
