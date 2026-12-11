package console

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/legacy"
)

// Legacy code (turgon legacy, in the console): an operator uploads a
// program's sources and gets the drafts `turgon legacy analyze` writes; a
// steward then approves or rejects each field of the mappings the agent
// proposed, and downloads the mapping with the approved fields marked.
// Nothing is saved to the catalog or deployed from here: the drafts go
// through review and the catalog's own process.

// LegacySource is an uploaded file.
type LegacySource = legacy.File

// LegacyAnalyzeRequest asks for drafts from uploaded sources.
type LegacyAnalyzeRequest struct {
	System    string `json:"system"`
	Transport string `json:"transport"`
	Encoding  string `json:"encoding"`
	// AI asks an AI agent: Agent names which of the console's (the first
	// when empty).
	AI    bool           `json:"ai"`
	Agent string         `json:"agent,omitempty"`
	Files []LegacySource `json:"files"`
}

// LegacyDraftMapping is a mapping the advisor drafted, with its fields.
type LegacyDraftMapping struct {
	Name   string                  `json:"name"`
	YAML   string                  `json:"yaml"`
	Fields []v1alpha1.FieldMapping `json:"fields"`
	// Signature is the console's HMAC of YAML: the review accepts only a
	// mapping this console drafted, unchanged.
	Signature string `json:"signature"`
}

// LegacyDrafts is what the analysis drafted.
type LegacyDrafts struct {
	Findings   *legacy.Findings     `json:"findings"`
	Connection string               `json:"connection,omitempty"`
	Mappings   []LegacyDraftMapping `json:"mappings"`
	Report     string               `json:"report"`
	// Error says why no connection could be drafted (no callable program);
	// the findings and report still say what was found.
	Error string `json:"error,omitempty"`
	AI    bool   `json:"ai"`
	// Agent is the agent that proposed the mappings.
	Agent string `json:"agent,omitempty"`
}

// LegacyMappingRequest is a steward's decisions on a drafted mapping.
type LegacyMappingRequest struct {
	YAML      string            `json:"yaml"`
	Signature string            `json:"signature"`
	Decisions map[string]string `json:"decisions"`
	Note      string            `json:"note,omitempty"`
}

const (
	legacyMaxFiles = legacy.MaxSources
	legacyMaxBytes = legacy.MaxSourceBytes
	// legacyBodyBytes leaves room for JSON escaping (every newline and quote
	// doubles): the 8 MB limit applies to the sources themselves.
	legacyBodyBytes = 2*legacyMaxBytes + 64<<10
)

var (
	systemName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// signDraft is the console's HMAC of a drafted mapping, under a key it
// draws at start: a review accepts only drafts this process made.
func (s *Server) signDraft(yaml []byte) string {
	mac := hmac.New(sha256.New, s.draftKey)
	mac.Write(yaml)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) legacyInfo(w http.ResponseWriter, r *http.Request) {
	views, err := s.agentViews(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "agents' state: "+err.Error())
		return
	}
	// Only the agents operators may pick: opened, and not turned off.
	agents := []legacy.AgentInfo{}
	for _, v := range views {
		if v.Usable {
			agents = append(agents, v.AgentInfo)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"aiAvailable": len(agents) > 0, "agents": agents})
}

// legacyAgent is the agent a request asks for: none without AI, the named
// one, or the first usable one. It refuses an agent turned off or that
// could not be opened.
func (s *Server) legacyAgent(ctx context.Context, ai bool, name string) (*legacy.Agent, string) {
	if !ai && name == "" {
		return nil, ""
	}
	if !ai {
		// Naming an agent sends the sources to it: say so, not by accident.
		return nil, "the request names agent " + name + " but not ai: set ai to send the sources to it"
	}
	views, err := s.agentViews(ctx)
	if err != nil {
		return nil, "agents' state: " + err.Error()
	}
	for i, v := range views {
		if name != "" && v.Name != name {
			continue
		}
		switch {
		case v.Usable:
			return &s.cfg.LegacyAgents[i], ""
		case name == "":
			continue
		case v.Unavailable != "":
			return nil, "AI agent " + name + " cannot be used: " + v.Unavailable
		default:
			return nil, "AI agent " + name + " is turned off: " + v.Reason
		}
	}
	if name == "" {
		return nil, "no AI agent is enabled on this console (start it with --legacy-agents or --legacy-ai, and see the AI agents page)"
	}
	return nil, "no AI agent " + name + " on this console"
}

// sentTo is what the audit log keeps of where sources went: never a key.
func sentTo(a *legacy.Agent) map[string]any {
	return map[string]any{"agent": a.Name, "provider": a.Provider, "model": a.Model, "host": a.Host, "private": a.Private}
}

