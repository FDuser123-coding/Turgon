package rest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/dataversetest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/m3test"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/tsetest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/x3test"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// The catalog's TeamSystem connection reads customers by their last change,
// one event per change, and pages without losing any.
func TestTeamSystemCustomerChanges(t *testing.T) {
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
	tse.PutCustomer(tsetest.Customer{Code: "C0001", Name: "Officine Rossi S.p.A.", VATNumber: "IT01234567890", City: "Brescia"})
	tse.PutCustomer(tsetest.Customer{Code: "C0002", Name: "Bianchi Srl", City: "Torino"})
	tse.PutCustomer(tsetest.Customer{Code: "C0003", Name: "Verdi SpA", City: "Milano"})
	// Poll in pages of two until nothing is left, as the dispatcher does.
	var evs []polled
	var pos int64
	for i := 0; i < 10; i++ {
		page, err := c.Poll(ctx, "Customer.Changed", pos, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, e := range page {
			evs = append(evs, polled{e.ID, string(e.Payload)})
			pos = e.Position
		}
	}
	if len(evs) != 3 || !strings.Contains(evs[0].payload, "C0001") || !strings.Contains(evs[2].payload, "C0003") {
		t.Fatalf("events %v", evs)
	}
	// A later change of the first customer is a new event.
	tse.PutCustomer(tsetest.Customer{Code: "C0001", Name: "Officine Rossi S.p.A.", VATNumber: "IT01234567890", City: "Milano"})
	more, err := c.Poll(ctx, "Customer.Changed", pos, 10)
	if err != nil || len(more) != 1 || !strings.Contains(string(more[0].Payload), `"city":"Milano"`) || more[0].ID == evs[0].id {
		t.Fatalf("change: %v %v", more, err)
	}
}

type polled struct{ id, payload string }

// The catalog's Dynamics connection upserts an account by its account
// number: one account however often the customer is sent, and the undo
// deactivates rather than deletes.
func TestDataverseAccountUpsertByAccountNumber(t *testing.T) {
	dv, c := newDataverse(t)
	ctx := context.Background()
	payload := `{"customerNumber": "C0001", "name": "Officine Rossi S.p.A.", "vatNumber": "IT01234567890", "city": "Brescia"}`
	res, err := c.Commit(ctx, "upsert-customer", "C0001@1", json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Commit(ctx, "upsert-customer", "C0001@2", json.RawMessage(strings.Replace(payload, "Brescia", "Milano", 1))); err != nil {
		t.Fatal(err)
	}
	a := dv.Account("C0001")
	if a == nil || a["address1_city"] != "Milano" || a["turgon_vatnumber"] != "IT01234567890" {
		t.Fatalf("account %v", a)
	}
	if !strings.Contains(string(res), a["accountid"].(string)) {
		t.Fatalf("result %s does not name account %v", res, a["accountid"])
	}
	if _, err := c.Commit(ctx, "deactivate-customer", "C0001@1#compensate", res); err != nil {
		t.Fatal(err)
	}
	if a := dv.Account("C0001"); a == nil || a["statecode"] != float64(1) {
		t.Fatalf("after undo: %v", a)
	}
}

// The catalog's Infor M3 connection takes a token for the service account,
// adds a customer with an MI transaction (fields as query parameters),
// finds it on a retry instead of adding it twice, reports M3's refusals
// (answered with 200), and blocks the customer as the undo.
func TestInforM3Customers(t *testing.T) {
	m3 := m3test.New("ACME_PRD~ci", "cs-secret", "ACME_PRD#saak", "sask-secret")
	t.Cleanup(m3.Close)
	cfg := exampleConfig(t, "infor-m3", func(s string) string {
		s = strings.ReplaceAll(s, "https://mingle-ionapi.eu1.inforcloudsuite.com/ACME_PRD/M3/m3api-rest/v2/execute", m3.BaseURL())
		return strings.ReplaceAll(s, "https://mingle-sso.eu1.inforcloudsuite.com:443/ACME_PRD/as/token.oauth2", m3.TokenURL())
	})
	c, err := rest.New(cfg, `{"clientId": "ACME_PRD~ci", "clientSecret": "cs-secret", "username": "ACME_PRD#saak", "password": "sask-secret"}`, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, r := range c.Check(ctx) {
		if !r.OK {
			t.Fatalf("check: %+v", r)
		}
	}
	payload := `{"customerNumber": "C10042", "name": "Officine Rossi S.p.A.", "vatNumber": "IT01234567890", "city": "Brescia", "country": "IT"}`
	res, err := c.Commit(ctx, "create-customer", "C10042", json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	if cu := m3.Customer("C10042"); cu == nil || cu["CUNM"] != "Officine Rossi S.p.A." || cu["CUTM"] != "TEMPLATE" || cu["VRNO"] != "IT01234567890" {
		t.Fatalf("customer %v", cu)
	}
	again, err := c.Commit(ctx, "create-customer", "C10042", json.RawMessage(payload))
	if err != nil || m3.Calls["CRS610MI/Add"] != 1 || !strings.Contains(string(again), `"existing":true`) {
		t.Fatalf("retry: %s %v, adds %d", again, err, m3.Calls["CRS610MI/Add"])
	}
	read, err := c.Read(ctx, "get-customer", "C10042")
	if err != nil || !strings.Contains(string(read), `"city":"Brescia"`) {
		t.Fatalf("read %s %v", read, err)
	}
	// M3 refuses with 200: still a refusal, not a success.
	if _, err := c.Commit(ctx, "create-customer", "C10043", json.RawMessage(`{"customerNumber": "C10043", "name": "", "vatNumber": "", "city": "", "country": "IT"}`)); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "must be entered") {
		t.Fatalf("refusal: %v", err)
	}
	// The undo of the write that added the customer blocks it.
	if _, err := c.Commit(ctx, "block-customer", "C10042#compensate", res); err != nil {
		t.Fatal(err)
	}
	if m3.Customer("C10042")["STAT"] != "90" {
		t.Fatalf("not blocked: %v", m3.Customer("C10042"))
	}
	// A write that found the customer already there (it may predate the
	// run) leaves it alone when undone.
	if !strings.Contains(string(again), `"turgonPreexisting":true`) {
		t.Fatalf("retry result %s", again)
	}
	other := `{"customerNumber": "C20001", "name": "Already in M3", "vatNumber": "", "city": "Bergamo", "country": "IT"}`
	if _, err := c.Commit(ctx, "create-customer", "seed", json.RawMessage(other)); err != nil {
		t.Fatal(err)
	}
	found, err := c.Commit(ctx, "create-customer", "run-2", json.RawMessage(other))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.Commit(ctx, "block-customer", "run-2#compensate", found); err != nil || !strings.Contains(string(out), "skipped") {
		t.Fatalf("undo of a found customer: %s %v", out, err)
	}
	if m3.Customer("C20001")["STAT"] != "20" {
		t.Fatalf("a customer that was already there was blocked: %v", m3.Customer("C20001"))
	}
}

// The catalog's Sage X3 connection creates a sales order through SData with
// the key in its customer reference, finds it on a retry, reports X3's
// diagnoses, and deletes the order as the undo.
func TestSageX3SalesOrders(t *testing.T) {
	x3 := x3test.New("TURGON", "s3cret")
	t.Cleanup(x3.Close)
	cfg := exampleConfig(t, "sage-x3", func(s string) string {
		return strings.ReplaceAll(s, "https://x3.acme.it:8124/sdata/x3/erp/SEED", x3.URL())
	})
	c, err := rest.New(cfg, "TURGON:s3cret", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	order := `{"customerCode": "C-100", "orderDate": "2026-12-12", "x3Lines": [{"ITMREF": "BMSMN0001", "QTY": 3, "GROPRI": 120.5}]}`
	res, err := c.Commit(ctx, "create-sales-order", "006000000000001AAA", json.RawMessage(order))
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.Commit(ctx, "create-sales-order", "006000000000001AAA", json.RawMessage(order))
	if err != nil || x3.Creates != 1 || len(x3.Orders()) != 1 {
		t.Fatalf("retry: %s %v, creates %d", again, err, x3.Creates)
	}
	o := x3.Orders()[0]
	if o["CUSORDREF"] != "006000000000001AAA" || o["SALFCY"] != "FR011" || o["ORDINVATI"] != 361.5 {
		t.Fatalf("order %v", o)
	}
	read, err := c.Read(ctx, "get-sales-order", o["SOHNUM"].(string))
	if err != nil || !strings.Contains(string(read), `"customer":"C-100"`) {
		t.Fatalf("read %s %v", read, err)
	}
	unknown := strings.Replace(order, "C-100", "C-999", 1)
	if _, err := c.Commit(ctx, "create-sales-order", "k2", json.RawMessage(unknown)); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("unknown customer: %v", err)
	}
	if _, err := c.Commit(ctx, "delete-sales-order", "006000000000001AAA#compensate", res); err != nil || len(x3.Orders()) != 0 {
		t.Fatalf("undo: %v, %d left", err, len(x3.Orders()))
	}
}

// Query parameters: numbers are sent as written (1000000, not 1e+06), and a
// failed request's error leaves the record values in the query out.
func TestQueryParametersFormattingAndRedaction(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RawQuery
		w.Write([]byte(`{}`))
	}))
	cfg := rest.Config{BaseURL: srv.URL, Auth: rest.Auth{Type: "none"}, Operations: map[string]rest.Operation{
		"add": {Method: http.MethodPost, Path: "/Add", BodyFormat: "query", Fields: map[string]string{"CUNM": "name"}, Constants: map[string]any{"CRLM": 1000000.0}},
	}}
	c, err := rest.New(cfg, "", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.Commit(ctx, "add", "k", json.RawMessage(`{"name": "Mario Rossi"}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "CRLM=1000000") || !strings.Contains(got, "CUNM=Mario+Rossi") {
		t.Fatalf("query %q", got)
	}
	srv.Close() // now the request fails in transport
	_, err = c.Commit(ctx, "add", "k2", json.RawMessage(`{"name": "Mario Rossi"}`))
	if err == nil || strings.Contains(err.Error(), "Mario") || strings.Contains(err.Error(), "CUNM") {
		t.Fatalf("error %v", err)
	}
}

// The catalog's Infor M3 connection enters a customer order in steps
// (header, a line each, confirmation), finds it by its reference on a
// retry, reports a refused line, and deletes the order as the undo.
func TestInforM3CustomerOrders(t *testing.T) {
	m3 := m3test.New("ci", "cs", "saak", "sask")
	t.Cleanup(m3.Close)
	cfg := exampleConfig(t, "infor-m3", func(s string) string {
		s = strings.ReplaceAll(s, "https://mingle-ionapi.eu1.inforcloudsuite.com/ACME_PRD/M3/m3api-rest/v2/execute", m3.BaseURL())
		return strings.ReplaceAll(s, "https://mingle-sso.eu1.inforcloudsuite.com:443/ACME_PRD/as/token.oauth2", m3.TokenURL())
	})
	c, err := rest.New(cfg, `{"clientId": "ci", "clientSecret": "cs", "username": "saak", "password": "sask"}`, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	order := `{"customerNumber": "C10001", "orderDate": "20261212", "m3Lines": [{"ITNO": "A00001", "ORQA": "3"}, {"ITNO": "A00002", "ORQA": "1.5"}]}`
	preview, err := c.Simulate(ctx, "create-sales-order", json.RawMessage(order))
	if err != nil || strings.Count(string(preview), `"step":"lines"`) != 2 || !strings.Contains(string(preview), "{{steps.head.ORNO}}") {
		t.Fatalf("preview %s %v", preview, err)
	}
	res, err := c.Commit(ctx, "create-sales-order", "006000000000001AAA", json.RawMessage(order))
	if err != nil {
		t.Fatal(err)
	}
	orders := m3.Orders()
	if len(orders) != 1 || len(orders[0].Lines) != 2 || orders[0].CUOR != "006000000000001AAA" || orders[0].ORTP != "A01" || m3.Batches() != 0 {
		t.Fatalf("orders %+v, batches %d", orders, m3.Batches())
	}
	if !strings.Contains(string(res), `"orderNumber":"`+orders[0].ORNO+`"`) {
		t.Fatalf("result %s", res)
	}
	// A retry finds the order by its reference: no second order.
	again, err := c.Commit(ctx, "create-sales-order", "006000000000001AAA", json.RawMessage(order))
	if err != nil || len(m3.Orders()) != 1 || !strings.Contains(string(again), `"orderNumber":"`+orders[0].ORNO+`"`) {
		t.Fatalf("retry %s %v", again, err)
	}
	// A refused line stops the write: the batch stays unconfirmed.
	m3.FailLine = "A00002"
	if _, err := c.Commit(ctx, "create-sales-order", "006000000000002AAA", json.RawMessage(order)); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "step lines refused") {
		t.Fatalf("refused line: %v", err)
	}
	if len(m3.Orders()) != 1 || m3.Batches() != 1 {
		t.Fatalf("after a refused line: %d orders, %d batches", len(m3.Orders()), m3.Batches())
	}
	// The undo deletes the order, from the result or from a retry's.
	if _, err := c.Commit(ctx, "delete-sales-order", "006000000000001AAA#compensate", again); err != nil || len(m3.Orders()) != 0 {
		t.Fatalf("undo: %v, %d left", err, len(m3.Orders()))
	}
}

// The catalog's TeamSystem connection reads sales invoices by their last
// change: posted, then paid, two events.
func TestTeamSystemInvoiceChanges(t *testing.T) {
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
	inv := tsetest.Invoice{Number: "FV2026/0042", CustomerCode: "C0001", Date: "2026-12-10", DueDate: "2027-01-09", Total: "1220.50", Currency: "EUR", Status: "posted"}
	tse.PutInvoice(inv)
	evs, err := c.Poll(ctx, "Invoice.Changed", 0, 10)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"total":"1220.50"`) {
		t.Fatalf("posted: %v %v", evs, err)
	}
	inv.Status = "paid"
	tse.PutInvoice(inv)
	more, err := c.Poll(ctx, "Invoice.Changed", evs[0].Position, 10)
	if err != nil || len(more) != 1 || !strings.Contains(string(more[0].Payload), `"status":"paid"`) || more[0].ID == evs[0].ID {
		t.Fatalf("paid: %v %v", more, err)
	}
}

// Only an undo skips a write whose input carries the pre-existing mark: a
// mapped document that happens to hold the field is still written.
func TestPreexistingMarkOnlySkipsUndos(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	cfg := rest.Config{BaseURL: srv.URL, Auth: rest.Auth{Type: "none"}, Operations: map[string]rest.Operation{
		"add": {Method: http.MethodPost, Path: "/Add", Fields: map[string]string{"name": "name"}},
	}}
	c, err := rest.New(cfg, "", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	doc := json.RawMessage(`{"name": "X", "turgonPreexisting": true}`)
	if _, err := c.Commit(context.Background(), "add", "k1", doc); err != nil || calls != 1 {
		t.Fatalf("write skipped: %v, %d calls", err, calls)
	}
	if out, err := c.Commit(context.Background(), "add", "k1#compensate", doc); err != nil || calls != 1 || !strings.Contains(string(out), "skipped") {
		t.Fatalf("undo: %s %v, %d calls", out, err, calls)
	}
}

// The catalog's Sage X3 connection reads sales invoices by last update.
func TestSageX3InvoiceChanges(t *testing.T) {
	x3 := x3test.New("TURGON", "s3cret")
	t.Cleanup(x3.Close)
	c, err := rest.New(exampleConfig(t, "sage-x3", func(s string) string {
		return strings.ReplaceAll(s, "https://x3.acme.it:8124/sdata/x3/erp/SEED", x3.URL())
	}), "TURGON:s3cret", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	x3.PutInvoice("FAC/2026/0007", "C-100", "2026-12-14", 1220.5, 1)
	evs, err := c.Poll(ctx, "Invoice.Changed", 0, 10)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"BPR":"C-100"`) {
		t.Fatalf("%v %v", evs, err)
	}
	x3.PutInvoice("FAC/2026/0007", "C-100", "2026-12-14", 1220.5, 3)
	more, err := c.Poll(ctx, "Invoice.Changed", evs[0].Position, 10)
	if err != nil || len(more) != 1 || !strings.Contains(string(more[0].Payload), `"STA":3`) {
		t.Fatalf("paid: %v %v", more, err)
	}
}

// The catalog's Infor M3 connection reads invoices with EXPORTMI: rows as
// one padded string each, in no order; named, trimmed and sorted.
func TestInforM3InvoiceChanges(t *testing.T) {
	m3 := m3test.New("ci", "cs", "saak", "sask")
	t.Cleanup(m3.Close)
	c, err := rest.New(exampleConfig(t, "infor-m3", func(s string) string {
		s = strings.ReplaceAll(s, "https://mingle-ionapi.eu1.inforcloudsuite.com/ACME_PRD/M3/m3api-rest/v2/execute", m3.BaseURL())
		return strings.ReplaceAll(s, "https://mingle-sso.eu1.inforcloudsuite.com:443/ACME_PRD/as/token.oauth2", m3.TokenURL())
	}), `{"clientId": "ci", "clientSecret": "cs", "username": "saak", "password": "sask"}`, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		m3.PutInvoice(m3test.Invoice{IVNO: fmt.Sprintf("10000%d", i), CUNO: "C10001", IVDT: "20261214", CUAM: "100.50", CUCD: "EUR"})
	}
	ctx := context.Background()
	// A cut answer leaves out its last change time, which more invoices
	// may share: 2 of the 3 asked for.
	evs, err := c.Poll(ctx, "Invoice.Changed", 0, 3)
	if err != nil || len(evs) != 2 {
		t.Fatalf("%v %v", evs, err)
	}
	var first map[string]any
	json.Unmarshal(evs[0].Payload, &first)
	if first["invoiceNumber"] != "100001" || first["customerNumber"] != "C10001" || first["amount"] != "100.50" {
		t.Fatalf("first %v", first)
	}
	rest2, err := c.Poll(ctx, "Invoice.Changed", evs[1].Position, 10)
	if err != nil || len(rest2) != 3 || rest2[0].Position <= evs[1].Position {
		t.Fatalf("rest %v %v", rest2, err)
	}
}

// The catalog's Dynamics connection upserts an ERP invoice by its number,
// bound to the account by the account's number; an unknown account is
// refused.
func TestDataverseInvoiceUpsertBindsTheAccount(t *testing.T) {
	dv, c := newDataverse(t)
	ctx := context.Background()
	inv := `{"invoiceNumber": "FV2026-0042", "name": "FV2026/0042", "accountBind": "/accounts(accountnumber='C-100')",
		"invoiceDate": "2026-12-14", "dueDate": "2027-01-13", "total": 1220.5, "currency": "EUR", "status": "Open"}`
	res, err := c.Commit(ctx, "upsert-invoice", "k1", json.RawMessage(inv))
	if err != nil {
		t.Fatal(err)
	}
	got := dv.Invoice("FV2026-0042")
	if got == nil || got["_acme_account_value"] != dataversetest.LovelaceGmbH || got["acme_status"] != "Open" {
		t.Fatalf("invoice %v", got)
	}
	if _, err := c.Commit(ctx, "upsert-invoice", "k2", json.RawMessage(strings.Replace(inv, `"Open"`, `"Paid"`, 1))); err != nil {
		t.Fatal(err)
	}
	if dv.Invoice("FV2026-0042")["acme_status"] != "Paid" {
		t.Fatal("not updated")
	}
	if _, err := c.Commit(ctx, "deactivate-invoice", "k1#compensate", res); err != nil || dv.Invoice("FV2026-0042")["statecode"] != float64(1) {
		t.Fatalf("undo: %v %v", err, dv.Invoice("FV2026-0042"))
	}
	bad := strings.Replace(strings.Replace(inv, "C-100", "C-999", 1), "0042", "0043", 1)
	if _, err := c.Commit(ctx, "upsert-invoice", "k3", json.RawMessage(bad)); !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatalf("unknown account: %v", err)
	}
}

// An event's columns need a field, a separator and the names.
func TestColumnsNeedFieldSeparatorAndNames(t *testing.T) {
	cfg := exampleConfig(t, "infor-m3", func(s string) string { return s })
	for name, e := range cfg.Events {
		if e.Columns != nil {
			e.Columns = &rest.Columns{Field: "REPL", Names: e.Columns.Names}
			cfg.Events[name] = e
		}
	}
	if _, err := rest.New(cfg, `{"clientId": "a", "clientSecret": "b", "username": "c", "password": "d"}`, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "columns") {
		t.Fatalf("got %v", err)
	}
}

// An M3 invoicing batch stamps many invoices with the same change time: a
// poll cut short by its limit must not move the cursor into that
// millisecond, or the rest of the batch is never read.
func TestInforM3InvoicesSharingAChangeTime(t *testing.T) {
	m3 := m3test.New("ci", "cs", "saak", "sask")
	t.Cleanup(m3.Close)
	c, err := rest.New(exampleConfig(t, "infor-m3", func(s string) string {
		s = strings.ReplaceAll(s, "https://mingle-ionapi.eu1.inforcloudsuite.com/ACME_PRD/M3/m3api-rest/v2/execute", m3.BaseURL())
		return strings.ReplaceAll(s, "https://mingle-sso.eu1.inforcloudsuite.com:443/ACME_PRD/as/token.oauth2", m3.TokenURL())
	}), `{"clientId": "ci", "clientSecret": "cs", "username": "saak", "password": "sask"}`, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	m3.PutInvoice(m3test.Invoice{IVNO: "100001", CUNO: "C1", IVDT: "20261214", CUAM: "1", CUCD: "EUR", LMTS: 1765700000000})
	for i := 2; i <= 4; i++ {
		m3.PutInvoice(m3test.Invoice{IVNO: fmt.Sprintf("10000%d", i), CUNO: "C1", IVDT: "20261214", CUAM: "1", CUCD: "EUR", LMTS: 1765700000500})
	}
	ctx := context.Background()
	seen := map[string]bool{}
	after := int64(0)
	for range 5 {
		evs, err := c.Poll(ctx, "Invoice.Changed", after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			seen[e.ID] = true
			after = e.Position
		}
	}
	if len(seen) != 4 {
		t.Fatalf("read %v", seen)
	}
}
