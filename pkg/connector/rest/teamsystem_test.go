package rest_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/tsetest"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

const tseEntry = `{"externalReference":"PAGHE_2026_01","postingDate":"2026-01-27","description":"Payroll PAGHE_2026_01",
	"lines":[{"account":"6410","description":"Retribuzioni lorde","debit":"125000.50","credit":"0","costCenter":"CDC01"},
	         {"account":"2310","description":"Debiti v/dipendenti","debit":"0","credit":"98000.00"},
	         {"account":"2410","description":"Ritenute","debit":"0","credit":"27000.50"}]}`

// The catalog's TeamSystem Enterprise connection sends the environment and
// the company with every call, finds a retried entry by its reference,
// posts the reversing entry as its undo, and reports the ERP's refusals.
func TestTeamSystemEnterpriseJournalEntries(t *testing.T) {
	tse := tsetest.New("tse-token", "production", "1")
	t.Cleanup(tse.Close)
	cfg := exampleConfig(t, "teamsystem-enterprise", func(s string) string {
		return strings.ReplaceAll(s, "https://tse.acme.it/api/v1", tse.URL())
	})
	c, err := rest.New(cfg, "tse-token", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := c.Commit(ctx, "create-journal-entry", "PAGHE_2026_01", json.RawMessage(tseEntry))
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.Commit(ctx, "create-journal-entry", "PAGHE_2026_01", json.RawMessage(tseEntry))
	if err != nil || len(tse.Entries()) != 1 || tse.Posts() != 1 {
		t.Fatalf("retry: %s %v, entries %d, posts %d", again, err, len(tse.Entries()), tse.Posts())
	}
	if _, err := c.Commit(ctx, "reverse-journal-entry", "PAGHE_2026_01#compensate", res); err != nil {
		t.Fatal(err)
	}
	if e := tse.Entries()[0]; e.Status != "reversed" || e.Lines[0]["debit"] != "125000.50" {
		t.Fatalf("entry %+v", e)
	}
	unbalanced := strings.Replace(strings.Replace(tseEntry, "27000.50", "27000.00", 1), "PAGHE_2026_01", "PAGHE_2026_02", -1)
	if _, err := c.Commit(ctx, "create-journal-entry", "PAGHE_2026_02", json.RawMessage(unbalanced)); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "not balanced") {
		t.Fatalf("unbalanced: %v", err)
	}
	// Without the environment the API answers nothing.
	cfg2 := exampleConfig(t, "teamsystem-enterprise", func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, "https://tse.acme.it/api/v1", tse.URL()), "production", "test")
	})
	c2, _ := rest.New(cfg2, "tse-token", http.DefaultClient)
	for _, r := range c2.Check(ctx) {
		if r.OK {
			t.Fatalf("a wrong environment passed: %+v", r)
		}
	}
}
