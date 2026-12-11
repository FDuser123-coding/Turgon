package console

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/legacy"
)

type memAgents struct {
	mu sync.Mutex
	m  map[string]legacy.AgentState
}

func (a *memAgents) All(context.Context) (map[string]legacy.AgentState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]legacy.AgentState{}
	for k, v := range a.m {
		out[k] = v
	}
	return out, nil
}

func (a *memAgents) SetEnabled(_ context.Context, name string, enabled bool, by, reason string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.m[name]
	if !ok {
		st = legacy.AgentState{}
	}
	now := time.Now()
	st.Enabled, st.ChangedBy, st.ChangedAt, st.Reason = enabled, by, &now, reason
	a.m[name] = st
	return nil
}

func (a *memAgents) Checked(_ context.Context, r legacy.CheckResult) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.m[r.Agent]
	if !ok {
		st.Enabled = true
	}
	st.LastCheck = &r
	a.m[r.Agent] = st
	return nil
}

// The AI agents page lists every agent with where its credentials come
// from; an operator tests one with the sample programs and turns one off
// with a reason, after which the Legacy code page neither offers nor
// accepts it. Everything is audited.
func TestAgentsPage(t *testing.T) {
	var log bytes.Buffer
	store := &memAgents{m: map[string]legacy.AgentState{}}
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Recorder: audit.New(&log), AgentStates: store, LegacyAgents: []legacy.Agent{
		{AgentInfo: legacy.AgentInfo{Name: "local-llama", Provider: "openai", Model: "llama3.3", Host: "ollama.internal:11434", Private: true, Credentials: "none"}, Advisor: cannedAdvisor{}},
		{AgentInfo: legacy.AgentInfo{Name: "gemini", Provider: "gemini", Model: "gemini-2.5-pro", Host: "generativelanguage.googleapis.com", Credentials: "$GEMINI_API_KEY",
			Unavailable: "agent gemini: GEMINI_API_KEY is not set"}},
	}})
	op, viewer := as("olga@example.com", "turgon-operators"), as("vera@example.com", "sales")
	list := func() []AgentView {
		t.Helper()
		rec := do(t, s, "GET", "/api/legacy/agents", "", viewer)
		var out struct{ Agents []AgentView }
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return out.Agents
	}
	if v := list(); len(v) != 2 || !v[0].Usable || v[1].Usable || v[1].Credentials != "$GEMINI_API_KEY" || !strings.Contains(v[1].Unavailable, "GEMINI_API_KEY is not set") {
		t.Fatalf("%+v", v)
	}
	// The Legacy code page offers only the usable one.
	if rec := do(t, s, "GET", "/api/legacy", "", viewer); strings.Contains(rec.Body.String(), "gemini") {
		t.Fatalf("offered an unusable agent: %s", rec.Body)
	}

	// A test: operators only, audited, kept.
	if rec := do(t, s, "POST", "/api/legacy/agents/check", `{"agent":"local-llama"}`, viewer); rec.Code != 403 {
		t.Fatalf("a viewer tested: %d", rec.Code)
	}
	rec := do(t, s, "POST", "/api/legacy/agents/check", `{"agent":"local-llama"}`, op)
	var res legacy.CheckResult
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &res) != nil || !res.Suggest.OK || !res.Translate.OK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if v := list(); v[0].LastCheck == nil || !v[0].LastCheck.Suggest.OK {
		t.Fatalf("check not kept: %+v", v[0])
	}
	if !strings.Contains(log.String(), `"for":"check"`) || !strings.Contains(log.String(), `"legacy.agent-checked"`) {
		t.Fatalf("audit: %s", log.String())
	}
	if rec := do(t, s, "POST", "/api/legacy/agents/check", `{"agent":"gemini"}`, op); rec.Code != 409 || !strings.Contains(rec.Body.String(), "GEMINI_API_KEY") {
		t.Fatalf("unusable: %d %s", rec.Code, rec.Body)
	}

	// Turning one off needs a reason; then the Legacy code page refuses it.
	if rec := do(t, s, "POST", "/api/legacy/agents/state", `{"agent":"local-llama","enabled":false}`, op); rec.Code != 400 {
		t.Fatalf("no reason: %d", rec.Code)
	}
	if rec := do(t, s, "POST", "/api/legacy/agents/state", `{"agent":"local-llama","enabled":false,"reason":"GPU node down"}`, viewer); rec.Code != 403 {
		t.Fatalf("a viewer changed it: %d", rec.Code)
	}
	if rec := do(t, s, "POST", "/api/legacy/agents/state", `{"agent":"local-llama","enabled":false,"reason":"GPU node down"}`, op); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"usable":false`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(log.String(), `"legacy.agent-state"`) || !strings.Contains(log.String(), "GPU node down") {
		t.Fatalf("audit: %s", log.String())
	}
	up, _ := json.Marshal(LegacyAnalyzeRequest{AI: true, Agent: "local-llama", Files: []LegacySource{{Name: "A.cbl", Content: "x"}}})
	if rec := do(t, s, "POST", "/api/legacy/analyze", string(up), op); rec.Code != 400 || !strings.Contains(rec.Body.String(), "turned off: GPU node down") {
		t.Fatalf("a turned-off agent was used: %d %s", rec.Code, rec.Body)
	}
	up, _ = json.Marshal(LegacyAnalyzeRequest{Agent: "local-llama", Files: []LegacySource{{Name: "A.cbl", Content: "x"}}})
	if rec := do(t, s, "POST", "/api/legacy/analyze", string(up), op); rec.Code != 400 || !strings.Contains(rec.Body.String(), "set ai") {
		t.Fatalf("an agent named without ai: %d %s", rec.Code, rec.Body)
	}
	up, _ = json.Marshal(LegacyAnalyzeRequest{AI: true, Files: []LegacySource{{Name: "A.cbl", Content: "x"}}})
	if rec := do(t, s, "POST", "/api/legacy/analyze", string(up), op); rec.Code != 400 || !strings.Contains(rec.Body.String(), "no AI agent is enabled") {
		t.Fatalf("no usable agent: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, s, "POST", "/api/legacy/agents/state", `{"agent":"local-llama","enabled":true}`, op); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"usable":true`) {
		t.Fatalf("back on: %d %s", rec.Code, rec.Body)
	}
}