func (s *Server) legacyAnalyze(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can analyze legacy sources")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "legacy analysis is audited: start the console with --database-url")
		return
	}
	var req LegacyAnalyzeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, legacyBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request (at most 8 MB of sources): "+err.Error())
		return
	}
	if req.System == "" {
		req.System = "legacy"
	}
	switch {
	case !systemName.MatchString(req.System):
		writeError(w, http.StatusBadRequest, "the system's name must be lower case letters, digits and hyphens")
		return
	case len(req.Files) == 0:
		writeError(w, http.StatusBadRequest, "add the programs' sources: COBOL (.cbl), copybooks (.cpy), SQL DDL (.sql) or RPG (.rpgle)")
		return
	case len(req.Files) > legacyMaxFiles:
		writeError(w, http.StatusBadRequest, "at most 200 files at a time")
		return
	case req.Transport != "" && req.Transport != "mq" && req.Transport != "dtaq":
		writeError(w, http.StatusBadRequest, "transport must be mq (z/OS CICS) or dtaq (IBM i)")
		return
	}
	agent, msg := s.legacyAgent(r.Context(), req.AI, req.Agent)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	dir, names, ok := writeSources(w, req.Files)
	if !ok {
		return
	}
	defer os.RemoveAll(dir)
	findings, err := legacy.Analyze(dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var sg *legacy.Suggestions
	out := LegacyDrafts{Findings: findings, Mappings: []LegacyDraftMapping{}}
	if agent != nil {
		// Recorded before the sources leave, whatever happens after.
		d := sentTo(agent)
		d["system"], d["files"], d["for"] = req.System, names, "suggest"
		if _, err := s.record(user.ID, "legacy.sent-to-agent", d); err != nil {
			writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
			return
		}
		if sg, err = agent.Advisor.Suggest(r.Context(), findings); err != nil {
			writeError(w, http.StatusBadGateway, agent.Name+": "+err.Error())
			return
		}
		out.AI, out.Agent = true, agent.Name
	}
	d, derr := legacy.MakeDraft(findings, sg, legacy.DraftOptions{System: req.System, Transport: req.Transport, Encoding: req.Encoding})
	if derr != nil {
		out.Error = derr.Error()
		out.Report = string(legacy.Report(findings, sg, legacy.DraftOptions{System: req.System, Transport: req.Transport, Encoding: req.Encoding}))
	} else {
		out.Connection, out.Report = string(d.Connection), string(d.Report)
		names := make([]string, 0, len(d.Mappings))
		for n := range d.Mappings {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			var m v1alpha1.Mapping
			if err := yaml.Unmarshal(d.Mappings[n], &m); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			out.Mappings = append(out.Mappings, LegacyDraftMapping{Name: n, YAML: string(d.Mappings[n]), Fields: m.Spec.Fields, Signature: s.signDraft(d.Mappings[n])})
		}
	}
	if _, err := s.record(user.ID, "legacy.analyzed", map[string]any{
		"system": req.System, "files": names, "programs": len(findings.Programs),
		// With an agent, the programs' source left for it.
		"sentTo": out.Agent, "mappings": len(out.Mappings),
	}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// writeSources writes uploaded sources to a new temporary directory, by
// base name, refusing other files and duplicates; it answers the request
// itself when it fails.
func writeSources(w http.ResponseWriter, files []LegacySource) (string, []string, bool) {
	dir, names, err := legacy.WriteSources(files)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", nil, false
	}
	return dir, names, true
}

// LegacyTranslateRequest asks for a program translated into a connector.
type LegacyTranslateRequest struct {
	Program string         `json:"program"`
	AI      bool           `json:"ai"`
	Agent   string         `json:"agent,omitempty"`
	Files   []LegacySource `json:"files"`
	// Copybook is the record's copybook, for a program without one.
	Copybook string `json:"copybook,omitempty"`
}

// LegacyModule is a translated connector module.
type LegacyModule struct {
	Name       string `json:"name"`
	Translated bool   `json:"translated"`
	// Agent is the agent that translated it.
	Agent  string            `json:"agent,omitempty"`
	Files  map[string]string `json:"files"`
	Review string            `json:"review"`
	// Zip is the module as a zip archive, base64-encoded, to download.
	Zip string `json:"zip"`
}

func (s *Server) legacyTranslate(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "only operators can translate legacy programs")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "legacy translation is audited: start the console with --database-url")
		return
	}
	var req LegacyTranslateRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, legacyBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request (at most 8 MB of sources): "+err.Error())
		return
	}
	switch {
	case len(req.Files) == 0 || len(req.Files) > legacyMaxFiles:
		writeError(w, http.StatusBadRequest, "send the program's sources, and its copybooks (1 to 200 files)")
		return
	}
	agent, msg := s.legacyAgent(r.Context(), req.AI, req.Agent)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	dir, names, ok := writeSources(w, req.Files)
	if !ok {
		return
	}
	defer os.RemoveAll(dir)
	findings, err := legacy.Analyze(dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var p *legacy.Program
	for i := range findings.Programs {
		if strings.EqualFold(findings.Programs[i].Name, req.Program) {
			p = &findings.Programs[i]
		}
	}
	if p == nil {
		writeError(w, http.StatusBadRequest, "no program "+req.Program+" in the sources")
		return
	}
	if strings.TrimSpace(req.Copybook) != "" {
		p.SetInterface(req.Copybook)
	}
	var t *legacy.Translation
	if agent != nil {
		d := sentTo(agent)
		d["program"], d["files"], d["for"] = p.Name, names, "translate"
		if _, err := s.record(user.ID, "legacy.sent-to-agent", d); err != nil {
			writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
			return
		}
		if t, err = agent.Advisor.Translate(r.Context(), *p); err != nil {
			writeError(w, http.StatusBadGateway, agent.Name+": "+err.Error())
			return
		}
	}
	m, err := legacy.Translate(*p, t)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	zipped, err := m.Zip()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := LegacyModule{Name: m.Name, Translated: m.Translated, Files: map[string]string{}, Review: string(m.Files["REVIEW.md"]),
		Zip: base64.StdEncoding.EncodeToString(zipped)}
	for path, data := range m.Files {
		out.Files[path] = string(data)
	}
	if agent != nil {
		out.Agent = agent.Name
	}
	if _, err := s.record(user.ID, "legacy.translated", map[string]any{
		"program": p.Name, "module": m.Name, "files": names, "sentTo": out.Agent, "translated": m.Translated,
	}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) legacyMapping(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !user.Has(RoleSteward) {
		writeError(w, http.StatusForbidden, "you are not a data steward")
		return
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "mapping reviews are audited: start the console with --database-url")
		return
	}
	var req LegacyMappingRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid review: "+err.Error())
		return
	}
	if !hmac.Equal([]byte(req.Signature), []byte(s.signDraft([]byte(req.YAML)))) {
		writeError(w, http.StatusBadRequest, "this is not a mapping this console drafted, unchanged: analyze the sources again")
		return
	}
	var m v1alpha1.Mapping
	if err := yaml.UnmarshalStrict([]byte(req.YAML), &m); err != nil {
		writeError(w, http.StatusBadRequest, "not a mapping: "+err.Error())
		return
	}
	if len(m.Spec.Fields) == 0 {
		writeError(w, http.StatusBadRequest, "the mapping has no fields to review")
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	var kept []v1alpha1.FieldMapping
	var rejected []string
	approved := map[string]string{} // target: the expression approved
	for _, f := range m.Spec.Fields {
		if f.Origin != v1alpha1.OriginAI {
			writeError(w, http.StatusBadRequest, f.Target+" was not proposed by the advisor (origin "+f.Origin+")")
			return
		}
		switch req.Decisions[f.Target] {
		case "approved":
			f.Approved = true
			kept = append(kept, f)
			approved[f.Target] = f.Expression
		case "rejected":
			rejected = append(rejected, f.Target)
		default:
			writeError(w, http.StatusBadRequest, f.Target+" has no decision: approve or reject every field")
			return
		}
	}
	if len(rejected) > 0 && req.Note == "" {
		writeError(w, http.StatusBadRequest, "say why the rejected fields are wrong, so they can be mapped by hand")
		return
	}
	if len(kept) == 0 {
		writeError(w, http.StatusBadRequest, "every field is rejected: there is no mapping left to download")
		return
	}
	m.Spec.Fields = kept
	if es := m.Validate(); len(es) > 0 {
		writeError(w, http.StatusBadRequest, es.Error())
		return
	}
	body, err := yaml.Marshal(m)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	head := "# Drafted by the advisor, reviewed by " + user.ID + " in the console: the approved\n# fields are marked; add it to the catalog through its usual review.\n"
	final := head + string(body)
	digest := sha256.Sum256([]byte(final))
	if _, err := s.record(user.ID, "legacy.mapping.reviewed", map[string]any{
		"mapping": m.Metadata.Name + "@" + m.Metadata.Version, "approved": approved, "rejected": rejected, "note": req.Note,
		"yamlSha256": hex.EncodeToString(digest[:]),
	}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": m.Metadata.Name, "yaml": final})
}
