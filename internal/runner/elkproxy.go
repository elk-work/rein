package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elk-work/rein/internal/elk"
)

// The Elk run connector's proxy (ark:rein#112).
//
// A run reaches Elk as its queue, on the queue's own run-scoped token. That is
// the token Rein claims and reports with, so the session must never hold it:
// with the token in the agent's environment, any shell command — the agent's
// own curl, a test script, a package's install hook — could call
// submit_deliverable, claim_run or rotate_own_token directly, and a deny list
// on the agent's MCP client stops only a well-behaved model (the review of
// elk-work/rein#52). So Rein holds the token and the session gets a loopback
// address instead: this proxy, one per run, listening on 127.0.0.1 behind a
// path secret that dies with the run. It forwards every MCP request to Elk with
// the queue's token, refuses a tools/call naming one of Rein's own tools, and
// leaves those tools out of tools/list. The refusal is enforced here, outside
// the session, whatever the session does.

// maxProxyBody bounds a request or response the proxy will buffer. Elk's MCP
// answers are JSON documents well under this; a larger one is refused rather
// than streamed past the filter.
const maxProxyBody = 8 << 20

// elkProxy is one run's loopback Elk connector.
type elkProxy struct {
	upstream string
	token    string
	denied   map[string]bool
	// allowed, when not nil, is a build's allow-list: every other tool, and
	// a call with no name, is refused, and tools/list shows only these.
	allowed map[string]bool
	// stamp is the build's run id, written over every call's run_id: one
	// Mac queue carries many builds, and a session names none of them.
	stamp string
	// onTasks hears a build's tasks from each finish_build_task reply.
	onTasks func([]elk.BuildTask)
	// onSteps hears each valid set_build_steps call, which the proxy answers
	// itself: Elk has no such tool.
	onSteps func(done, total int)
	// onQuestion hears each valid ask_person call, which the proxy answers
	// itself; false when the build can no longer take it.
	onQuestion func(askedQuestion) bool
	secret     string
	srv        *http.Server
	ln         net.Listener
	client     *http.Client
}

