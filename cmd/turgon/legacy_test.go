package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/legacy"
)

type cannedAdvisor struct{}

func (cannedAdvisor) Suggest(context.Context, *legacy.Findings) (*legacy.Suggestions, error) {
	return &legacy.Suggestions{Operations: []legacy.OperationSuggestion{{Program: "ORDCRT", Operation: "create-order", Entity: "SalesOrder", Risk: "high",
		Summary: "creates an order", Fields: []legacy.FieldMapping{{Target: "CUST-NO", Expression: "$number(customerId)", Confidence: 0.9}}}}}, nil
}

func (cannedAdvisor) Translate(context.Context, legacy.Program) (*legacy.Translation, error) {
	return &legacy.Translation{Body: `rec.put("RC", "00");`}, nil
}

// turgon legacy analyze drafts a connection, the advisor's mappings and a
// report; translate writes a connector module, never over existing files.
func TestLegacyCommands(t *testing.T) {
	old := openAgent
	openAgent = func(context.Context, string, string) (legacy.Agent, error) {
		return legacy.Agent{AgentInfo: legacy.AgentInfo{Name: "claude", Provider: "anthropic", Model: "claude-opus-5-5", Host: "api.anthropic.com"}, Advisor: cannedAdvisor{}}, nil
	}
	t.Cleanup(func() { openAgent = old })
	src := filepath.Join("..", "..", "pkg", "legacy", "testdata", "src")
	dir := t.TempDir()

	out, err := run(t, "legacy", "analyze", src, "--system", "zos-orders", "--out", dir, "--ai")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, f := range []string{"REPORT.md", "connections/zos-orders.yaml", "mappings/sales-order-to-ordcrt.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s: %v\n%s", f, err, out)
		}
	}
	if out, err := run(t, "legacy", "analyze", src, "--system", "zos-orders", "--out", dir); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrite: %v\n%s", err, out)
	}
	if out, err := run(t, "legacy", "analyze", src, "--json"); err != nil || !strings.Contains(out, `"name": "PRICECALC"`) {
		t.Fatalf("json: %v\n%s", err, out)
	}

	mod := filepath.Join(dir, "legacy-pricecalc")
	out, err = run(t, "legacy", "translate", src, "--program", "pricecalc", "--out", mod, "--ai")
	if err != nil || !strings.Contains(out, "translated by claude") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(mod, "REVIEW.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "legacy", "translate", src, "--program", "NOPE", "--out", mod); err == nil || !strings.Contains(err.Error(), "found: CUSTINQ, NIGHTLY, ORDCRT, ORDSTS, PRICECALC") {
		t.Fatalf("unknown program: %v", err)
	}
	// A batch program, with the record it works on given.
	cpy := filepath.Join(dir, "ordout.cpy")
	if err := os.WriteFile(cpy, []byte("       01  ORDOUT-REC.\n           05  ORDER-NO  PIC X(10).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = run(t, "legacy", "translate", src, "--program", "NIGHTLY", "--copybook", cpy, "--out", filepath.Join(dir, "legacy-nightly"))
	if err != nil || !strings.Contains(out, "scaffolded") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// An agents file picks another provider: here an OpenAI-compatible server
// in the network (as vLLM or Ollama serve), which gets the program and
// answers with the schema it was given.
func TestLegacyAgentsFile(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model          string `json:"model"`
			ResponseFormat struct {
				JSONSchema struct {
					Name string `json:"name"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "unexpected", 400)
			return
		}
		asked = append(asked, req.Model+":"+req.ResponseFormat.JSONSchema.Name)
		answer := `{"body": "rec.put(\"RC\", \"00\");", "imports": [], "cases": [], "unclear": []}`
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": answer}}}})
	}))
	defer srv.Close()
	dir := t.TempDir()
	agents := filepath.Join(dir, "agents.yaml")
	os.WriteFile(agents, []byte("agents:\n  - name: claude\n    provider: anthropic\n    model: claude-opus-5-5\n  - name: local\n    provider: openai\n    model: qwen-coder\n    private: true\n    baseURL: "+srv.URL+"/v1\n"), 0o600)
	src := filepath.Join("..", "..", "pkg", "legacy", "testdata", "src")
	out, err := run(t, "legacy", "translate", src, "--program", "pricecalc", "--out", filepath.Join(dir, "mod"), "--agents", agents, "--agent", "local")
	if err != nil || !strings.Contains(out, "translated by local") {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(asked) != 1 || asked[0] != "qwen-coder:translation" {
		t.Fatalf("asked: %v", asked)
	}
	if _, err := run(t, "legacy", "translate", src, "--program", "pricecalc", "--out", filepath.Join(dir, "mod2"), "--agents", agents, "--agent", "nope"); err == nil || !strings.Contains(err.Error(), "no agent nope") {
		t.Fatalf("unknown agent: %v", err)
	}
	if _, err := run(t, "legacy", "translate", src, "--program", "pricecalc", "--out", filepath.Join(dir, "mod3"), "--agent", "local"); err == nil || !strings.Contains(err.Error(), "needs --agents") {
		t.Fatalf("no file: %v", err)
	}
}

// check-agents asks each agent about the sample programs and fails if one
// answers unusably or cannot be opened.
func TestLegacyCheckAgents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ResponseFormat struct {
				JSONSchema struct {
					Name string `json:"name"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		answer := `{"body": "rec.put(\"RC\", \"00\");", "imports": [], "cases": [], "unclear": []}`
		if req.ResponseFormat.JSONSchema.Name == "propose_operations" {
			answer = `{"operations": [{"program": "ORDCRT", "operation": "create-order", "entity": "SalesOrder", "risk": "high", "undo": "", "summary": "",
				"fields": [{"target": "CUST-NO", "expression": "$number(customerId)", "confidence": 0.9, "rationale": ""}]}]}`
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": answer}}}})
	}))
	defer srv.Close()
	dir := t.TempDir()
	agents := filepath.Join(dir, "agents.yaml")
	os.WriteFile(agents, []byte("agents:\n  - {name: local, provider: openai, model: qwen, private: true, baseURL: '"+srv.URL+"/v1'}\n"+
		"  - {name: gemini, provider: gemini, model: m, apiKeyEnv: TURGON_TEST_UNSET_KEY}\n"), 0o600)
	out, err := run(t, "legacy", "check-agents", "--agents", agents, "--agent", "local")
	if err != nil || !strings.Contains(out, "ok   mappings") || !strings.Contains(out, "ORDCRT: create-order, 1 fields mapped") || !strings.Contains(out, "all 1 agents answered usably") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = run(t, "legacy", "check-agents", "--agents", agents)
	if err == nil || !strings.Contains(err.Error(), "1 of 2 agents failed") || !strings.Contains(out, "FAIL cannot open: agent gemini: TURGON_TEST_UNSET_KEY is not set") {
		t.Fatalf("%v\n%s", err, out)
	}
}
