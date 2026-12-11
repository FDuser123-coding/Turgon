package legacy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var operations = map[string]any{"operations": []any{map[string]any{
	"program": "ORDCRT", "operation": "create-order", "entity": "SalesOrder", "risk": "high", "undo": "ORDDEL", "summary": "creates an order",
	"fields": []any{map[string]any{"target": "CUST-NO", "expression": "$number(customerId)", "confidence": 0.9, "rationale": "the customer"}},
}}}

// fakeAPI serves one JSON answer on path and keeps the request's headers,
// query and body.
func fakeAPI(t *testing.T, path string, answer any, got *http.Request, body *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != path || json.Unmarshal(b, body) != nil {
			http.Error(w, `{"error":"unexpected `+r.URL.Path+`"}`, 404)
			return
		}
		*got = *r.Clone(context.Background())
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func checkSuggestions(t *testing.T, s *Suggestions) {
	t.Helper()
	if len(s.Operations) != 1 || s.Operations[0].Operation != "create-order" || s.Operations[0].Fields[0].Expression != "$number(customerId)" {
		t.Fatalf("suggestions: %+v", s)
	}
}

func TestOpenAICompatible(t *testing.T) {
	text, _ := json.Marshal(operations)
	var r http.Request
	var body map[string]any
	srv := fakeAPI(t, "/v1/chat/completions", map[string]any{"choices": []any{map[string]any{
		"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": string(text)},
	}}}, &r, &body)
	t.Setenv("LOCAL_KEY", "k-123")
	a, err := AgentConfig{Name: "local", Provider: "openai", Model: "llama3.3", BaseURL: srv.URL + "/v1", APIKeyEnv: "LOCAL_KEY", Private: true}.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.Advisor.Suggest(context.Background(), analyzed(t))
	if err != nil {
		t.Fatal(err)
	}
	checkSuggestions(t, s)
	if r.Header.Get("Authorization") != "Bearer k-123" || body["model"] != "llama3.3" {
		t.Fatalf("request: %v %v", r.Header, body["model"])
	}
	rf := body["response_format"].(map[string]any)["json_schema"].(map[string]any)
	if rf["name"] != "propose_operations" || rf["strict"] != true || rf["schema"].(map[string]any)["additionalProperties"] != false {
		t.Fatalf("response_format: %v", rf)
	}
	msgs := body["messages"].([]any)
	if !strings.Contains(msgs[1].(map[string]any)["content"].(string), "ORDCRT") {
		t.Fatal("the programs were not in the prompt")
	}
	if a.Host != strings.TrimPrefix(srv.URL, "http://") || !a.Private {
		t.Fatalf("info: %+v", a.AgentInfo)
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Fatal("a cap was sent without maxTokens")
	}
	capped, _ := AgentConfig{Name: "local", Provider: "openai", Model: "llama3.3", BaseURL: srv.URL + "/v1", Private: true, MaxTokens: 8000}.Open(context.Background())
	if _, err := capped.Advisor.Suggest(context.Background(), analyzed(t)); err != nil || body["max_completion_tokens"] != float64(8000) {
		t.Fatalf("cap: %v %v", body["max_completion_tokens"], err)
	}
}

func TestAzureOpenAI(t *testing.T) {
	text, _ := json.Marshal(operations)
	var r http.Request
	var body map[string]any
	srv := fakeAPI(t, "/openai/deployments/gpt/chat/completions", map[string]any{"choices": []any{map[string]any{
		"finish_reason": "stop", "message": map[string]any{"content": string(text)},
	}}}, &r, &body)
	t.Setenv("AZ_KEY", "az-1")
	cfg := AgentConfig{Name: "azure", Provider: "azure-openai", Model: "gpt", BaseURL: srv.URL + "/openai/deployments/gpt", APIKeyEnv: "AZ_KEY", APIVersion: "2024-10-21", Private: true}
	a, err := cfg.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.Advisor.Suggest(context.Background(), analyzed(t))
	if err != nil {
		t.Fatal(err)
	}
	checkSuggestions(t, s)
	if r.Header.Get("api-key") != "az-1" || r.Header.Get("Authorization") != "" || r.URL.Query().Get("api-version") != "2024-10-21" {
		t.Fatalf("request: %v %v", r.Header, r.URL)
	}
}

