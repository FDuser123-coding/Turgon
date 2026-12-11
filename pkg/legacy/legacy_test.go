package legacy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	v1 "github.com/fduser123-coding/turgon/apis/v1alpha1"
)

func analyzed(t *testing.T) *Findings {
	t.Helper()
	f, err := Analyze("testdata/src")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func program(t *testing.T, f *Findings, name string) Program {
	t.Helper()
	for _, p := range f.Programs {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no program %s in %+v", name, f.Programs)
	return Program{}
}

func TestAnalyze(t *testing.T) {
	f := analyzed(t)
	if len(f.Programs) != 5 {
		t.Fatalf("programs: %d %+v", len(f.Programs), f.Programs)
	}
	if len(f.Unsupported) != 1 || !strings.Contains(f.Unsupported[0], "BROKEN.cbl: no PROGRAM-ID") {
		t.Fatalf("unsupported: %v", f.Unsupported)
	}

	crt := program(t, f, "ORDCRT")
	if !crt.Online || !crt.CICS || crt.Direction != "write" {
		t.Fatalf("ORDCRT: %+v", crt)
	}
	// The COPY member is resolved, and the empty DFHCOMMAREA around it dropped.
	if !strings.HasPrefix(crt.Interface, "01  ORDCRT-COMMAREA.") || strings.Contains(crt.Interface, "DFHCOMMAREA") {
		t.Fatalf("ORDCRT interface:\n%s", crt.Interface)
	}
	if crt.KeyField != "ORD-REF" || crt.StatusField != "RETURN-CODE" || crt.MessageField != "RETURN-MSG" {
		t.Fatalf("ORDCRT guesses: key %q status %q msg %q", crt.KeyField, crt.StatusField, crt.MessageField)
	}
	if strings.Join(crt.Tables, ",") != "ORDERS" {
		t.Fatalf("ORDCRT tables: %v", crt.Tables)
	}
	var names []string
	for _, fl := range crt.Fields {
		names = append(names, fl.Name)
	}
	// 88 levels are not fields; OCCURS is kept on the group's items' parent.
	if got := strings.Join(names, " "); got != "ORD-REF CUST-NO ORD-DATE LINE-COUNT ITEM-NO QTY PRICE ORDER-NO ORD-TOTAL RETURN-CODE RETURN-MSG" {
		t.Fatalf("ORDCRT fields: %s", got)
	}

	inq := program(t, f, "CUSTINQ")
	if inq.Direction != "read" || inq.IDField != "CUST-NO" || !inq.Online {
		t.Fatalf("CUSTINQ: %+v", inq)
	}
	calc := program(t, f, "PRICECALC")
	if !calc.Online || calc.CICS || calc.StatusField != "RC" || !strings.Contains(calc.Procedure, "COMPUTE LINE-TOTAL") {
		t.Fatalf("PRICECALC: %+v", calc)
	}
	batch := program(t, f, "NIGHTLY")
	if batch.Online || batch.Direction != "write" || !strings.Contains(strings.Join(batch.Notes, " "), "batch program") {
		t.Fatalf("NIGHTLY: %+v", batch)
	}
	rpg := program(t, f, "ORDSTS")
	if rpg.Language != "rpg" || !rpg.Online || rpg.Direction != "read" || strings.Join(rpg.Tables, ",") != "ORDHDR" {
		t.Fatalf("ORDSTS: %+v", rpg)
	}

	if len(f.Tables) != 2 || f.Tables[0].Name != "ORDERS" || strings.Join(f.Tables[0].Key, ",") != "ORDER_NO" ||
		strings.Join(f.Tables[0].Columns, ",") != "ORDER_NO,ORD_REF,CUST_NO,TOTAL" || strings.Join(f.Tables[1].Key, ",") != "ORDER_NO,LINE_NO" {
		t.Fatalf("tables: %+v", f.Tables)
	}
}

// fakeAdvisor answers as Claude would, without the network.
type fakeAdvisor struct{}

func (fakeAdvisor) Suggest(ctx context.Context, f *Findings) (*Suggestions, error) {
	return &Suggestions{Operations: []OperationSuggestion{
		{Program: "ORDCRT", Operation: "create-order", Entity: "SalesOrder", Risk: "high", Summary: "creates a sales order",
			Fields: []FieldMapping{{Target: "CUST-NO", Expression: "$number(customerId)", Confidence: 0.9, Rationale: "customer number"}}},
		{Program: "CUSTINQ", Operation: "Get Customer!", Entity: "Customer", Risk: "read", Summary: "reads a customer"},
	}}, nil
}

func (fakeAdvisor) Translate(ctx context.Context, p Program) (*Translation, error) {
	return &Translation{
		Body: `BigDecimal qty = rec.get("QTY").decimalValue();
if (qty.signum() <= 0) {
    rec.put("RC", "08");
    return;
}
BigDecimal total = qty.multiply(rec.get("UNIT-PRICE").decimalValue());
if (qty.compareTo(BigDecimal.valueOf(100)) >= 0) {
    total = total.multiply(new BigDecimal("0.95"));
}
rec.put("LINE-TOTAL", total.setScale(2, RoundingMode.HALF_UP));
rec.put("RC", "00");`,
		Cases: []Case{
			{Name: "under 100 pieces", Input: map[string]any{"QTY": 10, "UNIT-PRICE": 2.5}, Expect: map[string]any{"LINE-TOTAL": 25, "RC": "00"}},
			{Name: "5% off from 100 \"pieces\"", Input: map[string]any{"QTY": 100, "UNIT-PRICE": 1.99}, Expect: map[string]any{"LINE-TOTAL": 189.05, "RC": "00"}},
		},
		Unclear: []string{"COBOL ROUNDED rounds half away from zero: HALF_UP matches it for positive totals only; check refunds"},
	}, nil
}

func TestDraft(t *testing.T) {
	f := analyzed(t)
	s, _ := fakeAdvisor{}.Suggest(context.Background(), f)
	d, err := MakeDraft(f, s, DraftOptions{System: "zos-orders"})
	if err != nil {
		t.Fatal(err)
	}
	var c v1.Connection
	if err := yaml.UnmarshalStrict(d.Connection, &c); err != nil {
		t.Fatalf("%v\n%s", err, d.Connection)
	}
	if errs := c.Validate(); len(errs) > 0 {
		t.Fatalf("connection: %v", errs)
	}
	var cfg struct {
		Transport string                    `json:"transport"`
		Programs  map[string]map[string]any `json:"programs"`
	}
	if err := yaml.Unmarshal(c.Spec.Config, &cfg); err != nil {
		t.Fatal(err)
	}
	// The advisor's names where valid, the program's otherwise; batch and
	// RPG programs are left out.
	// PRICECALC's name is too long for CICS (8 characters).
	if cfg.Transport != "mq" || len(cfg.Programs) != 2 || cfg.Programs["create-order"] == nil || cfg.Programs["custinq"] == nil {
		t.Fatalf("programs: %+v", cfg.Programs)
	}
	crt := cfg.Programs["create-order"]
	if crt["program"] != "ORDCRT" || crt["keyField"] != "ORD-REF" || crt["direction"] != nil {
		t.Fatalf("create-order: %+v", crt)
	}
	if inq := cfg.Programs["custinq"]; inq["direction"] != "read" || inq["idField"] != "CUST-NO" {
		t.Fatalf("custinq: %+v", inq)
	}
	if strings.Join(c.Spec.Entities, ",") != "Customer,SalesOrder" {
		t.Fatalf("entities: %v", c.Spec.Entities)
	}

	mb := d.Mappings["sales-order-to-ordcrt"]
	var m v1.Mapping
	if err := yaml.UnmarshalStrict(mb, &m); err != nil {
		t.Fatalf("%v\n%s", err, mb)
	}
	if errs := m.Validate(); len(errs) > 0 || len(d.Mappings) != 1 || m.Spec.Fields[0].Origin != v1.OriginAI {
		t.Fatalf("mapping: %v %+v", errs, m)
	}

	rep := string(d.Report)
	for _, want := range []string{"| ORDCRT | cobol | yes (CICS) | write | create-order | ORD-REF / CUST-NO | RETURN-CODE |",
		"turgon legacy translate SOURCE-DIR --program NIGHTLY --copybook RECORD.cpy --out connectors/legacy-nightly", "| ORDER_LINES | ORDER_NO, LINE_NO |", "BROKEN.cbl: no PROGRAM-ID",
		"| PRICECALC | cobol | not as named |", "left out of the connection: its name is 9 characters; CICS programs have at most 8",
		"turgon legacy translate SOURCE-DIR --program PRICECALC --out", "Advisor: creates a sales order (SalesOrder, risk high)."} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}

	// Without the advisor: program names, no mappings.
	d, err = MakeDraft(f, nil, DraftOptions{System: "ibmi-erp", Transport: "dtaq", Encoding: "IBM280"})
	// IBM i names go to 10 characters: PRICECALC is in.
	if err != nil || len(d.Mappings) != 0 || !strings.Contains(string(d.Connection), "ordcrt:") || !strings.Contains(string(d.Connection), "pricecalc:") || !strings.Contains(string(d.Connection), "IBM280") {
		t.Fatalf("%v\n%s", err, d.Connection)
	}
	if _, err := MakeDraft(f, nil, DraftOptions{Transport: "ftp"}); err == nil {
		t.Fatal("transport ftp accepted")
	}
}

func TestTranslate(t *testing.T) {
	f := analyzed(t)
	calc := program(t, f, "PRICECALC")
	tr, _ := fakeAdvisor{}.Translate(context.Background(), calc)
	m, err := Translate(calc, tr)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "legacy-pricecalc" || !m.Translated {
		t.Fatalf("%+v", m)
	}
	prog := string(m.Files["src/main/java/dev/turgon/connector/legacy/pricecalc/PricecalcProgram.java"])
	if !strings.Contains(prog, "        rec.put(\"RC\", \"00\");") || !strings.Contains(prog, " *        COMPUTE LINE-TOTAL ROUNDED") {
		t.Fatalf("program:\n%s", prog)
	}
	test := string(m.Files["src/test/java/dev/turgon/connector/legacy/pricecalc/PricecalcProgramTest.java"])
	if !strings.Contains(test, `expect("{\"QTY\":100,\"UNIT-PRICE\":1.99}", "{\"LINE-TOTAL\":189.05,\"RC\":\"00\"}");`) {
		t.Fatalf("test:\n%s", test)
	}
	if rv := string(m.Files["REVIEW.md"]); !strings.Contains(rv, "Translated by an AI agent") || !strings.Contains(rv, `include("legacy-pricecalc")`) {
		t.Fatalf("review:\n%s", rv)
	}

	// Scaffold: no advisor.
	m, err = Translate(calc, nil)
	if err != nil || m.Translated || !strings.Contains(string(m.Files["src/main/java/dev/turgon/connector/legacy/pricecalc/PricecalcProgram.java"]), "is not translated yet") {
		t.Fatalf("%v %+v", err, m)
	}
	// A batch program needs its record's copybook.
	if _, err := Translate(program(t, f, "NIGHTLY"), nil); err == nil || !strings.Contains(err.Error(), "--copybook") {
		t.Fatalf("batch: %v", err)
	}

	dir := t.TempDir()
	if err := m.Write(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "REVIEW.md")); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(dir); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrite: %v", err)
	}
}

