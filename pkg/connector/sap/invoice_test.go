package sap_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/pkg/connector/sap"
	"github.com/fduser123-coding/turgon/pkg/connector/sap/saptest"
	"github.com/fduser123-coding/turgon/pkg/mapping"
)

// catalog reads a file of the examples catalog's spec.
func catalog(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile("../../../examples/" + path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

// The catalog's S/4HANA connection reads invoices (billing documents) by
// their last change, and the catalog's mapping makes Salesforce's invoice
// of one: dates as ISO dates, net and tax added up, a cancellation said.
func TestS4InvoicesToSalesforceInvoice(t *testing.T) {
	var conn struct {
		Spec struct {
			Config json.RawMessage `json:"config"`
		} `json:"spec"`
	}
	catalog(t, "connections/s4-prod.yaml", &conn)
	s4 := saptest.New("TURGON_COMM", "s3cret", "")
	clk := &clock{t: time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)}
	s4.StartAt(1000, clk.now)
	srv := httptest.NewServer(s4)
	t.Cleanup(srv.Close)
	var cfg sap.Config
	dec := json.NewDecoder(strings.NewReader(strings.ReplaceAll(string(conn.Spec.Config), "https://my300000-api.s4hana.cloud.sap", srv.URL)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	c, err := sap.New(cfg, "TURGON_COMM:s3cret", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"SoldToParty": "C-100", "BillingDocumentDate": "/Date(1797292800000)/",
		"TotalNetAmount": "1000.00", "TotalTaxAmount": "220.00", "TransactionCurrency": "EUR"}
	s4.PutBillingDocument("90000001", doc)
	clk.set(clk.now().Add(time.Minute))
	s4.PutBillingDocument("90000002", map[string]any{"SoldToParty": "C-200", "BillingDocumentDate": "/Date(1797292800000)/",
		"TotalNetAmount": "10.00", "TotalTaxAmount": "0.00", "TransactionCurrency": "EUR", "BillingDocumentType": "S1"})
	ctx := context.Background()
	evs, err := c.Poll(ctx, "Invoice.Changed", 0, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("only F2 invoices: %v %v", evs, err)
	}

	var m struct {
		Spec struct {
			Fields []struct{ Target, Expression string } `json:"fields"`
		} `json:"spec"`
	}
	catalog(t, "mappings/s4-invoice-to-sf-invoice.yaml", &m)
	fields := map[string]string{}
	for _, f := range m.Spec.Fields {
		fields[f.Target] = f.Expression
	}
	mapper, err := mapping.Compile(fields)
	if err != nil {
		t.Fatal(err)
	}
	var src map[string]any
	_ = json.Unmarshal(evs[0].Payload, &src)
	out, err := mapper.Apply(src)
	if err != nil {
		t.Fatal(err)
	}
	if out["invoiceNumber"] != "90000001" || out["customerNumber"] != "C-100" || out["invoiceDate"] != "2026-12-15" ||
		out["total"] != 1220.0 || out["status"] != "Open" {
		t.Fatalf("mapped %v", out)
	}

	// Cancelled (VF11): a change, read after the first.
	clk.set(clk.now().Add(time.Minute))
	s4.PutBillingDocument("90000001", map[string]any{"BillingDocumentIsCancelled": true})
	more, err := c.Poll(ctx, "Invoice.Changed", evs[0].Position, 10)
	if err != nil || len(more) != 1 || more[0].ID == evs[0].ID {
		t.Fatalf("cancelled: %v %v", more, err)
	}
	_ = json.Unmarshal(more[0].Payload, &src)
	if out, _ := mapper.Apply(src); out["status"] != "Cancelled" {
		t.Fatalf("cancelled %v", out)
	}
}
