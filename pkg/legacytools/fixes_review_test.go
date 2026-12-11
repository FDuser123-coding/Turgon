package legacytools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fduser123-coding/turgon/pkg/agent"
	"github.com/fduser123-coding/turgon/pkg/legacy"
)

// The sources' limit is 8 MB, and MCP over HTTP must take that much: the
// MCP SDK's own default body limit (4 MiB) must not refuse it first.
func TestMCPOverHTTPTakesSourcesUpToTheirLimit(t *testing.T) {
	auth := agent.GatewayAuth{Trusted: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	srv := httptest.NewServer(Handler(auth, "test", "", Options{}))
	defer srv.Close()
	who := map[string]string{"X-Agent-Id": "copilot", "X-On-Behalf-Of": "ada@example.com"}
	files := sources(t, "cobol/ORDCRT.cbl", "copy/ORDCOMM.cpy")
	// About 5 MB of DDL comments: under the 8 MB of sources allowed.
	big := strings.Repeat("-- a long comment line in a DDL file, kept as it is\n", 5<<20/52)
	if len(big) >= legacy.MaxSourceBytes {
		t.Fatal("the test's source is over the limit")
	}
	files = append(files, map[string]any{"name": "BIG.sql", "content": big})
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "copilot", Version: "1"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: headers{set: who, base: http.DefaultTransport}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "legacy_analyze", Arguments: map[string]any{"files": files}})
	if err != nil {
		t.Fatalf("5 MB of sources refused: %v", err)
	}
	if res.IsError {
		t.Fatalf("legacy_analyze: %s", text(res))
	}
}

// An agent's suggestion names an entity, which names the drafted mapping:
// one that is not a name is refused, as a program not in the sources is.
func TestSuggestionsWithAnEntityThatIsNotANameAreRefused(t *testing.T) {
	cs := local(t, Options{})
	bad := map[string]any{"operations": []any{map[string]any{
		"program": "ORDCRT", "operation": "create-order", "entity": "../../x", "risk": "high", "undo": "", "summary": "",
		"fields": []any{map[string]any{"target": "CUST-NO", "expression": "customerId", "confidence": 0.9, "rationale": ""}},
	}}}
	res, _ := call(t, cs, "legacy_analyze", map[string]any{"files": sources(t, "cobol/ORDCRT.cbl", "copy/ORDCOMM.cpy"), "suggestions": bad})
	if !res.IsError || !strings.Contains(text(res), "entity") {
		t.Fatalf("accepted: %s", text(res))
	}
}
