package legacytools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2aclient"
	"github.com/a2aproject/a2a-go/a2aclient/agentcard"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fduser123-coding/turgon/pkg/agent"
	"github.com/fduser123-coding/turgon/pkg/audit"
)

func sources(t *testing.T, paths ...string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join("..", "legacy", "testdata", "src", p))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, map[string]any{"name": filepath.Base(p), "content": string(b)})
	}
	return out
}

var suggestions = map[string]any{"operations": []any{map[string]any{
	"program": "ORDCRT", "operation": "create-order", "entity": "SalesOrder", "risk": "high", "undo": "", "summary": "creates an order",
	"fields": []any{map[string]any{"target": "CUST-NO", "expression": "$number(customerId)", "confidence": 0.9, "rationale": "the customer"}},
}}}

func local(t *testing.T, opts Options) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := NewMCPServer("test", opts).Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "copilot", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		json.Unmarshal(b, &out)
	}
	return res, out
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

// An agent that starts turgon legacy serve as a local tool reads the
// programs, then hands back its reading and gets the mappings drafted.
func TestAnalyzeOverMCP(t *testing.T) {
	var log bytes.Buffer
	cs := local(t, Options{Audit: audit.New(&log)})
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 2 || tools.Tools[0].Name != "legacy_analyze" || tools.Tools[0].InputSchema == nil {
		t.Fatalf("tools: %+v %v", tools, err)
	}
	files := sources(t, "cobol/ORDCRT.cbl", "copy/ORDCOMM.cpy", "cobol/PRICECALC.cbl")
	res, out := call(t, cs, "legacy_analyze", map[string]any{"files": files, "system": "zos-orders"})
	if res.IsError || !strings.Contains(out["connection"].(string), "ordcrt:") || out["mappings"] != nil {
		t.Fatalf("%v %s", out, text(res))
	}
	var logic string
	for _, p := range out["programs"].([]any) {
		if p.(map[string]any)["name"] == "ORDCRT" {
			logic, _ = p.(map[string]any)["logic"].(string)
		}
	}
	if !strings.Contains(logic, "EXEC SQL") && !strings.Contains(logic, "MOVE") {
		t.Fatalf("the program's logic is not there to read: %q", logic)
	}

	res, out = call(t, cs, "legacy_analyze", map[string]any{"files": files, "system": "zos-orders", "suggestions": suggestions})
	if res.IsError {
		t.Fatal(text(res))
	}
	m, _ := out["mappings"].(map[string]any)["sales-order-to-ordcrt"].(string)
	if !strings.Contains(m, "$number(customerId)") || !strings.Contains(m, "origin: ai") {
		t.Fatalf("mapping: %v", out["mappings"])
	}
	if !strings.Contains(log.String(), `"legacy.tool.analyze"`) || !strings.Contains(log.String(), `"actor":"local`) || !strings.Contains(log.String(), `"suggestions":true`) {
		t.Fatalf("audit: %s", log.String())
	}

	// Suggestions are checked: a program that is not there, an expression
	// that is not JSONata.
	bad := map[string]any{"operations": []any{map[string]any{"program": "NOPE", "operation": "x", "entity": "SalesOrder", "risk": "high", "undo": "", "summary": "", "fields": []any{}}}}
	if res, _ := call(t, cs, "legacy_analyze", map[string]any{"files": files, "suggestions": bad}); !res.IsError || !strings.Contains(text(res), "not in the sources: NOPE") {
		t.Fatalf("unknown program: %s", text(res))
	}
	bad = map[string]any{"operations": []any{map[string]any{"program": "ORDCRT", "operation": "x", "entity": "SalesOrder", "risk": "high", "undo": "", "summary": "",
		"fields": []any{map[string]any{"target": "CUST-NO", "expression": "$number(customerId", "confidence": 1, "rationale": ""}}}}}
	if res, _ := call(t, cs, "legacy_analyze", map[string]any{"files": files, "suggestions": bad}); !res.IsError || !strings.Contains(text(res), "CUST-NO") {
		t.Fatalf("bad expression: %s", text(res))
	}
	// Only sources, by their base names.
	if res, _ := call(t, cs, "legacy_analyze", map[string]any{"files": []any{map[string]any{"name": "../../etc/passwd", "content": "x"}}}); !res.IsError {
		t.Fatal("a non-source was read")
	}
}