// startElkProxy listens on a fresh loopback port. upstream is the Elk MCP
// endpoint, token the queue's own, denied the bare tool names to refuse.
// A non-nil allowed refuses every tool but those (a build's), and a non-empty
// stampRunID is written over each allowed call's run_id.
func startElkProxy(upstream, token string, denied, allowed []string, stampRunID string) (*elkProxy, error) {
	if upstream == "" || token == "" {
		return nil, errors.New("no Elk endpoint or no queue token")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &elkProxy{
		upstream: upstream,
		token:    token,
		denied:   map[string]bool{},
		secret:   base64.RawURLEncoding.EncodeToString(b),
		ln:       ln,
		client:   &http.Client{Timeout: 5 * time.Minute},
	}
	for _, d := range denied {
		p.denied[d] = true
	}
	if allowed != nil {
		p.allowed = map[string]bool{}
		for _, a := range allowed {
			p.allowed[a] = true
		}
	}
	p.stamp = stampRunID
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// URL is the address the session is given. It carries no credential of Elk's:
// its path secret opens this proxy only, and only while the run lasts.
func (p *elkProxy) URL() string {
	return "http://" + p.ln.Addr().String() + "/" + p.secret
}

// Close stops the proxy; the URL stops answering at once.
func (p *elkProxy) Close() {
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if p.srv.Shutdown(ctx) != nil {
		// A call still in flight does not outlive the run.
		_ = p.srv.Close()
	}
}

// rpcMessage is what the proxy reads of a JSON-RPC message. It is decoded
// from exact keys (rpcFrom), never through a struct: Go matches struct fields
// case-insensitively, so {"name":"submit_deliverable","Name":"list_actions"}
// would read as list_actions here while Elk, which reads `name` exactly, runs
// submit_deliverable. For a key that appears twice both sides take the last.
type rpcMessage struct {
	ID     json.RawMessage
	Method string
	Tool   string
}

func rpcFrom(raw json.RawMessage) (rpcMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return rpcMessage{}, false
	}
	m := rpcMessage{ID: obj["id"]}
	if v, ok := obj["method"]; ok && json.Unmarshal(v, &m.Method) != nil {
		return rpcMessage{}, false
	}
	if v, ok := obj["params"]; ok && m.Method == "tools/call" {
		var params map[string]json.RawMessage
		if json.Unmarshal(v, &params) != nil {
			return rpcMessage{}, false
		}
		if n, ok := params["name"]; ok && json.Unmarshal(n, &m.Tool) != nil {
			return rpcMessage{}, false
		}
	}
	return m, true
}

func (p *elkProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/"+p.secret {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		// Elk's MCP is POST only; a GET for a server-sent stream is refused
		// the way Elk itself refuses it.
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxProxyBody+1))
	if err != nil || len(body) > maxProxyBody {
		http.Error(w, `{"error":"request too large or unreadable"}`, http.StatusRequestEntityTooLarge)
		return
	}

	msgs, ok := parseRPC(body)
	if !ok {
		// Not JSON-RPC Rein can read, so it cannot be shown to be harmless.
		http.Error(w, `{"error":"unreadable JSON-RPC request"}`, http.StatusBadRequest)
		return
	}
	listsTools, finishes := false, false
	for _, m := range msgs {
		if m.Method == "tools/list" {
			listsTools = true
		}
		if m.Method != "tools/call" {
			continue
		}
		// One refused call refuses the whole request: nothing in it is
		// forwarded, so a batch cannot smuggle a refused call past.
		if p.allowed != nil && (m.Tool == "" || !p.allowed[m.Tool]) {
			writeRPCErrorText(w, m.ID, "That tool is not available in a build.")
			return
		}
		if p.denied[m.Tool] {
			writeRPCError(w, m.ID, m.Tool)
			return
		}
		finishes = finishes || m.Tool == "finish_build_task"
		if m.Tool == setBuildSteps && p.allowed[setBuildSteps] {
			if len(msgs) > 1 {
				writeRPCErrorText(w, m.ID, "Call "+setBuildSteps+" on its own, not in a batch.")
				return
			}
			p.answerSteps(w, m.ID, body)
			return
		}
		if m.Tool == askPerson && p.allowed[askPerson] {
			if len(msgs) > 1 {
				writeRPCErrorText(w, m.ID, "Call "+askPerson+" on its own, not in a batch.")
				return
			}
			p.answerQuestion(w, m.ID, body)
			return
		}
	}
	if p.stamp != "" {
		if body, ok = stampRunID(body, p.stamp); !ok {
			http.Error(w, `{"error":"unreadable JSON-RPC request"}`, http.StatusBadRequest)
			return
		}
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, p.upstream, bytes.NewReader(body))
	if err != nil {
		http.Error(w, `{"error":"bad upstream"}`, http.StatusBadGateway)
		return
	}
	for _, h := range []string{"Content-Type", "Accept", "Mcp-Session-Id", "Mcp-Protocol-Version"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if p.stamp != "" {
		// V2's door 2: Elk lists only a build's tools and holds every call to
		// this run's live claim. The session never writes this request.
		req.Header.Set(BuildRunHeader, p.stamp)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		http.Error(w, `{"error":"Elk did not answer"}`, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyBody+1))
	if err != nil || len(out) > maxProxyBody {
		http.Error(w, `{"error":"Elk's answer was too large or unreadable"}`, http.StatusBadGateway)
		return
	}
	status := resp.StatusCode
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		// The queue's token was refused. A 401 with Elk's challenge would send
		// the agent's MCP client into a sign-in flow against this proxy; say
		// what happened instead.
		status = http.StatusBadGateway
		out = []byte(`{"error":"Elk refused this queue's credential; Rein's own claims will fail the same way"}`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(out)
		return
	}
	if listsTools {
		filtered, ok := p.filterToolsList(out, resp.Header.Get("Content-Type"))
		if !ok && p.allowed != nil {
			// Fail closed: a list the proxy cannot read is never shown whole.
			writeRPCErrorText(w, msgs[0].ID, "Elk's tool list could not be read.")
			return
		}
		out = filtered
	}
	if finishes && p.onTasks != nil {
		if ts, ok := tasksIn(out); ok {
			p.onTasks(ts)
		}
	}
	for _, h := range []string{"Content-Type", "Mcp-Session-Id"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

// parseRPC reads one JSON-RPC message or a batch. ok is false when the body
// is neither, or any message in it cannot be read.
func parseRPC(body []byte) ([]rpcMessage, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, false
	}
	var raws []json.RawMessage
	if trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &raws) != nil {
			return nil, false
		}
	} else {
		raws = []json.RawMessage{trimmed}
	}
	out := make([]rpcMessage, 0, len(raws))
	for _, raw := range raws {
		m, ok := rpcFrom(raw)
		if !ok {
			return nil, false
		}
		out = append(out, m)
	}
	return out, true
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, tool string) {
	writeRPCErrorText(w, id, "Rein reports this run, so "+tool+" is not available to it. "+
		"Finish the task and say what you did in your final message.")
}

