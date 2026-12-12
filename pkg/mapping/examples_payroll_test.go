package mapping_test

import (
	"encoding/json"
	"os"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/mapping"
)

// The catalog's payroll mapping turns an accounting export's Italian
// amounts into exact decimal strings, and empty cells into zero.
func TestZucchettiPayrollMapping(t *testing.T) {
	raw, err := os.ReadFile("../../examples/mappings/zucchetti-payroll-to-journal-entry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var m v1alpha1.Mapping
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{}
	for _, f := range m.Spec.Fields {
		fields[f.Target] = f.Expression
	}
	mp, err := mapping.Compile(fields)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	_ = json.Unmarshal([]byte(`{"file":"PAGHE_2026_01.csv","modified":"2026-01-27T18:02:11Z","count":3,"rows":[
		{"conto":"6410","descrizione":"Retribuzioni lorde","dare":"1.125.000,50","avere":"","centro":"CDC01"},
		{"conto":"2310","descrizione":"Debiti v/dipendenti","dare":" ","avere":"98.000,00","centro":""},
		{"conto":"2410","descrizione":"Ritenute","dare":"","avere":"1.027.000,50","centro":" "}]}`), &doc)
	out, err := mp.Apply(doc)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(out)
	want := `{"description":"Payroll PAGHE_2026_01","externalReference":"PAGHE_2026_01","lines":[` +
		`{"account":"6410","costCenter":"CDC01","credit":"0","debit":"1125000.50","description":"Retribuzioni lorde"},` +
		`{"account":"2310","costCenter":null,"credit":"98000.00","debit":"0","description":"Debiti v/dipendenti"},` +
		`{"account":"2410","costCenter":null,"credit":"1027000.50","debit":"0","description":"Ritenute"}],"postingDate":"2026-01-27"}`
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// A one-row export is still a list of lines.
	_ = json.Unmarshal([]byte(`{"file":"P.csv","modified":"2026-01-27T00:00:00Z","rows":[{"conto":"1","descrizione":"x","dare":"1,00","avere":"","centro":""}]}`), &doc)
	out, _ = mp.Apply(doc)
	if lines, ok := out["lines"].([]any); !ok || len(lines) != 1 {
		t.Fatalf("lines %#v", out["lines"])
	}
}
