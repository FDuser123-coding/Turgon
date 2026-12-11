package legacy

import (
	"path/filepath"
	"strings"
	"testing"
)

// The advisor's entity names the drafted mapping, which turgon legacy
// analyze writes to mappings/<name>.yaml: a model's answer must not name a
// file outside that directory.
func TestDraftRefusesAnEntityThatIsNotAName(t *testing.T) {
	f, err := SampleFindings()
	if err != nil {
		t.Fatal(err)
	}
	s := &Suggestions{Operations: []OperationSuggestion{{Program: "ORDCRT", Operation: "create-order", Entity: "../../../../tmp/evil", Risk: "high",
		Fields: []FieldMapping{{Target: "CUST-NO", Expression: "customerId", Confidence: 0.9}}}}}
	d, err := MakeDraft(f, s, DraftOptions{System: "zos-orders"})
	if err != nil {
		t.Fatal(err)
	}
	for name := range d.Mappings {
		if filepath.Base(name) != name || strings.Contains(name, "..") {
			t.Fatalf("mapping named %q", name)
		}
	}
	if strings.Contains(string(d.Connection), "evil") {
		t.Fatalf("connection lists the entity:\n%s", d.Connection)
	}
}

// The connection's name is a name: it also names its secret
// (openbao://mainframe/<system>) and, from the CLI, its file.
func TestDraftRefusesASystemThatIsNotAName(t *testing.T) {
	f, err := SampleFindings()
	if err != nil {
		t.Fatal(err)
	}
	for _, sys := range []string{"../payments/prod", "a/b", "Zos Orders"} {
		if _, err := MakeDraft(f, nil, DraftOptions{System: sys}); err == nil {
			t.Fatalf("system %q accepted", sys)
		}
	}
	if _, err := MakeDraft(f, nil, DraftOptions{System: "zos-orders"}); err != nil {
		t.Fatal(err)
	}
}

// A group that REDEFINES another is the same storage again: its items are
// no more fields of the record than an elementary REDEFINES is.
func TestFieldsLeaveOutTheItemsOfARedefiningGroup(t *testing.T) {
	got := fields(`01 ORD-COMM.
   05 ORD-NO        PIC X(10).
   05 ORD-DATE      PIC X(8).
   05 ORD-DATE-R    REDEFINES ORD-DATE.
      10 ORD-YYYY   PIC 9(4).
      10 ORD-MMDD   PIC 9(4).
   05 ORD-AMOUNT    PIC S9(7)V99 COMP-3.
   05 ORD-RC        PIC XX.`)
	var names []string
	for _, f := range got {
		names = append(names, f.Name)
	}
	if strings.Join(names, " ") != "ORD-NO ORD-DATE ORD-AMOUNT ORD-RC" {
		t.Fatalf("fields: %v", names)
	}
	for _, f := range got {
		if !f.Top {
			t.Fatalf("%s is not top level after the redefinition ends", f.Name)
		}
	}
}

// USAGE spelled out (COMPUTATIONAL-3) is the same usage as COMP-3.
func TestFieldsReadUsageSpelledOut(t *testing.T) {
	got := fields(`01 REC.
   05 AMT   PIC S9(7)V99 USAGE IS COMPUTATIONAL-3.
   05 QTY   PIC S9(4) COMPUTATIONAL.
   05 CNT   PIC S9(9) COMPUTATIONAL-5.`)
	want := []string{"COMP-3", "COMP", "COMP-5"}
	if len(got) != len(want) {
		t.Fatalf("fields: %+v", got)
	}
	for i, f := range got {
		if f.Usage != want[i] {
			t.Fatalf("%s: usage %q, want %q", f.Name, f.Usage, want[i])
		}
	}
}

// A case's name goes in a Java line comment: a carriage return, or a
// \u000a escape (Java reads unicode escapes before comments), would end
// the comment and leave the rest of the name as code.
func TestTranslateKeepsCaseNamesInTheirComment(t *testing.T) {
	f, err := SampleFindings()
	if err != nil {
		t.Fatal(err)
	}
	var p Program
	for _, q := range f.Programs {
		if q.Name == "PRICECALC" {
			p = q
		}
	}
	m, err := Translate(p, &Translation{Body: "rec.put(\"X\", 1);", Cases: []Case{
		{Name: "zero\rSystem.exit(1);", Input: map[string]any{}, Expect: map[string]any{}},
		{Name: `one\u000aSystem.exit(2);`, Input: map[string]any{}, Expect: map[string]any{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for path, b := range m.Files {
		if !strings.HasSuffix(path, "ProgramTest.java") {
			continue
		}
		for _, line := range strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' || r == '\r' }) {
			if strings.Contains(line, "System.exit") && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				t.Fatalf("a case name became code: %q", line)
			}
			if strings.Contains(line, `\u000a`) {
				t.Fatalf("a unicode escape in a comment: %q", line)
			}
		}
	}
}
