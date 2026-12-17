package salesforce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/salesforce/sftest"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

var cfg = Config{
	Events: map[string]EventQuery{
		"Opportunity.ClosedWon": {SObject: "Opportunity", Where: "StageName = 'Closed Won'", Fields: []string{"Id", "AccountId", "Amount"}},
	},
	Operations: map[string]Operation{
		"update-opportunity":  {SObject: "Opportunity", Action: "update", IDField: "id", Fields: map[string]string{"ERP_Order_Number__c": "erpOrderNumber"}},
		"restore-opportunity": {SObject: "Opportunity", Action: "restore"},
		"upsert-account": {SObject: "Account", Action: "upsert", ExternalIDField: "ERP_Customer_Number__c", KeyField: "customerNumber",
			Fields: map[string]string{"Name": "name", "BillingCity": "city"}},
		"restore-account": {SObject: "Account", Action: "restore"},
		"get-account":     {SObject: "Account", Action: "get", Fields: map[string]string{"Name": "name"}},
		"restore-invoice": {SObject: "Invoice__c", Action: "restore"},
		"upsert-invoice": {SObject: "Invoice__c", Action: "upsert", ExternalIDField: "ERP_Invoice_Number__c", KeyField: "invoiceNumber",
			Fields: map[string]string{"Account__r.ERP_Customer_Number__c": "customerNumber", "Amount__c": "total", "Status__c": "status"}},
	},
}

func newConn(t *testing.T) (*Conn, *sftest.Server) {
	t.Helper()
	sf := sftest.New()
	t.Cleanup(sf.Close)
	sf.Fields = map[string][]string{"Invoice__c": {"Name", "ERP_Invoice_Number__c", "Account__c", "Amount__c", "Status__c"}}
	c, err := New(sf.Credentials(), cfg, sf.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c, sf
}

var t0 = time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)

func oppID(n int) string { return "006" + strings.Repeat("0", 11) + string(rune('A'+n)) }

func TestPollPagesAndNeverSplitsATimestamp(t *testing.T) {
	c, sf := newConn(t)
	sf.PageSize = 2
	// Six won deals: three share one timestamp. Lost deals never appear.
	stamps := []time.Duration{0, time.Second, time.Second, time.Second, 2 * time.Second, 3 * time.Second}
	for i, d := range stamps {
		sf.Put("Opportunity", oppID(i), map[string]any{"StageName": "Closed Won", "Amount": 100 * (i + 1)}, t0.Add(d))
	}
	sf.Put("Opportunity", oppID(9), map[string]any{"StageName": "Closed Lost"}, t0)

	ctx := context.Background()
	polls := [][]int{
		{0},       // full after [A B]; B starts a group that continues, so stop before it
		{1, 2, 3}, // [B C] is one group: read on; [D E] fills it, and E's group may continue
		{4, 5},    // the last page: nothing left to split
		{},
	}
	var after int64
	for i, want := range polls {
		evs, err := c.Poll(ctx, "Opportunity.ClosedWon", after, 2)
		if err != nil {
			t.Fatal(err)
		}
		var wantIDs []string
		for _, n := range want {
			wantIDs = append(wantIDs, oppID(n))
		}
		if strings.Join(ids(evs), ",") != strings.Join(wantIDs, ",") {
			t.Fatalf("poll %d = %v, want %v", i+1, ids(evs), wantIDs)
		}
		for _, ev := range evs {
			if strings.Contains(string(ev.Payload), "attributes") {
				t.Fatalf("API metadata leaked into the event: %s", ev.Payload)
			}
			after = ev.Position
		}
	}
}

func ids(evs []connector.Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, connector.RecordID(e.ID))
	}
	return out
}

func TestUpdateRestoreAndConfirm(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	id := oppID(1)
	sf.Put("Opportunity", id, map[string]any{"StageName": "Closed Won", "ERP_Order_Number__c": nil}, t0)
	payload := json.RawMessage(`{"id":"` + id + `","erpOrderNumber":"42"}`)

	preview, err := c.Simulate(ctx, "update-opportunity", payload)
	if err != nil || !strings.Contains(string(preview), `"proposed":{"ERP_Order_Number__c":"42"}`) || sf.Patches != 0 {
		t.Fatalf("preview = %s %v", preview, err)
	}
	result, err := c.Commit(ctx, "update-opportunity", "k", payload)
	if err != nil {
		t.Fatal(err)
	}
	if sf.Get("Opportunity", id)["ERP_Order_Number__c"] != "42" {
		t.Fatal("update not applied")
	}
	if err := c.Confirm(ctx, "update-opportunity", result); err != nil {
		t.Fatal(err)
	}
	// Compensation gets the update's result and puts the old value back.
	if _, err := c.Commit(ctx, "restore-opportunity", "k#compensate", result); err != nil {
		t.Fatal(err)
	}
	if v := sf.Get("Opportunity", id)["ERP_Order_Number__c"]; v != nil {
		t.Fatalf("restore left %v", v)
	}
}

