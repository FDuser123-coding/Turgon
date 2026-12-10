package console

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/legacy"
)

// Legacy code (turgon legacy, in the console): an operator uploads a
// program's sources and gets the drafts `turgon legacy analyze` writes; a
// steward then approves or rejects each field of the mappings Claude
// proposed, and downloads the mapping with the approved fields marked.
// Nothing is saved to the catalog or deployed from here: the drafts go
// through review and the catalog's own process.

// LegacySource is an uploaded file.
type LegacySource struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// LegacyAnalyzeRequest asks for drafts from uploaded sources.
type LegacyAnalyzeRequest struct {
	System    string         `json:"system"`
	Transport string         `json:"transport"`
	Encoding  string         `json:"encoding"`
	AI        bool           `json:"ai"`
	Files     []LegacySource `json:"files"`
}

// LegacyDraftMapping is a mapping the advisor drafted, with its fields.
type LegacyDraftMapping struct {
	Name   string                  `json:"name"`
	YAML   string                  `json:"yaml"`
	Fields []v1alpha1.FieldMapping `json:"fields"`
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
}

// LegacyMappingRequest is a steward's decisions on a drafted mapping.
type LegacyMappingRequest struct {
	YAML      string            `json:"yaml"`
	Decisions map[string]string `json:"decisions"`
	Note      string            `json:"note,omitempty"`
}

const (
	legacyMaxFiles = 200
	legacyMaxBytes = 8 << 20
)

var (
	legacyExt  = map[string]bool{".cbl": true, ".cob": true, ".cobol": true, ".cpy": true, ".copy": true, ".cbx": true, ".sql": true, ".ddl": true, ".rpgle": true, ".sqlrpgle": true, ".rpg": true}
	systemName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

func (s *Server) legacyInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"aiAvailable": s.cfg.LegacyAdvisor != nil})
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
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, legacyMaxBytes+64<<10))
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
	case req.AI && s.cfg.LegacyAdvisor == nil:
		writeError(w, http.StatusBadRequest, "Claude is not enabled on this console (start it with --legacy-ai)")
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
	if req.AI {
		if sg, err = s.cfg.LegacyAdvisor.Suggest(r.Context(), findings); err != nil {
			writeError(w, http.StatusBadGateway, "Claude: "+err.Error())
			return
		}
	}
	out := LegacyDrafts{Findings: findings, AI: req.AI, Mappings: []LegacyDraftMapping{}}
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
			out.Mappings = append(out.Mappings, LegacyDraftMapping{Name: n, YAML: string(d.Mappings[n]), Fields: m.Spec.Fields})
		}
	}
	files := make([]string, 0, len(names))
	for n := range names {
		files = append(files, n)
	}
	sort.Strings(files)
	if _, err := s.record(user.ID, "legacy.analyzed", map[string]any{
		"system": req.System, "files": files, "programs": len(findings.Programs),
		// With Claude, the programs' source left for the Claude API.
		"sentToClaude": req.AI, "mappings": len(out.Mappings),
	}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// writeSources writes uploaded sources to a new temporary directory, by
// base name, refusing other files and duplicates; it answers the request
// itself when it fails.
func writeSources(w http.ResponseWriter, files []LegacySource) (string, map[string]bool, bool) {
	dir, err := os.MkdirTemp("", "turgon-legacy-")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return "", nil, false
	}
	names := map[string]bool{}
	for _, f := range files {
		// The base name only: an upload names no directory.
		name := filepath.Base(strings.ReplaceAll(f.Name, `\`, "/"))
		msg := ""
		switch {
		case !legacyExt[strings.ToLower(filepath.Ext(name))] || strings.HasPrefix(name, "."):
			msg = name + ": not a COBOL, copybook, SQL or RPG source (.cbl, .cpy, .sql, .rpgle...)"
		case names[strings.ToLower(name)]:
			msg = name + " is uploaded twice"
		}
		if msg == "" {
			names[strings.ToLower(name)] = true
			if err := os.WriteFile(filepath.Join(dir, name), []byte(f.Content), 0o600); err != nil {
				msg = err.Error()
			}
		}
		if msg != "" {
			os.RemoveAll(dir)
			writeError(w, http.StatusBadRequest, msg)
			return "", nil, false
		}
	}
	return dir, names, true
}

// LegacyTranslateRequest asks for a program translated into a connector.
type LegacyTranslateRequest struct {
	Program string         `json:"program"`
	AI      bool           `json:"ai"`
	Files   []LegacySource `json:"files"`
	// Copybook is the record's copybook, for a program without one.
	Copybook string `json:"copybook,omitempty"`
}

// LegacyModule is a translated connector module.
type LegacyModule struct {
	Name       string            `json:"name"`
	Translated bool              `json:"translated"`
	Files      map[string]string `json:"files"`
	Review     string            `json:"review"`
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
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, legacyMaxBytes+64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request (at most 8 MB of sources): "+err.Error())
		return
	}
	switch {
	case len(req.Files) == 0 || len(req.Files) > legacyMaxFiles:
		writeError(w, http.StatusBadRequest, "send the program's sources, and its copybooks (1 to 200 files)")
		return
	case req.AI && s.cfg.LegacyAdvisor == nil:
		writeError(w, http.StatusBadRequest, "Claude is not enabled on this console (start it with --legacy-ai)")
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
		p.Interface = legacy.Source(req.Copybook)
	}
	var t *legacy.Translation
	if req.AI {
		if t, err = s.cfg.LegacyAdvisor.Translate(r.Context(), *p); err != nil {
			writeError(w, http.StatusBadGateway, "Claude: "+err.Error())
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
	files := make([]string, 0, len(names))
	for n := range names {
		files = append(files, n)
	}
	sort.Strings(files)
	if _, err := s.record(user.ID, "legacy.translated", map[string]any{
		"program": p.Name, "module": m.Name, "files": files, "sentToClaude": req.AI, "translated": m.Translated,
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
	var m v1alpha1.Mapping
	if err := yaml.UnmarshalStrict([]byte(req.YAML), &m); err != nil {
		writeError(w, http.StatusBadRequest, "not a mapping: "+err.Error())
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	var kept []v1alpha1.FieldMapping
	var approved, rejected []string
	for _, f := range m.Spec.Fields {
		switch req.Decisions[f.Target] {
		case "approved":
			f.Approved = true
			kept = append(kept, f)
			approved = append(approved, f.Target)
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
	if _, err := s.record(user.ID, "legacy.mapping.reviewed", map[string]any{
		"mapping": m.Metadata.Name + "@" + m.Metadata.Version, "approved": approved, "rejected": rejected, "note": req.Note,
	}); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	head := "# Drafted by the advisor, reviewed by " + user.ID + " in the console: the approved\n# fields are marked; add it to the catalog through its usual review.\n"
	writeJSON(w, http.StatusOK, map[string]string{"name": m.Metadata.Name, "yaml": head + string(body)})
}
