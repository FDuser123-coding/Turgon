package rest_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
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
	// The undo blocks the customer, from a fresh result or a retry's.
	for _, r := range [][]byte{res, again} {
		if _, err := c.Commit(ctx, "block-customer", "C10042#compensate", r); err != nil {
			t.Fatal(err)
		}
	}
	if m3.Customer("C10042")["STAT"] != "90" {
		t.Fatalf("not blocked: %v", m3.Customer("C10042"))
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