func TestErrorsAreClassified(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	id := oppID(2)
	sf.Put("Opportunity", id, map[string]any{}, t0)
	payload := json.RawMessage(`{"id":"` + id + `","erpOrderNumber":"42"}`)

	sf.FailPatch = func(string, string, map[string]any) (int, string, string) {
		return 400, "FIELD_CUSTOM_VALIDATION_EXCEPTION", "ERP number can only be set on won deals"
	}
	if _, err := c.Commit(ctx, "update-opportunity", "k", payload); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "won deals") {
		t.Fatalf("validation rule: %v", err)
	}
	sf.FailPatch = func(string, string, map[string]any) (int, string, string) {
		return 403, "REQUEST_LIMIT_EXCEEDED", "TotalRequests Limit exceeded"
	}
	var apiErr *APIError
	if _, err := c.Commit(ctx, "update-opportunity", "k", payload); errors.Is(err, writeguard.ErrInvalid) || !errors.As(err, &apiErr) {
		t.Fatalf("API limit should be retryable: %v", err)
	}
	bad := json.RawMessage(`{"id":"not-an-id","erpOrderNumber":"42"}`)
	if _, err := c.Commit(ctx, "update-opportunity", "k", bad); !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatalf("bad ID: %v", err)
	}
}

func TestExpiredSessionIsRefreshed(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	sf.Put("Opportunity", oppID(3), map[string]any{"StageName": "Closed Won"}, t0)
	if _, err := c.Poll(ctx, "Opportunity.ClosedWon", 0, 10); err != nil {
		t.Fatal(err)
	}
	sf.ExpireTokens()
	if evs, err := c.Poll(ctx, "Opportunity.ClosedWon", 0, 10); err != nil || len(evs) != 1 {
		t.Fatalf("after expiry: %v %v", evs, err)
	}
	if sf.Logins != 2 {
		t.Fatalf("logins = %d, want 2", sf.Logins)
	}
}

func TestLoginFailuresAreExplained(t *testing.T) {
	sf := sftest.New()
	defer sf.Close()
	other := sftest.New() // a key the org does not trust
	defer other.Close()
	creds := strings.Replace(sf.Credentials(), jsonEscape(sf.PrivateKeyPEM()), jsonEscape(other.PrivateKeyPEM()), 1)
	c, err := New(creds, cfg, sf.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Poll(context.Background(), "Opportunity.ClosedWon", 0, 1); err == nil || !strings.Contains(err.Error(), "invalid signature") {
		t.Fatalf("err = %v", err)
	}
	if _, err := New(`{"loginUrl":"x","clientId":"y"}`, cfg, nil); err == nil {
		t.Fatal("credentials without a flow accepted")
	}
	if _, err := New("not json with a secret in it", cfg, nil); err == nil || strings.Contains(err.Error(), "secret in it") {
		t.Fatalf("secret echoed or accepted: %v", err)
	}
}

func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}

func TestCheck(t *testing.T) {
	c, sf := newConn(t)
	sf.Put("Opportunity", oppID(1), map[string]any{"StageName": "Closed Won", "AccountId": "001", "Amount": 1, "ERP_Order_Number__c": nil}, t0)
	results := map[string]string{}
	for _, r := range c.Check(context.Background()) {
		results[r.Name] = fmt.Sprint(r.OK, " ", r.Detail, " ", r.Fix)
	}
	if !strings.HasPrefix(results["login"], "true") || !strings.HasPrefix(results["sobject Opportunity"], "true") {
		t.Fatalf("healthy org: %v", results)
	}

	sf.ReadOnly = map[string]bool{"Opportunity.ERP_Order_Number__c": true}
	for _, r := range c.Check(context.Background()) {
		if r.Name == "sobject Opportunity" && (r.OK || !strings.Contains(r.Detail, "ERP_Order_Number__c is read-only") || !strings.Contains(r.Fix, "permission set")) {
			t.Fatalf("read-only field: %+v", r)
		}
	}

	other := sftest.New()
	defer other.Close()
	bad, _ := New(strings.Replace(sf.Credentials(), jsonEscape(sf.PrivateKeyPEM()), jsonEscape(other.PrivateKeyPEM()), 1), cfg, sf.Client())
	r := bad.Check(context.Background())[0]
	if r.OK || !strings.Contains(r.Fix, "certificate matching this private key") {
		t.Fatalf("wrong key: %+v", r)
	}
}

