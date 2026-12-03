package console

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector"
)

type sweepList struct {
	sts []connector.SweepStatus
	err error
}

func (l sweepList) SweepStatuses(context.Context) ([]connector.SweepStatus, error) {
	return l.sts, l.err
}

// The Runs page lists the sweeps: each one's workflow, endpoint and event
// read apart from its name, what it found gone, and its last error.
func TestSweepsAreListed(t *testing.T) {
	due := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	s := New(Config{Runs: newRuns(), Auth: operatorAuth(), Sweeps: sweepList{sts: []connector.SweepStatus{{
		Sweep: "quickbooks-deleted-receipts-to-shopify-note@quickbooks/SalesReceipt.Deleted#sweep",
		Due:   due, InRound: true, Error: "HTTP 429", Pending: 1, Started: 2,
	}}}})
	rec := do(t, s, "GET", "/api/sweeps", "", as("vera@example.com", ""))
	var got []Sweep
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if sw := got[0]; sw.Workflow != "quickbooks-deleted-receipts-to-shopify-note" || sw.Endpoint != "quickbooks" ||
		sw.Event != "SalesReceipt.Deleted" || !sw.Due.Equal(due) || !sw.InRound || sw.Error != "HTTP 429" || sw.Pending != 1 || sw.Started != 2 {
		t.Fatalf("%+v", sw)
	}

	// Without a database there are none; a store that fails says so.
	if rec := do(t, New(Config{Runs: newRuns(), Auth: operatorAuth()}), "GET", "/api/sweeps", "", as("vera@example.com", "")); rec.Code != 200 || rec.Body.String() != "[]\n" {
		t.Fatalf("no store: %d %q", rec.Code, rec.Body)
	}
	failing := New(Config{Runs: newRuns(), Auth: operatorAuth(), Sweeps: sweepList{err: errors.New("db down")}})
	if rec := do(t, failing, "GET", "/api/sweeps", "", as("vera@example.com", "")); rec.Code != 502 {
		t.Fatalf("failing store: %d %s", rec.Code, rec.Body)
	}
}