// connectors/legacy-pricecalc is the module translate writes for
// PRICECALC, kept so the Java build compiles and tests what the generator
// writes. UPDATE_GOLDEN=1 rewrites it.
func TestTranslateGolden(t *testing.T) {
	calc := program(t, analyzed(t), "PRICECALC")
	tr, _ := fakeAdvisor{}.Translate(context.Background(), calc)
	m, err := Translate(calc, tr)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("..", "..", "connectors", "legacy-pricecalc")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := m.Write(dir); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range m.Files {
		got, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil || string(got) != string(want) {
			t.Errorf("%s differs from what translate writes (UPDATE_GOLDEN=1 go test ./pkg/legacy rewrites it): %v", path, err)
		}
	}
}

// A long free-format line stays whole (no cut at column 72, no literal
// split), its least indented line at column 1 so readers take it as free
// format; this once looped forever on a long literal.
func TestCopybookKeepsLongLines(t *testing.T) {
	long := "        05  F  PIC X(80) VALUE '" + strings.Repeat("A", 70) + "'."
	out := Copybook("    01  REC.\n" + long + "\n")
	if out != "01  REC.\n    "+strings.TrimLeft(long, " ")+"\n" {
		t.Fatalf("%q", out)
	}
}

// Key, ID and status fields are the record's own: one inside a group or
// OCCURS is never drafted, since the connector refuses it there.
func TestGuessesTopLevelFieldsOnly(t *testing.T) {
	p := Program{Interface: "01  X.\n    05  HDR.\n        10  ORD-REF  PIC X(20).\n        10  RC       PIC XX.\n    05  ORDER-NO     PIC X(10).\n    05  RETURN-CODE  PIC XX.\n"}
	p.Fields = fields(p.Interface)
	guess(&p)
	if p.KeyField != "" || p.StatusField != "RETURN-CODE" || p.IDField != "ORDER-NO" {
		t.Fatalf("key %q status %q id %q: %+v", p.KeyField, p.StatusField, p.IDField, p.Fields)
	}
	if keyFits(p, "ORD-REF") {
		t.Fatal("a key in a group fits")
	}
}

// A pasted free-format copybook keeps its level numbers, fixed format
// loses its sequence area, as the mainframe connector reads them.
func TestSourceDetectsTheFormat(t *testing.T) {
	var p Program
	p.SetInterface("01  REC.\n    05  ORDER-NO  PIC X(10).\n    05  QTY       PIC 9(4).\n")
	if !strings.Contains(p.Interface, "05  ORDER-NO") || len(p.Fields) != 2 || p.IDField != "ORDER-NO" {
		t.Fatalf("%q %+v", p.Interface, p.Fields)
	}
	if got := Source("000100 01  REC.\n000200     05  A  PIC X.\n"); !strings.HasPrefix(got, "01  REC.") || !strings.Contains(got, "    05  A") {
		t.Fatalf("fixed: %q", got)
	}
	if got := Source("      * a comment\n       01  REC.\n           05  A  PIC X.\n"); strings.Contains(got, "comment") || !strings.HasPrefix(got, "01  REC.") {
		t.Fatalf("fixed, blank sequence area: %q", got)
	}
}