func TestUpsertByExternalIDAndRestore(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	payload := json.RawMessage(`{"customerNumber": 100234, "name": "Officine Rossi S.p.A.", "city": "Brescia"}`)

	// A new ERP customer: the preview says it creates the account.
	prev, err := c.Simulate(ctx, "upsert-account", payload)
	if err != nil || !strings.Contains(string(prev), `"action":"create"`) {
		t.Fatalf("preview %s %v", prev, err)
	}
	out, err := c.Commit(ctx, "upsert-account", "k1", payload)
	if err != nil {
		t.Fatal(err)
	}
	var r UpdateResult
	json.Unmarshal(out, &r)
	if !r.Created || sf.Count("Account") != 1 || sf.Get("Account", r.ID)["ERP_Customer_Number__c"] != "100234" {
		t.Fatalf("created %+v %v", r, sf.Get("Account", r.ID))
	}
	if err := c.Confirm(ctx, "k1", out); err != nil {
		t.Fatal(err)
	}
	// The same customer again (a retry, or a later change) updates it.
	again, err := c.Commit(ctx, "upsert-account", "k2", json.RawMessage(`{"customerNumber": "100234", "name": "Officine Rossi S.p.A.", "city": "Milano"}`))
	if err != nil {
		t.Fatal(err)
	}
	var r2 UpdateResult
	json.Unmarshal(again, &r2)
	if r2.Created || r2.ID != r.ID || sf.Count("Account") != 1 || r2.Previous["BillingCity"] != "Brescia" {
		t.Fatalf("updated %+v", r2)
	}
	// Undoing the update puts the old city back; undoing the create deletes.
	if _, err := c.Commit(ctx, "restore-account", "u2", again); err != nil {
		t.Fatal(err)
	}
	if sf.Get("Account", r.ID)["BillingCity"] != "Brescia" {
		t.Fatalf("restore update: %v", sf.Get("Account", r.ID))
	}
	undo, err := c.Commit(ctx, "restore-account", "u1", out)
	if err != nil || sf.Count("Account") != 0 {
		t.Fatalf("restore create: %v, %d left", err, sf.Count("Account"))
	}
	if err := c.Confirm(ctx, "u1", undo); err != nil {
		t.Fatal(err)
	}
	// An undo that runs twice finds the account gone and stays done.
	if _, err := c.Commit(ctx, "restore-account", "u1", out); err != nil {
		t.Fatal(err)
	}

	// A key that could escape the path is refused before any call.
	for _, bad := range []string{`{"customerNumber": "../001x"}`, `{"customerNumber": ""}`, `{"customerNumber": 1.5}`} {
		if _, err := c.Commit(ctx, "upsert-account", "k", json.RawMessage(bad)); !errors.Is(err, writeguard.ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// A record that does not exist reads as writeguard.ErrNotFound, which the
// engine treats as "not there", not as a failure.
func TestReadMissingRecordIsNotFound(t *testing.T) {
	c, _ := newConn(t)
	if _, err := c.Read(context.Background(), "get-account", "001000000000000AAA"); !errors.Is(err, writeguard.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

// Two runs upsert the same external ID at once: both read nothing first,
// but the record exists by the time this one writes. Salesforce answers
// created false, so this run's undo must not delete the other's record.
func TestUpsertRacingAnotherCreatorDoesNotClaimTheRecord(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	once := false
	sf.FailPatch = func(sobject, id string, _ map[string]any) (int, string, string) {
		if !once {
			once = true
			sf.Put("Account", "001000000000777AAA", map[string]any{"ERP_Customer_Number__c": "C77", "Name": "Other run"}, time.Now())
		}
		return 0, "", ""
	}
	out, err := c.Commit(ctx, "upsert-account", "k", json.RawMessage(`{"customerNumber": "C77", "name": "This run", "city": "Roma"}`))
	if err != nil {
		t.Fatal(err)
	}
	var r UpdateResult
	json.Unmarshal(out, &r)
	if r.Created || r.ID != "001000000000777AAA" {
		t.Fatalf("result %+v", r)
	}
	if _, err := c.Commit(ctx, "restore-account", "u", out); err != nil {
		t.Fatal(err)
	}
	if sf.Count("Account") != 1 {
		t.Fatal("the undo deleted a record another run created")
	}
}

// An external ID held by several records (the field not marked unique) is
// refused, not retried forever.
func TestUpsertOnANonUniqueExternalIDIsInvalid(t *testing.T) {
	c, sf := newConn(t)
	for _, id := range []string{"001000000000001AAA", "001000000000002AAA"} {
		sf.Put("Account", id, map[string]any{"ERP_Customer_Number__c": "C5", "Name": "Dup"}, time.Now())
	}
	_, err := c.Commit(context.Background(), "upsert-account", "k", json.RawMessage(`{"customerNumber": "C5", "name": "X", "city": "Y"}`))
	if !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

// An invoice upserted with its account set through the account's ERP
// number: Salesforce links the account; an unknown number is refused.
func TestUpsertSetsALookupByTheRelatedExternalID(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	sf.Put("Account", "001000000000042AAA", map[string]any{"ERP_Customer_Number__c": "C0001", "Name": "Bianchi Srl"}, time.Now())
	inv := `{"invoiceNumber": "FV2026-0042", "customerNumber": "C0001", "total": 1220.5, "status": "Open"}`
	out, err := c.Commit(ctx, "upsert-invoice", "k1", json.RawMessage(inv))
	if err != nil {
		t.Fatal(err)
	}
	var r UpdateResult
	json.Unmarshal(out, &r)
	rec := sf.Get("Invoice__c", r.ID)
	if !r.Created || rec["Account__c"] != "001000000000042AAA" || rec["ERP_Invoice_Number__c"] != "FV2026-0042" || rec["Amount__c"] != 1220.5 {
		t.Fatalf("invoice %v (%+v)", rec, r)
	}
	if err := c.Confirm(ctx, "k1", out); err != nil {
		t.Fatal(err)
	}
	// Paid later: the same record is updated.
	paid := strings.Replace(inv, `"Open"`, `"Paid"`, 1)
	again, err := c.Commit(ctx, "upsert-invoice", "k2", json.RawMessage(paid))
	if err != nil {
		t.Fatal(err)
	}
	var r2 UpdateResult
	json.Unmarshal(again, &r2)
	if r2.Created || r2.ID != r.ID || sf.Get("Invoice__c", r.ID)["Status__c"] != "Paid" || r2.Previous["Status__c"] != "Open" {
		t.Fatalf("paid: %+v", r2)
	}
	unknown := strings.Replace(strings.Replace(inv, "C0001", "C9999", 1), "0042", "0043", 1)
	if _, err := c.Commit(ctx, "upsert-invoice", "k3", json.RawMessage(unknown)); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown account: %v", err)
	}
}

// Undoing an upsert that moved a record to another account puts the
// account back: the lookup's ID is what was captured.
func TestRestoreAnUpsertPutsTheLookupBack(t *testing.T) {
	c, sf := newConn(t)
	ctx := context.Background()
	sf.Put("Account", "001000000000041AAA", map[string]any{"ERP_Customer_Number__c": "C0001"}, time.Now())
	sf.Put("Account", "001000000000042AAA", map[string]any{"ERP_Customer_Number__c": "C0002"}, time.Now())
	first, err := c.Commit(ctx, "upsert-invoice", "k1", json.RawMessage(`{"invoiceNumber": "FV-1", "customerNumber": "C0001", "total": 10, "status": "Open"}`))
	if err != nil {
		t.Fatal(err)
	}
	var r UpdateResult
	json.Unmarshal(first, &r)
	moved, err := c.Commit(ctx, "upsert-invoice", "k2", json.RawMessage(`{"invoiceNumber": "FV-1", "customerNumber": "C0002", "total": 10, "status": "Open"}`))
	if err != nil || sf.Get("Invoice__c", r.ID)["Account__c"] != "001000000000042AAA" {
		t.Fatalf("move: %v %v", err, sf.Get("Invoice__c", r.ID))
	}
	if _, err := c.Commit(ctx, "restore-invoice", "k2#compensate", moved); err != nil {
		t.Fatal(err)
	}
	if got := sf.Get("Invoice__c", r.ID)["Account__c"]; got != "001000000000041AAA" {
		t.Fatalf("account after undo: %v", got)
	}
}

// A field the mapping leaves out keeps its value in Salesforce (an ERP
// without due dates must not clear one kept there); null clears it.
func TestWritesSetOnlyTheFieldsTheRecordHas(t *testing.T) {
	op := Operation{Fields: map[string]string{"Name": "name", "Due_Date__c": "dueDate", "Status__c": "status"}}
	got := fieldsOf(op, map[string]any{"name": "FV1", "status": nil})
	if len(got) != 2 || got["Name"] != "FV1" || got["Status__c"] != nil {
		t.Fatalf("%v", got)
	}
	if _, ok := got["Due_Date__c"]; ok {
		t.Fatalf("a field the record lacks is set: %v", got)
	}
}