// The agent asks for the scaffold, reads the logic, and sends its Java.
func TestTranslateOverMCP(t *testing.T) {
	cs := local(t, Options{})
	files := sources(t, "cobol/PRICECALC.cbl")
	res, out := call(t, cs, "legacy_translate", map[string]any{"files": files, "program": "pricecalc"})
	if res.IsError || out["translated"] != false || out["module"] != "legacy-pricecalc" {
		t.Fatalf("%v %s", out, text(res))
	}
	prog := out["files"].(map[string]any)["src/main/java/dev/turgon/connector/legacy/pricecalc/PricecalcProgram.java"].(string)
	if !strings.Contains(prog, "is not translated yet") {
		t.Fatalf("scaffold: %s", prog)
	}
	res, out = call(t, cs, "legacy_translate", map[string]any{"files": files, "program": "PRICECALC", "translation": map[string]any{
		"body": `rec.put("RC", "00");`, "imports": []any{}, "unclear": []any{"rounding"},
		"cases": []any{map[string]any{"name": "ok", "input": map[string]any{"QTY": 1}, "expect": map[string]any{"RC": "00"}}},
	}})
	if res.IsError || out["translated"] != true || !strings.Contains(out["review"].(string), "rounding") {
		t.Fatalf("%v %s", out, text(res))
	}
	if res, _ := call(t, cs, "legacy_translate", map[string]any{"files": files, "program": "NOPE"}); !res.IsError || !strings.Contains(text(res), "found: PRICECALC") {
		t.Fatalf("unknown program: %s", text(res))
	}
	if res, _ := call(t, cs, "legacy_translate", map[string]any{"files": files, "program": "PRICECALC", "translation": map[string]any{"body": " ", "imports": []any{}, "unclear": []any{}, "cases": []any{}}}); !res.IsError {
		t.Fatal("an empty translation was taken")
	}
}

type headers struct {
	set  map[string]string
	base http.RoundTripper
}

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.set {
		r.Header.Set(k, v)
	}
	return h.base.RoundTrip(r)
}

// Over HTTP, agents come through the gateway: MCP and A2A, audited as the
// agent and the person it acts for; nobody else gets in.
func TestHTTP(t *testing.T) {
	var log bytes.Buffer
	auth := agent.GatewayAuth{Trusted: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	srv := httptest.NewServer(Handler(auth, "test", "", Options{Audit: audit.New(&log)}))
	defer srv.Close()
	who := map[string]string{"X-Agent-Id": "copilot", "X-On-Behalf-Of": "ada@example.com", "X-Agent-Roles": "integration-reader"}
	hc := &http.Client{Transport: headers{set: who, base: http.DefaultTransport}}
	files := sources(t, "cobol/ORDCRT.cbl", "copy/ORDCOMM.cpy")

	// MCP, and a caller who forged the actor header is still who the gateway says.
	forged := map[string]string{"X-Agent-Id": "copilot", "X-On-Behalf-Of": "ada@example.com", actorHeader: "root"}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "copilot", Version: "1"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: headers{set: forged, base: http.DefaultTransport}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if res, out := call(t, cs, "legacy_analyze", map[string]any{"files": files}); res.IsError || out["connection"] == "" {
		t.Fatalf("mcp: %s", text(res))
	}
	if !strings.Contains(log.String(), `"actor":"copilot for ada@example.com"`) || strings.Contains(log.String(), `"actor":"root"`) {
		t.Fatalf("audit: %s", log.String())
	}

	// A2A.
	card, err := agentcard.NewResolver(hc).Resolve(context.Background(), srv.URL+"/a2a")
	if err != nil || len(card.Skills) != 2 || card.URL != srv.URL+"/a2a" {
		t.Fatalf("card: %+v %v", card, err)
	}
	c, err := a2aclient.NewFromCard(context.Background(), card, a2aclient.WithJSONRPCTransport(hc))
	if err != nil {
		t.Fatal(err)
	}
	ask := func(skill string, args map[string]any) map[string]any {
		t.Helper()
		res, err := c.SendMessage(context.Background(), &a2a.MessageSendParams{Message: a2a.NewMessage(a2a.MessageRoleUser,
			a2a.DataPart{Data: map[string]any{"skill": skill, "arguments": args}})})
		if err != nil {
			t.Fatal(err)
		}
		m, ok := res.(*a2a.Message)
		if !ok {
			t.Fatalf("answer: %T", res)
		}
		for _, p := range m.Parts {
			switch p := p.(type) {
			case a2a.DataPart:
				return p.Data
			case a2a.TextPart:
				return map[string]any{"error": p.Text}
			}
		}
		return nil
	}
	out := ask("legacy_analyze", map[string]any{"files": files, "suggestions": suggestions})
	if !strings.Contains(out["mappings"].(map[string]any)["sales-order-to-ordcrt"].(string), "$number(customerId)") {
		t.Fatalf("a2a: %v", out)
	}
	if !strings.Contains(log.String(), `"via":"a2a"`) {
		t.Fatalf("audit: %s", log.String())
	}
	if out := ask("legacy_delete", map[string]any{}); !strings.Contains(out["error"].(string), "no skill") {
		t.Fatalf("unknown skill: %v", out)
	}
	if out := ask("legacy_analyze", map[string]any{"files": files, "sql": "drop"}); !strings.Contains(out["error"].(string), "unknown field") {
		t.Fatalf("unknown argument: %v", out)
	}

	// Without the gateway's headers, nothing.
	for _, path := range []string{"/mcp", "/a2a", "/a2a/.well-known/agent-card.json"} {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader("{}"))
		if err != nil || resp.StatusCode != 401 {
			t.Fatalf("%s: %v %v", path, resp.StatusCode, err)
		}
	}
}