func TestOpenAIRefusalAndTruncation(t *testing.T) {
	for _, c := range []struct {
		msg  map[string]any
		stop string
		want string
	}{
		{map[string]any{"content": nil, "refusal": "I can't help with that."}, "stop", "declined: I can't help"},
		{map[string]any{"content": `{"operations": [`}, "length", "ran out of output tokens"},
		{map[string]any{"content": "not json"}, "stop", "not the JSON asked for"},
	} {
		var r http.Request
		var body map[string]any
		srv := fakeAPI(t, "/chat/completions", map[string]any{"choices": []any{map[string]any{"finish_reason": c.stop, "message": c.msg}}}, &r, &body)
		_, err := Advise(&OpenAI{BaseURL: srv.URL, Model: "m"}).Suggest(context.Background(), analyzed(t))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("want %q, got %v", c.want, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"invalid api key"}}`, 401)
	}))
	defer srv.Close()
	_, err := Advise(&OpenAI{BaseURL: srv.URL, Model: "m"}).Suggest(context.Background(), analyzed(t))
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("status: %v", err)
	}
}

func TestGemini(t *testing.T) {
	text, _ := json.Marshal(map[string]any{"body": "rec.put(\"PRICE\", 1);", "imports": []any{}, "unclear": []any{},
		"cases": []any{map[string]any{"name": "one", "input": `{"QTY": 1}`, "expect": `{"PRICE": 1}`}}})
	var r http.Request
	var body map[string]any
	srv := fakeAPI(t, "/v1beta/models/gemini-2.5-pro:generateContent", map[string]any{"candidates": []any{map[string]any{
		"finishReason": "STOP", "content": map[string]any{"role": "model", "parts": []any{
			map[string]any{"text": "thinking about it", "thought": true},
			map[string]any{"text": string(text)},
		}},
	}}}, &r, &body)
	t.Setenv("GEMINI_KEY", "g-1")
	a, err := AgentConfig{Name: "gemini", Provider: "gemini", Model: "gemini-2.5-pro", BaseURL: srv.URL + "/v1beta", APIKeyEnv: "GEMINI_KEY", Private: true}.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tr, err := a.Advisor.Translate(context.Background(), program(t, analyzed(t), "PRICECALC"))
	if err != nil {
		t.Fatal(err)
	}
	if tr.Body != `rec.put("PRICE", 1);` || len(tr.Cases) != 1 || tr.Cases[0].Expect["PRICE"] != float64(1) {
		t.Fatalf("translation: %+v", tr)
	}
	gc := body["generationConfig"].(map[string]any)
	if r.Header.Get("x-goog-api-key") != "g-1" || gc["responseMimeType"] != "application/json" || gc["responseJsonSchema"] == nil {
		t.Fatalf("request: %v %v", r.Header, gc)
	}
	if !strings.Contains(body["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string), "Turgon") {
		t.Fatal("no system instruction")
	}

	// A blocked prompt and a safety stop are errors, not answers.
	for _, ans := range []map[string]any{
		{"promptFeedback": map[string]any{"blockReason": "SAFETY"}},
		{"candidates": []any{map[string]any{"finishReason": "RECITATION", "content": map[string]any{"parts": []any{}}}}},
	} {
		srv := fakeAPI(t, "/models/m:generateContent", ans, &r, &body)
		if _, err := Advise(&Gemini{BaseURL: srv.URL, Model: "m"}).Suggest(context.Background(), analyzed(t)); err == nil {
			t.Fatalf("%v: no error", ans)
		}
	}
}

func TestVertexToken(t *testing.T) {
	text, _ := json.Marshal(operations)
	var r http.Request
	var body map[string]any
	srv := fakeAPI(t, "/v1/projects/p/locations/europe-west4/publishers/google/models/gemini-2.5-pro:generateContent",
		map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{map[string]any{"text": string(text)}}}}}}, &r, &body)
	g := &Gemini{BaseURL: srv.URL + "/v1/projects/p/locations/europe-west4/publishers/google", Model: "gemini-2.5-pro",
		Token: func(context.Context) (string, error) { return "ya29.tok", nil }}
	s, err := Advise(g).Suggest(context.Background(), analyzed(t))
	if err != nil {
		t.Fatal(err)
	}
	checkSuggestions(t, s)
	if r.Header.Get("Authorization") != "Bearer ya29.tok" || r.Header.Get("x-goog-api-key") != "" {
		t.Fatalf("headers: %v", r.Header)
	}
	info, err := AgentConfig{Name: "vertex", Provider: "vertex", Model: "gemini-2.5-pro", Project: "p", Location: "europe-west4"}.info()
	if err != nil || info.Host != "europe-west4-aiplatform.googleapis.com" {
		t.Fatalf("vertex info: %+v %v", info, err)
	}
}

func TestBedrock(t *testing.T) {
	var r http.Request
	var body map[string]any
	srv := fakeAPI(t, "/model/meta.llama3-3-70b-instruct-v1:0/converse", map[string]any{
		"output": map[string]any{"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"text": "Here it is."},
			map[string]any{"toolUse": map[string]any{"toolUseId": "t1", "name": "propose_operations", "input": operations}},
		}}},
		"stopReason": "tool_use", "usage": map[string]any{"inputTokens": 1, "outputTokens": 1, "totalTokens": 2},
		"metrics": map[string]any{"latencyMs": 1},
	}, &r, &body)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	a, err := AgentConfig{Name: "bedrock", Provider: "bedrock", Model: "meta.llama3-3-70b-instruct-v1:0", Region: "eu-central-1", BaseURL: srv.URL, Private: true}.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.Advisor.Suggest(context.Background(), analyzed(t))
	if err != nil {
		t.Fatal(err)
	}
	checkSuggestions(t, s)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDTEST/") || !strings.Contains(r.Header.Get("Authorization"), "/eu-central-1/bedrock/") {
		t.Fatalf("not signed for Bedrock: %v", r.Header.Get("Authorization"))
	}
	spec := body["toolConfig"].(map[string]any)["tools"].([]any)[0].(map[string]any)["toolSpec"].(map[string]any)
	if spec["name"] != "propose_operations" || spec["inputSchema"].(map[string]any)["json"] == nil {
		t.Fatalf("tool: %v", spec)
	}
	// No output cap asked of a model whose cap is not known: Bedrock refuses more than a model allows.
	if _, ok := body["inferenceConfig"]; ok {
		t.Fatalf("inferenceConfig sent without maxTokens: %v", body["inferenceConfig"])
	}
	a2, _ := AgentConfig{Name: "bedrock", Provider: "bedrock", Model: "meta.llama3-3-70b-instruct-v1:0", Region: "eu-central-1", BaseURL: srv.URL, Private: true, MaxTokens: 2048}.Open(context.Background())
	if _, err := a2.Advisor.Suggest(context.Background(), analyzed(t)); err != nil {
		t.Fatal(err)
	}
	if ic, _ := body["inferenceConfig"].(map[string]any); ic["maxTokens"] != float64(2048) {
		t.Fatalf("maxTokens: %v", body["inferenceConfig"])
	}
	if info, _ := (AgentConfig{Name: "b", Provider: "bedrock", Model: "m", Region: "us-east-1"}).info(); info.Host != "bedrock-runtime.us-east-1.amazonaws.com" {
		t.Fatalf("bedrock host: %v", info.Host)
	}
}

func TestLoadAgents(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "agents.yaml")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	agents, err := LoadAgents(write(`agents:
  - name: claude
    provider: anthropic
    model: claude-opus-5-5
  - name: local-llama
    provider: openai
    baseURL: http://ollama.internal:11434/v1
    model: llama3.3
    private: true
  - name: gemini
    provider: gemini
    model: gemini-2.5-pro
    apiKeyEnv: GEMINI_API_KEY
`))
	if err != nil || len(agents) != 3 || agents[1].BaseURL != "http://ollama.internal:11434/v1" {
		t.Fatalf("%+v %v", agents, err)
	}
	for _, c := range []struct{ yaml, want string }{
		{"agents: []", "no agents"},
		{"agents:\n  - {name: a, provider: openai, model: m}\n  - {name: a, provider: openai, model: m}", "listed twice"},
		{"agents:\n  - {name: A b, provider: openai, model: m}", "lowercase"},
		{"agents:\n  - {name: a, provider: cohere, model: m}", "not one of"},
		{"agents:\n  - {name: a, provider: openai}", "model is required"},
		{"agents:\n  - {name: a, provider: openai, model: m, baseURL: 'http://ollama:11434/v1'}", "only a private server"},
		{"agents:\n  - {name: a, provider: openai, model: m, baseURL: 'https://u:p@x.example/v1'}", "must not carry credentials"},
		{"agents:\n  - {name: a, provider: vertex, model: m}", "project and location"},
		{"agents:\n  - {name: a, provider: bedrock, model: m}", "region"},
		{"agents:\n  - {name: a, provider: azure-openai, model: m}", "needs baseURL"},
		{"agents:\n  - {name: a, provider: openai, model: m, apiKey: sk-123}", "unknown field"},
	} {
		if _, err := LoadAgents(write(c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: want %q, got %v", c.yaml, c.want, err)
		}
	}
	// A key named but not set is an error when the agent opens, not later.
	if _, err := (AgentConfig{Name: "g", Provider: "gemini", Model: "m", APIKeyEnv: "TURGON_TEST_UNSET_KEY"}).Open(context.Background()); err == nil || !strings.Contains(err.Error(), "TURGON_TEST_UNSET_KEY is not set") {
		t.Fatalf("unset key: %v", err)
	}
}

// Check asks an agent about the sample programs and says whether its
// answers are usable.
func TestCheck(t *testing.T) {
	ok := Agent{AgentInfo: AgentInfo{Name: "ok"}, Advisor: checkAdvisor{}}
	r := Check(context.Background(), ok)
	if !r.OK() || !strings.Contains(r.Suggest.Detail, "ORDCRT: create-order, 1 fields") || !strings.Contains(r.Translate.Detail, "legacy-pricecalc") {
		t.Fatalf("%+v", r)
	}
	bad := Agent{AgentInfo: AgentInfo{Name: "bad"}, Advisor: checkAdvisor{badExpr: true, emptyBody: true}}
	r = Check(context.Background(), bad)
	if r.Suggest.OK || !strings.Contains(r.Suggest.Error, "not JSONata") || r.Translate.OK || !strings.Contains(r.Translate.Error, "empty method body") {
		t.Fatalf("%+v", r)
	}
}

type checkAdvisor struct{ badExpr, emptyBody bool }

func (c checkAdvisor) Suggest(context.Context, *Findings) (*Suggestions, error) {
	expr := "$number(customerId)"
	if c.badExpr {
		expr = "$number(customerId"
	}
	return &Suggestions{Operations: []OperationSuggestion{{Program: "ORDCRT", Operation: "create-order", Fields: []FieldMapping{{Target: "CUST-NO", Expression: expr}}}}}, nil
}

func (c checkAdvisor) Translate(context.Context, Program) (*Translation, error) {
	if c.emptyBody {
		return &Translation{Body: " "}, nil
	}
	return &Translation{Body: `rec.put("RC", "00");`}, nil
}

// An agent whose key is not set is listed as unavailable, not an error.
func TestOpenAgentsListed(t *testing.T) {
	agents, err := OpenAgentsListed(context.Background(), []AgentConfig{
		{Name: "g", Provider: "gemini", Model: "m", APIKeyEnv: "TURGON_TEST_UNSET_KEY"},
		{Name: "local", Provider: "openai", Model: "m", BaseURL: "http://127.0.0.1:1/v1", Private: true},
	})
	if err != nil || len(agents) != 2 || agents[0].Advisor != nil || !strings.Contains(agents[0].Unavailable, "TURGON_TEST_UNSET_KEY is not set") ||
		agents[0].Credentials != "$TURGON_TEST_UNSET_KEY" || agents[1].Advisor == nil || agents[1].Credentials != "none" {
		t.Fatalf("%+v %v", agents, err)
	}
}
