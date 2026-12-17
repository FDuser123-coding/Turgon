package pgstore

import (
	"context"
	"testing"
)

// The first operator to mark a write fixed by hand is the one recorded;
// fixes are kept per run of a workflow.
func TestUndoFixes(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	f, err := s.FixUndo(ctx, UndoFix{WorkflowID: "sf-to-m3/006A", RunID: "r1", Key: "006A", By: "olga@acme.it", Note: "deleted order 1 by hand"})
	if err != nil || f.By != "olga@acme.it" || f.At.IsZero() {
		t.Fatalf("%+v %v", f, err)
	}
	again, err := s.FixUndo(ctx, UndoFix{WorkflowID: "sf-to-m3/006A", RunID: "r1", Key: "006A", By: "ivan@acme.it", Note: "me too"})
	if err != nil || again.By != "olga@acme.it" || again.Note != "deleted order 1 by hand" {
		t.Fatalf("second fix %+v %v", again, err)
	}
	if got, err := s.UndoFixes(ctx, "sf-to-m3/006A", "r2"); err != nil || len(got) != 0 {
		t.Fatalf("another run %v %v", got, err)
	}
	if got, err := s.UndoFixes(ctx, "sf-to-m3/006A", "r1"); err != nil || len(got) != 1 || got[0].Key != "006A" {
		t.Fatalf("%v %v", got, err)
	}
}
