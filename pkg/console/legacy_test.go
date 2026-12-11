package console

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/legacy"
)

type cannedAdvisor struct{}

func (cannedAdvisor) Suggest(context.Context, *legacy.Findings) (*legacy.Suggestions, error) {
	return &legacy.Suggestions{Operations: []legacy.OperationSuggestion{{Program: "ORDCRT", Operation: "create-order", Entity: "SalesOrder", Risk: "high",
		Summary: "creates an order", Fields: []legacy.FieldMapping{
			{Target: "CUST-NO", Expression: "$number(customerId)", Confidence: 0.9, Rationale: "the customer"},
			{Target: "ORD-DATE", Expression: "orderDate", Confidence: 0.4, Rationale: "a date"},
		}}}}, nil
}

func (cannedAdvisor) Translate(_ context.Context, p legacy.Program) (*legacy.Translation, error) {
	return &legacy.Translation{Body: `rec.put("RC", "00");`, Unclear: []string{"rounding of " + p.Name}}, nil
}

func legacyUpload(t *testing.T, ai bool) string {
	t.Helper()
	var files []LegacySource
	for _, p := range []string{"cobol/ORDCRT.cbl", "cobol/CUSTINQ.cbl", "copy/ORDCOMM.cpy", "ddl/orders.sql"} {
		data, err := os.ReadFile(filepath.Join("..", "legacy", "testdata", "src", p))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, LegacySource{Name: p, Content: string(data)})
	}
	body, _ := json.Marshal(LegacyAnalyzeRequest{System: "zos-orders", AI: ai, Files: files})
	return string(body)
}