func writeRPCErrorText(w http.ResponseWriter, id json.RawMessage, message string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	blob, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32601, "message": message},
	})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(blob)
}

// filterToolsList drops the tools a run may not call from a tools/list
// answer, in JSON or in a server-sent event's data lines. ok is false when
// some of it could not be read; that part is returned as it came, which a
// deny-list run accepts (its call refusal holds either way) and a build does
// not.
func (p *elkProxy) filterToolsList(out []byte, contentType string) ([]byte, bool) {
	if strings.HasPrefix(contentType, "text/event-stream") {
		all := true
		lines := strings.Split(string(out), "\n")
		for i, line := range lines {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				b, ok := p.filterMessages([]byte(strings.TrimSpace(data)))
				all = all && ok
				lines[i] = "data: " + string(b)
			}
		}
		return []byte(strings.Join(lines, "\n")), all
	}
	return p.filterMessages(out)
}

func (p *elkProxy) filterMessages(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw, false
	}
	var batch []map[string]any
	single := trimmed[0] != '['
	if single {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) != nil {
			return raw, false
		}
		batch = []map[string]any{m}
	} else if json.Unmarshal(trimmed, &batch) != nil {
		return raw, false
	}
	for _, m := range batch {
		if !p.filterOne(m) {
			return raw, false
		}
	}
	var v any = batch
	if single {
		v = batch[0]
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw, false
	}
	return b, true
}

// filterOne filters one message's tools; false when it holds a result whose
// tools cannot be read.
func (p *elkProxy) filterOne(m map[string]any) bool {
	result, ok := m["result"].(map[string]any)
	if !ok {
		return m["error"] != nil || p.allowed == nil
	}
	tools, ok := result["tools"].([]any)
	if !ok {
		return false
	}
	kept := []any{}
	for _, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			return false
		}
		name, _ := tm["name"].(string)
		if p.denied[name] || p.allowed != nil && !p.allowed[name] {
			continue
		}
		kept = append(kept, t)
	}
	if p.allowed[setBuildSteps] {
		kept = append(kept, setBuildStepsTool)
	}
	if p.allowed[askPerson] {
		kept = append(kept, askPersonTool)
	}
	result["tools"] = kept
	return true
}

// stampRunID writes runID over the run_id of every tools/call in body.
func stampRunID(body []byte, runID string) ([]byte, bool) {
	trimmed := bytes.TrimSpace(body)
	batch := trimmed[0] == '['
	var raws []map[string]json.RawMessage
	if batch {
		if json.Unmarshal(trimmed, &raws) != nil {
			return nil, false
		}
	} else {
		var one map[string]json.RawMessage
		if json.Unmarshal(trimmed, &one) != nil {
			return nil, false
		}
		raws = []map[string]json.RawMessage{one}
	}
	id, _ := json.Marshal(runID)
	for _, m := range raws {
		var method string
		_ = json.Unmarshal(m["method"], &method)
		if method != "tools/call" {
			continue
		}
		var params map[string]json.RawMessage
		if json.Unmarshal(m["params"], &params) != nil {
			return nil, false
		}
		var args map[string]json.RawMessage
		if a, ok := params["arguments"]; ok && json.Unmarshal(a, &args) != nil {
			return nil, false
		}
		if args == nil {
			args = map[string]json.RawMessage{}
		}
		args["run_id"] = id
		params["arguments"], _ = json.Marshal(args)
		m["params"], _ = json.Marshal(params)
	}
	var v any = raws
	if !batch {
		v = raws[0]
	}
	out, err := json.Marshal(v)
	return out, err == nil
}

