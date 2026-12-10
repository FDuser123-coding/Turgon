package main

import (
	"context"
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
	old := newAdvisor
	newAdvisor = func() legacy.Advisor { return cannedAdvisor{} }
	t.Cleanup(func() { newAdvisor = old })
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
	if err != nil || !strings.Contains(out, "translated by Claude") {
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
