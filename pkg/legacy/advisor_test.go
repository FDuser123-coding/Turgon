package legacy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// messagesAPI answers as the Messages API does, with the tool call given,
// and keeps the request.
func messagesAPI(t *testing.T, tool string, input any, got *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" || json.Unmarshal(body, got) != nil {
			http.Error(w, "unexpected", 400)
			return
		}
		in, _ := json.Marshal(input)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5", "stop_reason": "tool_use",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "", "signature": "sig"},
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": tool, "input": json.RawMessage(in)},
			},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 10},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestClaudeSuggest(t *testing.T) {
	var req map[string]any
	srv := messagesAPI(t, "propose_operations", map[string]any{"operations": []any{map[string]any{
		"program": "ORDCRT", "operation": "create-order", "entity": "SalesOrder", "risk": "high", "undo": "", "summary": "creates an order",
		"fields": []any{map[string]any{"target": "CUST-NO", "expression": "$number(customerId)", "confidence": 0.9, "rationale": "the customer"}},
	}}}, &req)
	c := Advise(NewClaude(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)))
	s, err := c.Suggest(context.Background(), analyzed(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Operations) != 1 || s.Operations[0].Fields[0].Expression != "$number(customerId)" {
		t.Fatalf("%+v", s)
	}
	if req["model"] != "claude-opus-5-5" || req["tool_choice"] != nil {
		t.Fatalf("request: model %v tool_choice %v", req["model"], req["tool_choice"])
	}
	if th, _ := req["thinking"].(map[string]any); th["type"] != "adaptive" {
		t.Fatalf("thinking: %v", req["thinking"])
	}
	tool := req["tools"].([]any)[0].(map[string]any)
	schema := tool["input_schema"].(map[string]any)
	if tool["strict"] != true || schema["additionalProperties"] != false || tool["name"] != "propose_operations" {
		t.Fatalf("tool: %v", tool)
	}
	// Only online programs are sent, with their interface and logic.
	prompt := req["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(prompt, "## ORDCRT") || !strings.Contains(prompt, "ORD-REF") || strings.Contains(prompt, "## NIGHTLY") {
		t.Fatalf("prompt:\n%s", prompt)
	}
}

func TestClaudeTranslate(t *testing.T) {
	var req map[string]any
	srv := messagesAPI(t, "translation", map[string]any{
		"body": `rec.put("RC", "00");`, "imports": []string{"java.util.List"},
		"cases":   []any{map[string]any{"name": "ok", "input": `{"QTY": 1}`, "expect": `{"RC": "00"}`}, map[string]any{"name": "bad", "input": "QTY=1", "expect": "{}"}},
		"unclear": []string{},
	}, &req)
	c := Advise(NewClaude(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)))
	tr, err := c.Translate(context.Background(), program(t, analyzed(t), "PRICECALC"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Cases) != 1 || tr.Cases[0].Expect["RC"] != "00" || len(tr.Unclear) != 1 || !strings.Contains(tr.Unclear[0], "case bad") {
		t.Fatalf("%+v", tr)
	}
	if !strings.Contains(req["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "COMPUTE LINE-TOTAL ROUNDED") {
		t.Fatal("the program's logic was not sent")
	}
}

// An answer without the tool call is an error, not an empty suggestion.
func TestClaudeNoToolCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"I cannot."}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()
	c := Advise(NewClaude(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)))
	if _, err := c.Suggest(context.Background(), analyzed(t)); err == nil || !strings.Contains(err.Error(), "without calling propose_operations") {
		t.Fatalf("%v", err)
	}
}
