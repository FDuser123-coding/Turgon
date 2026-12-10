package rest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/b1test"
)

const b1Login = `{"CompanyDB": "SBODEMOUS", "UserName": "turgon", "Password": "s3cret"}`

func newBusinessOne(t *testing.T, secret string) (*b1test.B1, *rest.Conn) {
	t.Helper()
	b1 := b1test.New("SBODEMOUS", "turgon", "s3cret")
	t.Cleanup(b1.Close)
	cfg := exampleConfig(t, "business-one", func(s string) string {
		return strings.ReplaceAll(s, "https://b1.acme.internal:50000", b1.URL())
	})
	c, err := rest.New(cfg, secret, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	return b1, c
}

const b1Order = `{"customerCode": "C20000", "orderDate": "2026-11-05", "dueDate": "2026-11-05", "reference": "SHOPIFY-1",
	"comments": "Shopify order SHOPIFY-1",
	"b1Lines": [{"ItemCode": "A00001", "Quantity": 2, "UnitPrice": 210}, {"ItemCode": "A00002", "Quantity": 1}]}`

// The Service Layer signs in with a session, finds a retried create's order
// by NumAtCard, signs in again when its session times out, and cancels an
// order with a POST that has no body.
func TestBusinessOneSessionRetryAndCancel(t *testing.T) {
	b1, c := newBusinessOne(t, b1Login)
	ctx := context.Background()
	res, err := c.Commit(ctx, "create-sales-order", "SHOPIFY-1", json.RawMessage(b1Order))
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		DocEntry, DocNum int
		DocTotal         float64
		Existing         bool
	}
	_ = json.Unmarshal(res, &created)
	// 2 x 210.00 at the shop's price, and the second item at the price list's 182.00.
	if created.DocNum != 1 || created.DocTotal != 602 || created.Existing || b1.Logins != 1 {
		t.Fatalf("result %s, logins %d", res, b1.Logins)
	}
	again, err := c.Commit(ctx, "create-sales-order", "SHOPIFY-1", json.RawMessage(b1Order))
	if err != nil || b1.Orders() != 1 || !strings.Contains(string(again), `"existing":true`) || b1.Requests["POST Orders"] != 1 {
		t.Fatalf("retry: %s, %v, orders %d, requests %v", again, err, b1.Orders(), b1.Requests)
	}
	// The session times out; the next request signs in again.
	b1.ExpireSessions()
	if _, err := c.Commit(ctx, "cancel-sales-order", "SHOPIFY-1#compensate", res); err != nil {
		t.Fatal(err)
	}
	if o := b1.Order(created.DocEntry); o["Cancelled"] != "tYES" || b1.Logins != 2 {
		t.Fatalf("order %v, logins %d", o, b1.Logins)
	}
	// Business One's refusals are the write's.
	frozen := strings.ReplaceAll(b1Order, "C20000", "C99999")
	if _, err := c.Commit(ctx, "create-sales-order", "SHOPIFY-2", json.RawMessage(frozen)); err == nil || !strings.Contains(err.Error(), "BP C99999 is inactive") {
		t.Fatalf("frozen customer: %v", err)
	}
	if _, err := c.Commit(ctx, "cancel-sales-order", "k", res); err == nil || !strings.Contains(err.Error(), "already closed") {
		t.Fatalf("a second cancel: %v", err)
	}
}