// tasksIn reads a build's tasks from a finish_build_task reply (JSON or a
// server-sent event's data): the result's structuredContent.tasks.
func tasksIn(out []byte) ([]elk.BuildTask, bool) {
	for _, line := range append([]string{string(out)}, strings.Split(string(out), "\n")...) {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		var m struct {
			Result *struct {
				Structured *struct {
					Tasks []elk.BuildTask `json:"tasks"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &m) == nil && m.Result != nil && m.Result.Structured != nil && m.Result.Structured.Tasks != nil {
			return m.Result.Structured.Tasks, true
		}
	}
	return nil, false
}

// setBuildSteps is the build's own step counter, served by the proxy and never
// by Elk, so any agent with an MCP client can say "step N of M" the same way.
const setBuildSteps = "set_build_steps"

// BuildRunHeader names a build's run on every call its session makes
// (scout elk-mcp handler.ts BUILD_RUN_HEADER).
const BuildRunHeader = "Elk-Build-Run"

var setBuildStepsTool = map[string]any{
	"name": setBuildSteps,
	"description": "Say how far through the build's work you are: done steps finished of total. " +
		"Call it with done 0 when you plan the work, again as each step finishes, and with a new total if the plan changes.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"done":  map[string]any{"type": "integer", "minimum": 0, "maximum": 999},
			"total": map[string]any{"type": "integer", "minimum": 1, "maximum": 999},
		},
		"required": []string{"done", "total"},
	},
}

// answerSteps answers one set_build_steps call. The bounds are Elk's on
// action_runs.progress_step and progress_total (scout 0495); a pair outside
// them is refused and goes nowhere.
func (p *elkProxy) answerSteps(w http.ResponseWriter, id json.RawMessage, body []byte) {
	var msg struct {
		Params map[string]json.RawMessage `json:"params"`
	}
	var args map[string]json.RawMessage
	var done, total *int // nil for missing or null
	ok := json.Unmarshal(body, &msg) == nil &&
		json.Unmarshal(msg.Params["arguments"], &args) == nil &&
		json.Unmarshal(args["done"], &done) == nil && json.Unmarshal(args["total"], &total) == nil &&
		done != nil && total != nil && *total >= 1 && *total <= 999 && *done >= 0 && *done <= *total
	text := "Not recorded: send done and total as whole numbers, with total from 1 to 999 and done from 0 to total."
	if ok {
		text = fmt.Sprintf("Step %d of %d recorded.", *done, *total)
		if p.onSteps != nil {
			p.onSteps(*done, *total)
		}
	}
	writeRPCResult(w, id, text, !ok)
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, text string, isError bool) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	blob, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isError,
	}})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(blob)
}

// askPerson is a build's plain question to the person, served by the proxy
// and never by Elk, so any agent with an MCP client asks the same way. Rein
// posts it as the build's `question` (scout 0928), which puts the build in
// Needs you; the reply comes back as the next message.
const askPerson = "ask_person"

// maxQuestionRunes caps a question: one the person reads on a phone.
const maxQuestionRunes = 2000

// questionKinds are whose call a question may be: scout's
// private.responsibility_verbs() (0924), in its order.
var questionKinds = []string{"owns", "taste", "technical", "market", "does", "reviews", "ships"}

// askedQuestion is one ask_person call: the question, and whose call it is,
// "" for the person the agent builds with.
type askedQuestion struct {
	Text, Kind string
}

var askPersonTool = map[string]any{
	"name": askPerson,
	"description": "Ask the person a question only they can answer: a decision, a preference, something you cannot find out. " +
		"Then stop: their answer arrives as your next message.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{"type": "string", "minLength": 1, "maxLength": maxQuestionRunes},
			"kind": map[string]any{"type": "string", "enum": questionKinds,
				"description": "Whose call this is in the camp, when it is not only the person you build with: " +
					"owns, taste, technical, market, does, reviews or ships. Elk asks whoever holds it, " +
					"or the person you build with when nobody does."},
		},
		"required": []string{"question"},
	},
}

// answerQuestion answers one ask_person call.
func (p *elkProxy) answerQuestion(w http.ResponseWriter, id json.RawMessage, body []byte) {
	var msg struct {
		Params map[string]json.RawMessage `json:"params"`
	}
	var args map[string]json.RawMessage
	var q string
	ok := json.Unmarshal(body, &msg) == nil &&
		json.Unmarshal(msg.Params["arguments"], &args) == nil &&
		json.Unmarshal(args["question"], &q) == nil
	q = strings.TrimSpace(q)
	// A null or empty kind is no kind: some runtimes fill optional strings.
	var kind *string
	kindOK := len(args["kind"]) == 0 || json.Unmarshal(args["kind"], &kind) == nil &&
		(kind == nil || *kind == "" || slices.Contains(questionKinds, *kind))
	asked := askedQuestion{Text: q}
	if kind != nil {
		asked.Kind = *kind
	}
	switch {
	case !ok || q == "":
		writeRPCResult(w, id, "Not asked: send question as text.", true)
	case utf8.RuneCountInString(q) > maxQuestionRunes:
		writeRPCResult(w, id, fmt.Sprintf("Not asked: keep the question under %d characters.", maxQuestionRunes), true)
	case !kindOK:
		writeRPCResult(w, id, "Not asked: kind must be one of owns, taste, technical, market, does, reviews or ships.", true)
	case p.onQuestion == nil || !p.onQuestion(asked):
		writeRPCResult(w, id, "Not asked: the build is ending.", true)
	default:
		writeRPCResult(w, id, "Asked. Stop here; the answer arrives as the next message.", false)
	}
}