// An operator uploads sources and gets the drafts; a steward approves or
// rejects each field the agent proposed and downloads the mapping. Both are
// audited, the upload saying which agent the sources went to.
func TestLegacyPage(t *testing.T) {
	var log bytes.Buffer
	a := operatorAuth()
	a.StewardGroup = "turgon-stewards"
	s := New(Config{Runs: newRuns(), Auth: a, Recorder: audit.New(&log), LegacyAgents: []legacy.Agent{
		{AgentInfo: legacy.AgentInfo{Name: "local-llama", Provider: "openai", Model: "llama3.3", Host: "ollama.internal:11434", Private: true}, Advisor: cannedAdvisor{}},
		{AgentInfo: legacy.AgentInfo{Name: "gemini", Provider: "gemini", Model: "gemini-2.5-pro", Host: "generativelanguage.googleapis.com"}, Advisor: cannedAdvisor{}},
	}})

	if rec := do(t, s, "GET", "/api/legacy", "", as("vera@example.com", "sales")); !strings.Contains(rec.Body.String(), `"aiAvailable":true`) ||
		!strings.Contains(rec.Body.String(), `{"name":"gemini","provider":"gemini","model":"gemini-2.5-pro","host":"generativelanguage.googleapis.com","private":false,"credentials":""}`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := do(t, s, "POST", "/api/legacy/analyze", legacyUpload(t, false), as("vera@example.com", "sales")); rec.Code != 403 {
		t.Fatalf("a viewer analyzed: %d", rec.Code)
	}
	rec := do(t, s, "POST", "/api/legacy/analyze", legacyUpload(t, true), as("olga@example.com", "turgon-operators"))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var d LegacyDrafts
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Findings.Programs) != 2 || !strings.Contains(d.Connection, "create-order:") || len(d.Mappings) != 1 || len(d.Mappings[0].Fields) != 2 || !strings.Contains(d.Report, "ORDCRT") {
		t.Fatalf("%+v", d)
	}
	// With no agent named, the first.
	if d.Agent != "local-llama" || !strings.Contains(log.String(), `"legacy.analyzed"`) || !strings.Contains(log.String(), `"sentTo":"local-llama"`) {
		t.Fatalf("audit: %s", log.String())
	}
	// The operator picks another; an unknown one is refused before anything is sent.
	var up LegacyAnalyzeRequest
	json.Unmarshal([]byte(legacyUpload(t, true)), &up)
	up.Agent = "gemini"
	b, _ := json.Marshal(up)
	if rec := do(t, s, "POST", "/api/legacy/analyze", string(b), as("olga@example.com", "turgon-operators")); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"agent":"gemini"`) {
		t.Fatalf("gemini: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(log.String(), `"agent":"gemini","files":`) || !strings.Contains(log.String(), `"host":"generativelanguage.googleapis.com"`) {
		t.Fatalf("audit lacks where the sources went: %s", log.String())
	}
	up.Agent = "chatgpt"
	b, _ = json.Marshal(up)
	before := log.Len()
	if rec := do(t, s, "POST", "/api/legacy/analyze", string(b), as("olga@example.com", "turgon-operators")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "no AI agent chatgpt") || log.Len() != before {
		t.Fatalf("unknown agent: %d %s", rec.Code, rec.Body)
	}

	// Paths and other files are refused.
	bad, _ := json.Marshal(LegacyAnalyzeRequest{Files: []LegacySource{{Name: "../../etc/passwd", Content: "x"}}})
	if rec := do(t, s, "POST", "/api/legacy/analyze", string(bad), as("olga@example.com", "turgon-operators")); rec.Code != 400 {
		t.Fatalf("passwd: %d %s", rec.Code, rec.Body)
	}
	// Without a callable program: the report, and why there is no connection.
	only, _ := json.Marshal(LegacyAnalyzeRequest{Files: []LegacySource{{Name: "orders.sql", Content: "CREATE TABLE T (A INT PRIMARY KEY);"}}})
	rec = do(t, s, "POST", "/api/legacy/analyze", string(only), as("olga@example.com", "turgon-operators"))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "nothing a transport can call") || !strings.Contains(rec.Body.String(), "| T |") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}

	m := d.Mappings[0]
	review := func(dec map[string]string, note string, who map[string]string) (int, string) {
		b, _ := json.Marshal(LegacyMappingRequest{YAML: m.YAML, Signature: m.Signature, Decisions: dec, Note: note})
		r := do(t, s, "POST", "/api/legacy/mapping", string(b), who)
		return r.Code, r.Body.String()
	}
	steward := as("sam@example.com", "turgon-stewards")
	if code, _ := review(map[string]string{"CUST-NO": "approved", "ORD-DATE": "approved"}, "", as("olga@example.com", "turgon-operators")); code != 403 {
		t.Fatalf("an operator reviewed: %d", code)
	}
	if code, body := review(map[string]string{"CUST-NO": "approved"}, "", steward); code != 400 || !strings.Contains(body, "ORD-DATE has no decision") {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := review(map[string]string{"CUST-NO": "approved", "ORD-DATE": "rejected"}, "", steward); code != 400 || !strings.Contains(body, "say why") {
		t.Fatalf("%d %s", code, body)
	}
	code, body := review(map[string]string{"CUST-NO": "approved", "ORD-DATE": "rejected"}, "ORD-DATE is YYYYMMDD", steward)
	if code != 200 || !strings.Contains(body, "approved: true") || strings.Contains(body, "ORD-DATE") || !strings.Contains(body, "reviewed by sam@example.com") {
		t.Fatalf("%d %s", code, body)
	}
	if !strings.Contains(log.String(), `"legacy.mapping.reviewed"`) || !strings.Contains(log.String(), "ORD-DATE is YYYYMMDD") {
		t.Fatalf("audit: %s", log.String())
	}
	// Only a mapping this console drafted, unchanged, can be reviewed.
	forged := strings.Replace(m.YAML, "$number(customerId)", "'0'", 1)
	b, _ = json.Marshal(LegacyMappingRequest{YAML: forged, Signature: m.Signature, Decisions: map[string]string{"CUST-NO": "approved", "ORD-DATE": "approved"}})
	if r := do(t, s, "POST", "/api/legacy/mapping", string(b), steward); r.Code != 400 || !strings.Contains(r.Body.String(), "not a mapping this console drafted") {
		t.Fatalf("forged: %d %s", r.Code, r.Body)
	}
	if !strings.Contains(log.String(), `"yamlSha256"`) || !strings.Contains(log.String(), `"CUST-NO":"$number(customerId)"`) {
		t.Fatalf("audit lacks what was approved: %s", log.String())
	}
	// The sources were recorded as sent before they were.
	if !strings.Contains(log.String(), `"legacy.sent-to-agent"`) {
		t.Fatalf("audit: %s", log.String())
	}
	bad, _ = json.Marshal(LegacyAnalyzeRequest{Transport: "ftp", Files: []LegacySource{{Name: "a.cbl", Content: "x"}}})
	if r := do(t, s, "POST", "/api/legacy/analyze", string(bad), as("olga@example.com", "turgon-operators")); r.Code != 400 {
		t.Fatalf("ftp: %d", r.Code)
	}
}

// An operator translates a program into a connector module: its files, its
// review checklist and a zip to download; audited, saying which agent the
// source went to.
func TestLegacyTranslate(t *testing.T) {
	var log bytes.Buffer
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Recorder: audit.New(&log), LegacyAgents: []legacy.Agent{
		{AgentInfo: legacy.AgentInfo{Name: "local-llama", Provider: "openai", Model: "llama3.3", Host: "ollama.internal:11434", Private: true}, Advisor: cannedAdvisor{}},
		{AgentInfo: legacy.AgentInfo{Name: "gemini", Provider: "gemini", Model: "gemini-2.5-pro", Host: "generativelanguage.googleapis.com"}, Advisor: cannedAdvisor{}},
	}})
	data, err := os.ReadFile(filepath.Join("..", "legacy", "testdata", "src", "cobol", "PRICECALC.cbl"))
	if err != nil {
		t.Fatal(err)
	}
	body := func(program string, ai bool) string {
		b, _ := json.Marshal(LegacyTranslateRequest{Program: program, AI: ai, Files: []LegacySource{{Name: "PRICECALC.cbl", Content: string(data)}}})
		return string(b)
	}
	if rec := do(t, s, "POST", "/api/legacy/translate", body("pricecalc", true), as("vera@example.com", "sales")); rec.Code != 403 {
		t.Fatalf("a viewer translated: %d", rec.Code)
	}
	rec := do(t, s, "POST", "/api/legacy/translate", body("pricecalc", true), as("olga@example.com", "turgon-operators"))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var m LegacyModule
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	prog := m.Files["src/main/java/dev/turgon/connector/legacy/pricecalc/PricecalcProgram.java"]
	if m.Name != "legacy-pricecalc" || !m.Translated || !strings.Contains(prog, `rec.put("RC", "00");`) || !strings.Contains(m.Review, "rounding of PRICECALC") {
		t.Fatalf("%+v", m)
	}
	zipped, err := base64.StdEncoding.DecodeString(m.Zip)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil || len(zr.File) != len(m.Files) || !strings.HasPrefix(zr.File[0].Name, "legacy-pricecalc/") {
		t.Fatalf("zip: %v %d", err, len(zr.File))
	}
	if !strings.Contains(log.String(), `"legacy.translated"`) || !strings.Contains(log.String(), `"sentTo":"local-llama"`) {
		t.Fatalf("audit: %s", log.String())
	}
	if rec := do(t, s, "POST", "/api/legacy/translate", body("NOPE", false), as("olga@example.com", "turgon-operators")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "no program NOPE") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