func TestBusinessOneNewOrdersReadsAndChecks(t *testing.T) {
	_, c := newBusinessOne(t, b1Login)
	ctx := context.Background()
	for _, key := range []string{"SHOPIFY-1", "SHOPIFY-2"} {
		if _, err := c.Commit(ctx, "create-sales-order", key, json.RawMessage(strings.ReplaceAll(b1Order, "SHOPIFY-1", key))); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := c.Poll(ctx, "SalesOrder.Created", 0, 10)
	if err != nil || len(evs) != 2 || evs[0].Position != 1 || evs[1].Position != 2 {
		t.Fatalf("new orders = %+v, %v", evs, err)
	}
	if later, err := c.Poll(ctx, "SalesOrder.Created", 1, 10); err != nil || len(later) != 1 {
		t.Fatalf("after the first: %+v, %v", later, err)
	}
	got, err := c.Read(ctx, "get-customer", b1test.Norm)
	if err != nil || !strings.Contains(string(got), `"name":"Norm Thompson"`) || !strings.Contains(string(got), `"frozen":"tNO"`) {
		t.Fatalf("read = %s, %v", got, err)
	}
	for _, r := range c.Check(ctx) {
		if !r.OK {
			t.Errorf("check %s: %s", r.Name, r.Detail)
		}
	}
}

func TestSessionAuthRefusesBadLogins(t *testing.T) {
	_, c := newBusinessOne(t, `{"CompanyDB": "SBODEMOUS", "UserName": "turgon", "Password": "wrong"}`)
	for _, r := range c.Check(context.Background()) {
		if r.OK && strings.Contains(r.Name, "reach") {
			t.Errorf("check %s passed with a wrong password", r.Name)
		}
	}
	if _, err := c.Poll(context.Background(), "SalesOrder.Created", 0, 1); err == nil || !strings.Contains(err.Error(), "Login failed") {
		t.Fatalf("poll with a wrong password: %v", err)
	}
	base := rest.Config{BaseURL: "https://x.example", Auth: rest.Auth{Type: "session", LoginURL: "https://x.example/Login"}}
	if _, err := rest.New(base, "user:password", http.DefaultClient); err == nil {
		t.Error("a session secret that is not the login's JSON body was accepted")
	}
	base.Auth.LoginURL = "/Login"
	if _, err := rest.New(base, b1Login, http.DefaultClient); err == nil {
		t.Error("a relative loginURL was accepted")
	}
	body := rest.Config{BaseURL: "https://x.example", Auth: rest.Auth{Type: "none"},
		Operations: map[string]rest.Operation{"op": {Method: "POST", Path: "/x", BodyFormat: "none", Fields: map[string]string{"a": "b"}}}}
	if _, err := rest.New(body, "", http.DefaultClient); err == nil {
		t.Error("a request without a body that maps fields was accepted")
	}
}

// A cancelled Business One order is found by the sweep: it asks which
// linked orders are still not cancelled. The event is swept only, and an
// answer cut by the Service Layer's page fails rather than report the rest
// as cancelled.
func TestBusinessOneCancelledOrdersAreSwept(t *testing.T) {
	b1, c := newBusinessOne(t, b1Login)
	ctx := context.Background()
	var entries []string
	for _, key := range []string{"SHOPIFY-1", "SHOPIFY-2", "SHOPIFY-3"} {
		res, err := c.Commit(ctx, "create-sales-order", key, json.RawMessage(strings.ReplaceAll(b1Order, "SHOPIFY-1", key)))
		if err != nil {
			t.Fatal(err)
		}
		var created struct{ DocEntry int }
		_ = json.Unmarshal(res, &created)
		entries = append(entries, strconv.Itoa(created.DocEntry))
	}
	n, _ := strconv.Atoi(entries[1])
	if !b1.Cancel(n) {
		t.Fatal("cancel")
	}
	if evs, err := c.Poll(ctx, "SalesOrder.Cancelled", 0, 10); err != nil || len(evs) != 0 {
		t.Fatalf("a swept-only event polled: %v, %v", evs, err)
	}
	entity, every, ok := c.Sweeps("SalesOrder.Cancelled")
	if !ok || entity != "SalesOrder" || every != time.Hour || c.SweepBatch("SalesOrder.Cancelled") != b1test.PageSize {
		t.Fatalf("sweeps: %s %s %v", entity, every, ok)
	}
	gone, err := c.Missing(ctx, "SalesOrder.Cancelled", append(entries, "x"))
	if err != nil || len(gone) != 1 || gone[0].ID != entries[1] {
		t.Fatalf("missing: %+v, %v", gone, err)
	}
	var rec struct {
		DocEntry    json.Number
		Cancelled   string
		CancelledAt string
	}
	if err := json.Unmarshal(gone[0].Payload, &rec); err != nil || rec.DocEntry.String() != entries[1] || rec.Cancelled != "tYES" || rec.CancelledAt == "" {
		t.Fatalf("payload %s", gone[0].Payload)
	}
	// More orders than a page: the answer says it has more, and the pass
	// fails rather than take the rest for cancelled.
	for i := 4; len(entries) <= b1test.PageSize+1; i++ { // one is cancelled
		key := "SHOPIFY-" + strconv.Itoa(i)
		res, err := c.Commit(ctx, "create-sales-order", key, json.RawMessage(strings.ReplaceAll(b1Order, "SHOPIFY-1", key)))
		if err != nil {
			t.Fatal(err)
		}
		var created struct{ DocEntry int }
		_ = json.Unmarshal(res, &created)
		entries = append(entries, strconv.Itoa(created.DocEntry))
	}
	if _, err := c.Missing(ctx, "SalesOrder.Cancelled", entries); err == nil || !strings.Contains(err.Error(), "more pages") {
		t.Fatalf("a paged answer: %v", err)
	}
}

// Orders still open ten days after they were made come once each, when
// they are that old, in the order they were made; orders closed or
// cancelled before then never come.
func TestBusinessOneOverdueOrders(t *testing.T) {
	b1, c := newBusinessOne(t, b1Login)
	ctx := context.Background()
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	clock := day
	b1.StartAt(1, func() time.Time { return clock })
	c.SetClock(func() time.Time { return clock })
	var entries []int
	for i, ref := range []string{"SHOPIFY-1", "SHOPIFY-2", "SHOPIFY-3", "SHOPIFY-4"} {
		clock = day.Add(time.Duration(i/2) * 48 * time.Hour) // two on Dec 1, two on Dec 3
		res, err := c.Commit(ctx, "create-sales-order", ref, json.RawMessage(strings.ReplaceAll(b1Order, "SHOPIFY-1", ref)))
		if err != nil {
			t.Fatal(err)
		}
		var o struct{ DocEntry int }
		_ = json.Unmarshal(res, &o)
		entries = append(entries, o.DocEntry)
	}
	b1.CloseOrder(entries[1]) // delivered
	b1.Cancel(entries[3])

	poll := func(at time.Time, after int64) []string {
		t.Helper()
		clock = at
		evs, err := c.Poll(ctx, "SalesOrder.Overdue", after, 10)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, ev := range evs {
			ids = append(ids, ev.ID)
		}
		return ids
	}
	if got := poll(day.Add(9*24*time.Hour), 0); len(got) != 0 {
		t.Fatalf("nine days on, nothing is overdue: %v", got)
	}
	got := poll(day.Add(10*24*time.Hour), 0)
	if strings.Join(got, ",") != strconv.Itoa(entries[0]) {
		t.Fatalf("ten days on, the open order of Dec 1: %v", got)
	}
	if got := poll(day.Add(12*24*time.Hour), int64(entries[0])); strings.Join(got, ",") != strconv.Itoa(entries[2]) {
		t.Fatalf("the open order of Dec 3, once ten days old: %v", got)
	}
	if got := poll(day.Add(30*24*time.Hour), int64(entries[2])); len(got) != 0 {
		t.Fatalf("each once; closed and cancelled orders never: %v", got)
	}
}
