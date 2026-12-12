package runner

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/codex"
	"github.com/elk-work/rein/internal/config"
)

func TestCodexRunConnectorIsDeclaredAndProxied(t *testing.T) {
	a := codex.New()
	cfg := config.Config{MCPServers: map[string]config.MCPServer{
		"elk": {URL: "https://example.invalid/personal"},
	}}
	l := resolveMCP(cfg, config.Queue{MCPServers: []string{"elk"}}, a)
	if len(l.servers) != 0 {
		t.Fatal("personal elk server was not reserved")
	}
	l.addRunConnector("https://example.invalid/upstream", a)
	if !l.connector || !slices.Contains(l.declared, "mcp:elk") {
		t.Fatalf("Codex connector not declared: %v", l.skipped)
	}
	for _, tool := range adapter.RunConnectorDeniedTools {
		if !slices.Contains(l.denied, "mcp__elk__"+tool) {
			t.Errorf("missing denial %s", tool)
		}
	}
	up := &fakeElk{}
	upstream := httptest.NewServer(up)
	defer upstream.Close()
	qr := &queueRunner{r: &Runner{}, mcp: l, elkToken: "test-only-token"}
	qr.r.opts.Config.Elk.MCPURL = upstream.URL
	spec := adapter.RunSpec{MCPServers: qr.mcpServersForRun(), DeniedTools: l.denied}
	proxy, err := qr.startRunConnector(&spec, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	cfgServer := spec.MCPServers["elk"].(map[string]any)
	if cfgServer["url"] != proxy.URL() || len(cfgServer) != 1 {
		t.Fatal("connector is not a plain per-run proxy URL")
	}
	_, body := post(t, proxy.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if !strings.Contains(body, "list_actions") || strings.Contains(body, "submit_deliverable") {
		t.Fatal("wrong filtered inventory")
	}
	_, body = post(t, proxy.URL(), `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"claim_run"}}`)
	if !strings.Contains(body, "error") {
		t.Fatal("denied call was accepted")
	}
}

// A build's session reaches V2's build door; a Do run's session stays on v1,
// whose tools its work order names; on a v1 endpoint a build keeps the
// narrower v1 allow-list, since Elk does not hold its calls to the build.
func TestRunConnectorPicksItsEndpoint(t *testing.T) {
	a := codex.New()
	l := resolveMCP(config.Config{}, config.Queue{}, a)
	l.addRunConnector("https://example.invalid/upstream", a)
	paths := map[string]*fakeElk{"/functions/v1/elk-mcp": {}, "/functions/v1/elk-mcp-v2": {}}
	mux := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { paths[r.URL.Path].ServeHTTP(w, r) }))
	defer mux.Close()
	v1, v2 := paths["/functions/v1/elk-mcp"], paths["/functions/v1/elk-mcp-v2"]
	start := func(endpoint string, allowed []string, run string) *elkProxy {
		qr := &queueRunner{r: &Runner{}, mcp: l, elkToken: "test-only-token"}
		qr.r.opts.Config.Elk.MCPURL = mux.URL + endpoint
		spec := adapter.RunSpec{}
		p, err := qr.startRunConnector(&spec, allowed, run)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	call := func(p *elkProxy, name string) string {
		_, body := post(t, p.URL(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":{}}}`)
		return body
	}

	call(start("/functions/v1/elk-mcp-v2", nil, ""), "list_actions")
	if len(v1.tools) != 1 || len(v2.tools) != 0 {
		t.Fatalf("a Do run's call reached v1 %d times and V2 %d times, want v1 once", len(v1.tools), len(v2.tools))
	}
	build := start("/functions/v1/elk-mcp-v2", BuildConnectorTools, "run-b")
	call(build, "search_elk")
	if len(v2.tools) != 1 || v2.buildRun[0] != "run-b" {
		t.Fatalf("a build's call reached V2 %d times naming %q, want once naming run-b", len(v2.tools), v2.buildRun)
	}
	old := start("/functions/v1/elk-mcp", BuildConnectorTools, "run-b")
	if !strings.Contains(call(old, "search_elk"), "not available in a build") {
		t.Error("a build on v1 reached search_elk")
	}
	call(old, "list_actions")
	if got := v1.tools[len(v1.tools)-1]; got != "list_actions" {
		t.Errorf("a build on v1 sent %q last, want list_actions", got)
	}
}
