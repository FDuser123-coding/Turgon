package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/internal/pgtest"
	"github.com/fduser123-coding/turgon/pkg/store/pgstore"
)

// turgon sweeps lists each sweep as the console's Runs page does: what it
// found gone, its last round, when it is next due, and its last error.
func TestSweepsCommand(t *testing.T) {
	pool, schema := pgtest.Pool(t)
	url := pgtest.URL(t, schema)
	ctx := context.Background()
	if err := pgstore.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, "sweeps", "--database-url", url)
	if err != nil || !strings.Contains(out, "no sweep has run yet") {
		t.Fatalf("%v\n%s", err, out)
	}
	st := pgstore.New(pool)
	const name = "quickbooks-deleted-receipts-to-shopify-note@quickbooks/SalesReceipt.Deleted#sweep"
	_ = st.MarkSwept(ctx, name, []string{"130", "131"}, false)
	_ = st.MarkSwept(ctx, name, []string{"132"}, true)
	due := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	if err := st.SetSweepState(ctx, name, due, "131", "GET /query: HTTP 429", false); err != nil {
		t.Fatal(err)
	}
	out, err = run(t, "sweeps", "--database-url", url)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"WORKFLOW", "quickbooks-deleted-receipts-to-shopify-note", "quickbooks/SalesReceipt.Deleted",
		"1        2", "2026-12-03T18:00:00Z", "GET /query: HTTP 429"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if _, err := run(t, "sweeps", "--database-url", ""); err == nil || !strings.Contains(err.Error(), "--database-url") {
		t.Fatalf("no database: %v", err)
	}
}
