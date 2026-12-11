package console

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/fduser123-coding/turgon/pkg/legacy"
)

// AI agents (the AI agents page): the agents the console was started with,
// whether each can be asked, and its last check. Operators test an agent
// with Turgon's sample programs, and turn one off (and on) with a reason;
// both are audited. An agent turned off is not offered on the Legacy code
// page, and a request naming it is refused.

// AgentStore keeps the agents' state (Postgres).
type AgentStore interface {
	All(ctx context.Context) (map[string]legacy.AgentState, error)
	SetEnabled(ctx context.Context, name string, enabled bool, by, reason string) error
	Checked(ctx context.Context, r legacy.CheckResult) error
}

// AgentView is an agent as the AI agents page shows it.
type AgentView struct {
	legacy.AgentInfo
	legacy.AgentState
	// Usable is whether operators may pick it now: it opened and is enabled.
	Usable bool `json:"usable"`
}

// AgentStateRequest turns an agent on or off.
type AgentStateRequest struct {
	Agent   string `json:"agent"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason"`
}

// agentStates is every agent's state; without a store every agent is enabled.
func (s *Server) agentStates(ctx context.Context) (map[string]legacy.AgentState, error) {
	if s.cfg.AgentStates == nil {
		return map[string]legacy.AgentState{}, nil
	}
	return s.cfg.AgentStates.All(ctx)
}

func (s *Server) agentViews(ctx context.Context) ([]AgentView, error) {
	states, err := s.agentStates(ctx)
	if err != nil {
		return nil, err
	}
	out := []AgentView{}
	for _, a := range s.cfg.LegacyAgents {
		st, ok := states[a.Name]
		if !ok {
			st.Enabled = true
		}
		out = append(out, AgentView{AgentInfo: a.AgentInfo, AgentState: st, Usable: st.Enabled && a.Advisor != nil})
	}
	return out, nil
}

func (s *Server) agentsList(w http.ResponseWriter, r *http.Request) {
	views, err := s.agentViews(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "agents' state: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": views, "canChange": s.cfg.AgentStates != nil && s.cfg.Recorder != nil})
}

func (s *Server) agentFor(name string) *legacy.Agent {
	for i := range s.cfg.LegacyAgents {
		if s.cfg.LegacyAgents[i].Name == name {
			return &s.cfg.LegacyAgents[i]
		}
	}
	return nil
}

func (s *Server) agentsCheck(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can test AI agents")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "agent tests are audited: start the console with --database-url")
		return
	}
	var req struct {
		Agent string `json:"agent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	a := s.agentFor(req.Agent)
	switch {
	case a == nil:
		writeError(w, http.StatusNotFound, "no AI agent "+req.Agent+" on this console")
		return
	case a.Advisor == nil:
		writeError(w, http.StatusConflict, a.Name+" cannot be opened: "+a.Unavailable)
		return
	}
	// Turgon's sample programs go to the agent: recorded first, like any sources.
	d := sentTo(a)
	d["files"], d["for"] = []string{"ORDCOMM.cpy", "ORDCRT.cbl", "PRICECALC.cbl"}, "check"
	if _, err := s.record(user.ID, "legacy.sent-to-agent", d); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	res := legacy.Check(r.Context(), *a)
	if s.cfg.AgentStates != nil {
		if err := s.cfg.AgentStates.Checked(r.Context(), res); err != nil {
			writeError(w, http.StatusBadGateway, "agents' state: "+err.Error())
			return
		}
	}
	if _, err := s.record(user.ID, "legacy.agent-checked", map[string]any{
		"agent": a.Name, "ok": res.OK(), "suggest": res.Suggest.OK, "translate": res.Translate.OK,
	}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) agentsState(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can turn AI agents on or off")
		return
	}
	if s.cfg.AgentStates == nil || s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "turning agents on or off is kept and audited: start the console with --database-url")
		return
	}
	var req AgentStateRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	switch {
	case s.agentFor(req.Agent) == nil:
		writeError(w, http.StatusNotFound, "no AI agent "+req.Agent+" on this console")
		return
	case !req.Enabled && req.Reason == "":
		writeError(w, http.StatusBadRequest, "say why the agent is turned off: operators see it on the AI agents page")
		return
	case len(req.Reason) > 500:
		writeError(w, http.StatusBadRequest, "keep the reason under 500 characters")
		return
	}
	// Recorded first: the change is audited whatever happens to the store.
	if _, err := s.record(user.ID, "legacy.agent-state", map[string]any{"agent": req.Agent, "enabled": req.Enabled, "reason": req.Reason}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	if err := s.cfg.AgentStates.SetEnabled(r.Context(), req.Agent, req.Enabled, user.ID, req.Reason); err != nil {
		writeError(w, http.StatusBadGateway, "agents' state: "+err.Error())
		return
	}
	views, err := s.agentViews(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "agents' state: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": views, "canChange": true})
}
