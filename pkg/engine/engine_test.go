package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/fduser123-coding/turgon/internal/pgtest"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/debezium"
	"github.com/fduser123-coding/turgon/pkg/connector/odoo"
	"github.com/fduser123-coding/turgon/pkg/connector/odoo/odootest"
	"github.com/fduser123-coding/turgon/pkg/connector/postgres"
	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/b1test"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/bctest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/dataversetest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/exacttest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/hubspottest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/netsuitetest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/qbotest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/shoptest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/stripetest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/xerotest"
	"github.com/fduser123-coding/turgon/pkg/connector/salesforce"
	"github.com/fduser123-coding/turgon/pkg/connector/salesforce/sftest"
	"github.com/fduser123-coding/turgon/pkg/connector/sap"
	"github.com/fduser123-coding/turgon/pkg/connector/sap/saptest"
	"github.com/fduser123-coding/turgon/pkg/identity"
	"github.com/fduser123-coding/turgon/pkg/metrics"
	"github.com/fduser123-coding/turgon/pkg/policy"
	"github.com/fduser123-coding/turgon/pkg/store/pgstore"
	"github.com/fduser123-coding/turgon/pkg/verifier"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// fixture runs the example shop-orders-to-erp recipe against Postgres.
type fixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	schema   string
	rt       *Runtime
	store    *pgstore.Store
	auditLog *bytes.Buffer
	tokens   *connector.MemoryTokens
	// edit changes the compiled spec before the runtime starts.
	edit func(*compiler.RuntimeSpec)
	// mock stands in for activities in run's test environment.
	mock func(*testsuite.TestWorkflowEnvironment)
	// sweeps makes dispatch sweep linked records, by the clock now (nil:
	// time.Now).
	sweeps bool
	now    func() time.Time
	// inbox makes dispatch drain the inbox, for events that arrive by
	// subscription.
	inbox bool
}

// linked checks that the saga linked its ERP order to the Shopify order,
// so the ERP's later events about it resolve back.
func (f *fixture) linked(system string, shopifyID any) {
	f.t.Helper()
	var n int
	err := f.pool.QueryRow(context.Background(), "SELECT count(*) FROM turgon_xref WHERE entity = 'SalesOrder' AND system = $1 AND master_id = $2 AND source_id <> ''",
		system, fmt.Sprint(shopifyID)).Scan(&n)
	if err != nil || n != 1 {
		f.t.Fatalf("links of the %s order to Shopify order %v: %d, %v", system, shopifyID, n, err)
	}
}

// unlinked checks that a saga's undo removed the link its write made.
func (f *fixture) unlinked(system string) {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), "SELECT count(*) FROM turgon_xref WHERE entity = 'SalesOrder' AND system = $1", system).Scan(&n); err != nil || n != 0 {
		f.t.Fatalf("links of undone %s writes: %d, %v", system, n, err)
	}
}

// localize rewrites the example's schema names so parallel tests do not collide.
func localize(s, schema string) string {
	s = strings.ReplaceAll(s, "shop.", schema+"_shop.")
	s = strings.ReplaceAll(s, "erp.", schema+"_erp.")
	s = strings.ReplaceAll(s, "SCHEMA IF NOT EXISTS shop", "SCHEMA IF NOT EXISTS "+schema+"_shop")
	return strings.ReplaceAll(s, "SCHEMA IF NOT EXISTS erp", "SCHEMA IF NOT EXISTS "+schema+"_erp")
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureFor(t, "shop-orders-to-erp", nil)
}

// newFixtureFor compiles the named example recipe and connects it: Postgres
// endpoints to the test database, others through extra secrets.
func newFixtureFor(t *testing.T, recipe string, extra connector.StaticSecrets, rewrites ...func(string) string) *fixture {
	t.Helper()
	return newFixtureWith(t, recipe, extra, false, rewrites...)
}

// newFixtureWith also receives webhooks when webhooks is set.
func newFixtureWith(t *testing.T, recipe string, extra connector.StaticSecrets, webhooks bool, rewrites ...func(string) string) *fixture {
	t.Helper()
	return newFixtureReg(t, recipe, extra, webhooks, nil, rewrites...)
}

// newFixtureReg also runs the connectors in reg (sidecars, say).
func newFixtureReg(t *testing.T, recipe string, extra connector.StaticSecrets, webhooks bool, reg connector.Registry, rewrites ...func(string) string) *fixture {
	t.Helper()
	pool, schema := pgtest.Pool(t)
	ctx := context.Background()
	sql, err := os.ReadFile("../../examples/sql/demo.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, localize(string(sql), schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+"_shop CASCADE; DROP SCHEMA IF EXISTS "+schema+"_erp CASCADE")
	})
	if err := pgstore.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	store := pgstore.New(pool)
	if err := store.PutXref(ctx, "Customer", "shop-db", "ada@example.com", "C-100"); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, pool: pool, schema: schema, store: store, tokens: &connector.MemoryTokens{}}
	f.rt, f.auditLog = f.runtime(recipe, extra, webhooks, reg, rewrites...)
	return f
}

// also returns a fixture for another recipe on the same database, systems
// and tokens.
func (f *fixture) also(recipe string, extra connector.StaticSecrets, rewrites ...func(string) string) *fixture {
	g := *f
	g.edit = nil // the other recipe is compiled as it is
	g.rt, g.auditLog = g.runtime(recipe, extra, false, nil, rewrites...)
	return &g
}

func (f *fixture) runtime(recipe string, extra connector.StaticSecrets, webhooks bool, reg connector.Registry, rewrites ...func(string) string) (*Runtime, *bytes.Buffer) {
	t, ctx, schema, store := f.t, context.Background(), f.schema, f.store
	t.Helper()
	cat, err := catalog.Load("../../examples")
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := cat.Find(recipe)
	spec, rep, err := compiler.Compile(cat, obj, verifier.Options{})
	if err != nil {
		t.Fatalf("%v: %+v", err, rep.Errors())
	}
	for i := range spec.Spec.Connectors {
		c := &spec.Spec.Connectors[i]
		cfg := localize(string(c.Config), schema)
		for _, rw := range rewrites {
			cfg = rw(cfg)
		}
		c.Config = json.RawMessage(cfg)
	}
	if f.edit != nil {
		f.edit(spec)
	}

	url := pgtest.URL(t, schema)
	var buf bytes.Buffer
	secrets := connector.StaticSecrets{"openbao://shop-db/dsn": url, "openbao://erp-db/dsn": url}
	for k, v := range extra {
		secrets[k] = v
	}
	registry := connector.Registry{postgres.Name: postgres.Factory, salesforce.Name: salesforce.Factory, rest.Name: rest.Factory, sap.Name: sap.Factory,
		debezium.Name: debezium.Factory, odoo.Name: odoo.Factory}
	for name, f := range reg {
		registry[name] = f
	}
	rt, err := New(ctx, spec, Options{
		Registry: registry,
		// Connections whose systems rotate refresh tokens keep them here.
		Secrets:  connector.WithTokens(secrets, f.tokens),
		Store:    store,
		Resolver: store,
		Audit:    audit.New(&syncWriter{w: &buf}),
		Webhooks: webhooks,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	return rt, &buf
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (f *fixture) publish(orderNumber int, email string, total string) {
	f.t.Helper()
	payload := map[string]any{
		"order_number": orderNumber, "created_at": "2026-09-24T09:30:00Z", "total": total, "currency": "eur",
		"customer": map[string]any{"email": email},
		"items":    []any{map[string]any{"sku": "M-1", "qty": 2}},
	}
	b, _ := json.Marshal(payload)
	_, err := f.pool.Exec(context.Background(), "INSERT INTO "+f.schema+"_shop.outbox (event, payload) VALUES ('Order.Created', $1)", b)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) orders(where string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+f.schema+"_erp.sales_orders WHERE "+where).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// recorder is a Starter that remembers runs instead of starting them.
type recorder struct {
	runs  map[string]RunInput
	ids   []string
	calls int // including starts of IDs already started
}

func (r *recorder) Start(_ context.Context, id string, in RunInput) error {
	r.calls++
	if r.runs == nil {
		r.runs = map[string]RunInput{}
	}
	if _, dup := r.runs[id]; !dup {
		r.runs[id] = in
		r.ids = append(r.ids, id)
	}
	return nil
}

func (f *fixture) dispatch() []RunInput {
	f.t.Helper()
	out, err := f.tryDispatch()
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// tryDispatch is dispatch that returns the pass's error.
func (f *fixture) tryDispatch() ([]RunInput, error) {
	f.t.Helper()
	rec := &recorder{}
	d := &Dispatcher{Runtime: f.rt, Cursors: f.store, Starter: rec, Now: f.now}
	if f.sweeps {
		d.Links = f.store
	}
	if f.inbox {
		d.Inbox = f.store
	}
	_, err := d.Poll(context.Background())
	var out []RunInput
	for _, id := range rec.ids {
		out = append(out, rec.runs[id])
	}
	return out, err
}

// run executes one workflow in Temporal's test environment, sending the
// given approval signals one simulated hour apart.
func (f *fixture) run(in RunInput, signals ...ApprovalSignal) (RunResult, error, []PendingApproval) {
	f.t.Helper()
	var s testsuite.WorkflowTestSuite
	s.SetMetricsHandler(metrics.Temporal())
	env := s.NewTestWorkflowEnvironment()
	Register(env, f.rt.Activities)
	if f.mock != nil {
		f.mock(env)
	}
	var seen []PendingApproval
	for i, sig := range signals {
		sig := sig
		env.RegisterDelayedCallback(func() {
			if v, err := env.QueryWorkflow(QueryPending); err == nil {
				var p *PendingApproval
				if v.Get(&p) == nil && p != nil {
					seen = append(seen, *p)
					if sig.Digest == "" {
						sig.Digest = p.Digest // the approver saw this request
					}
				}
			}
			env.SignalWorkflow(SignalApproval, sig)
		}, time.Duration(i+1)*time.Hour)
	}
	env.ExecuteWorkflow(IntegrationWorkflow, in)
	if !env.IsWorkflowCompleted() {
		f.t.Fatal("workflow did not complete")
	}
	var res RunResult
	err := env.GetWorkflowError()
	if err == nil {
		_ = env.GetWorkflowResult(&res)
	}
	return res, err, seen
}

func approve(step string) ApprovalSignal {
	return ApprovalSignal{Step: step, Status: "approved", By: "controller@customer", Note: "matches the PO"}
}

func errType(err error) string {
	var app *temporal.ApplicationError
	if errors.As(err, &app) {
		return app.Type()
	}
	return ""
}

func TestEndToEndShopOrderToERP(t *testing.T) {
	f := newFixture(t)
	f.publish(1001, "Ada@Example.com", "1200.50")

	runs := f.dispatch()
	if len(runs) != 1 || RunID("shop-orders-to-erp", runs[0].Event) != "shop-orders-to-erp/1" {
		t.Fatalf("runs = %+v", runs)
	}
	if again := f.dispatch(); len(again) != 0 {
		t.Fatalf("cursor did not advance: %d runs", len(again))
	}

	res, err, pending := f.run(runs[0], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Writes) != 1 || res.Writes[0].Status != writeguard.StatusCommitted {
		t.Fatalf("result = %+v", res)
	}
	// The approver saw a real dry-run of the ERP insert before approving.
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"mode":"rollback"`) ||
		!strings.Contains(string(pending[0].Preview), `"customer_id":"C-100"`) {
		t.Fatalf("pending approval = %+v", pending)
	}
	// Only mapped and resolved fields are written; source fields are not.
	var payload map[string]any
	_ = json.Unmarshal(pending[0].Request.Payload, &payload)
	want := []string{"currency", "customerId", "customerRef", "externalId", "lines", "netValue", "orderDate"}
	if got := sortedKeys(payload); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("write payload fields = %v, want %v", got, want)
	}
	if n := f.orders(`external_id = 'SHOP-1001' AND customer_id = 'C-100' AND net_value = 1200.50
		AND currency = 'EUR' AND lines = '[{"material":"M-1","quantity":2}]' AND status = 'open'`); n != 1 {
		t.Fatalf("expected the mapped order in the ERP, found %d", n)
	}

	// A re-delivered event is recognized; nothing is written twice and no
	// one is asked to approve again.
	res, err, pending = f.run(runs[0])
	if err != nil || res.Writes[0].Status != writeguard.StatusDuplicate || len(pending) != 0 || f.orders("true") != 1 {
		t.Fatalf("replay: %+v %v %d pending, %d orders", res, err, len(pending), f.orders("true"))
	}

	if _, err := audit.Verify(bytes.NewReader(f.auditLog.Bytes())); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
	if !strings.Contains(f.auditLog.String(), `"note":"matches the PO"`) {
		t.Error("the approver's note is not in the audit log")
	}
	for _, action := range []string{"writeback.simulated", "writeback.approval", "writeback.committed", "writeback.duplicate"} {
		if !strings.Contains(f.auditLog.String(), `"action":"`+action+`"`) {
			t.Errorf("audit log has no %s entry", action)
		}
	}
}

func TestRejectedApprovalWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.publish(1002, "ada@example.com", "99.00")
	_, err, _ := f.run(f.dispatch()[0], ApprovalSignal{Step: "03-write", Status: "rejected", By: "controller@customer"})
	if errType(err) != ErrTypeRejected || f.orders("true") != 0 || !strings.Contains(err.Error(), "write rejected by controller@customer") {
		t.Fatalf("err = %v (%s), orders = %d", err, errType(err), f.orders("true"))
	}
}

func TestUnknownCustomerGoesToSteward(t *testing.T) {
	f := newFixture(t)
	f.publish(1003, "grace@example.com", "10.00")
	_, err, _ := f.run(f.dispatch()[0])
	if errType(err) != ErrTypeUnresolved || !strings.Contains(err.Error(), "data steward") || f.orders("true") != 0 {
		t.Fatalf("err = %v", err)
	}
	// The failure names what the steward must link.
	var app *temporal.ApplicationError
	var u Unresolved
	if !errors.As(err, &app) || app.Details(&u) != nil || u.Entity != "Customer" || u.System != "shop-db" || u.Ref != "grace@example.com" {
		t.Fatalf("details = %+v", u)
	}
}

func TestLaterFailureCompensatesEarlierWrite(t *testing.T) {
	f := newFixture(t)
	f.publish(1004, "ada@example.com", "500.00")
	in := f.dispatch()[0]
	// Extend the compiled workflow: after the order is written, a second
	// order with an invalid value fails at commit, so the first is undone.
	write := *in.Workflow.Steps[2].Write
	write.Simulation = ""
	write.IdempotencyKey = "{{ doc.externalId }}"
	in.Workflow.Steps = append(in.Workflow.Steps,
		compiler.WorkflowStep{Name: "04-map", Map: &compiler.MapConfig{Mapping: "test-negative@1", Fields: map[string]string{
			"externalId": "externalId & '-B'", "customerId": "customerId", "orderDate": "orderDate",
			"netValue": "-1", "currency": "currency",
		}}},
		compiler.WorkflowStep{Name: "05-write", Write: &write},
	)
	_, err, _ := f.run(in, approve("03-write"), approve("05-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if f.orders("external_id = 'SHOP-1004' AND status = 'cancelled'") != 1 || f.orders("external_id = 'SHOP-1004-B'") != 0 {
		t.Fatalf("expected SHOP-1004 cancelled and no SHOP-1004-B")
	}
	if !strings.Contains(f.auditLog.String(), `"reason":"compensating create-sales-order"`) {
		t.Error("compensation not audited")
	}
}

func TestRender(t *testing.T) {
	src := map[string]any{"order_number": float64(1001), "nested": map[string]any{"id": "x"}}
	doc := map[string]any{"externalId": "SHOP-1001"}
	for tmpl, want := range map[string]string{
		"SHOP-{{ source.order_number }}":            "SHOP-1001",
		"{{source.nested.id}}/{{ doc.externalId }}": "x/SHOP-1001",
	} {
		if got, err := Render(tmpl, src, doc); err != nil || got != want {
			t.Errorf("Render(%q) = %q, %v", tmpl, got, err)
		}
	}
	for _, bad := range []string{"{{ source.missing }}", "{{ source.nested }}", "   "} {
		if _, err := Render(bad, src, doc); err == nil {
			t.Errorf("Render(%q) succeeded", bad)
		}
	}
}

func TestFailedCompensationIsReportedForOperators(t *testing.T) {
	f := newFixture(t)
	f.publish(1005, "ada@example.com", "500.00")
	in := f.dispatch()[0]
	first := *in.Workflow.Steps[2].Write
	first.Compensation = "not-configured" // the undo cannot run
	in.Workflow.Steps[2].Write = &first
	second := first
	second.Simulation, second.IdempotencyKey = "", "{{ doc.externalId }}"
	in.Workflow.Steps = append(in.Workflow.Steps,
		compiler.WorkflowStep{Name: "04-map", Map: &compiler.MapConfig{Mapping: "test-negative@1", Fields: map[string]string{
			"externalId": "externalId & '-B'", "customerId": "customerId", "orderDate": "orderDate", "netValue": "-1", "currency": "currency",
		}}},
		compiler.WorkflowStep{Name: "05-write", Write: &second},
	)
	_, err, _ := f.run(in, approve("03-write"), approve("05-write"))
	if errType(err) != ErrTypeCompensationFailed || !strings.Contains(err.Error(), "check constraint") {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if f.orders("external_id = 'SHOP-1005' AND status = 'open'") != 1 {
		t.Fatal("expected the uncompensated order to remain for an operator")
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

const (
	wonDeal = "006000000000001AAA"
	account = "001000000000001AAA"
)

func newSalesforceFixture(t *testing.T) (*fixture, *sftest.Server) {
	t.Helper()
	sf := sftest.New()
	t.Cleanup(sf.Close)
	f := newFixtureFor(t, "salesforce-won-deals-to-erp", connector.StaticSecrets{"openbao://salesforce/prod-jwt": sf.Credentials()})
	if err := f.store.PutXref(context.Background(), "Customer", "salesforce-prod", account, "C-100"); err != nil {
		t.Fatal(err)
	}
	sf.Put("Opportunity", wonDeal, map[string]any{
		"StageName": "Closed Won", "AccountId": account, "Amount": 1200.5, "CloseDate": "2026-09-24",
		"CurrencyIsoCode": "EUR", "ERP_Order_Number__c": nil,
		"OpportunityLineItems": map[string]any{"totalSize": 1, "done": true, "records": []any{
			map[string]any{"attributes": map[string]any{"type": "OpportunityLineItem"}, "Quantity": 2,
				"Product2": map[string]any{"attributes": map[string]any{"type": "Product2"}, "ProductCode": "M-1"}},
		}},
	}, time.Now().Add(-time.Minute))
	return f, sf
}

func TestSalesforceWonDealBecomesERPOrderAndIsLinkedBack(t *testing.T) {
	f, sf := newSalesforceFixture(t)
	runs := f.dispatch()
	if len(runs) != 1 || connector.RecordID(runs[0].Event.ID) != wonDeal {
		t.Fatalf("runs = %+v", runs)
	}
	res, err, pending := f.run(runs[0], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Writes) != 2 || res.Writes[0].Status != writeguard.StatusCommitted || res.Writes[1].Status != writeguard.StatusCommitted {
		t.Fatalf("writes = %+v", res.Writes)
	}
	// Only the high-risk ERP write needed a person; the low-risk write-back did not.
	if len(pending) != 1 || pending[0].Step != "03-write" {
		t.Fatalf("pending = %+v", pending)
	}
	if f.orders(`external_id = '`+wonDeal+`' AND customer_id = 'C-100' AND net_value = 1200.50
		AND lines = '[{"material":"M-1","quantity":2}]'`) != 1 {
		t.Fatal("ERP order missing or mis-mapped")
	}
	var erpID int64
	_ = f.pool.QueryRow(context.Background(), "SELECT id FROM "+f.schema+"_erp.sales_orders").Scan(&erpID)
	if got := sf.Get("Opportunity", wonDeal)["ERP_Order_Number__c"]; got != fmt.Sprint(erpID) {
		t.Fatalf("opportunity links to %v, want %d", got, erpID)
	}
}

func TestFailedWriteBackCancelsERPOrder(t *testing.T) {
	f, sf := newSalesforceFixture(t)
	sf.FailPatch = func(string, string, map[string]any) (int, string, string) {
		return 400, "FIELD_CUSTOM_VALIDATION_EXCEPTION", "Opportunity is locked for finance review"
	}
	_, err, _ := f.run(f.dispatch()[0], approve("03-write"))
	if errType(err) != ErrTypeInvalid || !strings.Contains(err.Error(), "locked for finance review") {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if f.orders(`external_id = '`+wonDeal+`' AND status = 'cancelled'`) != 1 {
		t.Fatal("ERP order was not cancelled after the write-back failed")
	}
	if v := sf.Get("Opportunity", wonDeal)["ERP_Order_Number__c"]; v != nil {
		t.Fatalf("opportunity changed: %v", v)
	}
}

func TestApprovalMustMatchThePendingRequest(t *testing.T) {
	f := newFixture(t)
	f.publish(1006, "ada@example.com", "10.00")
	in := f.dispatch()[0]
	in.ApprovalTimeout = 4 * time.Hour
	// A stale decision (wrong digest) and one for another step are both
	// ignored; with no valid decision the approval times out as a rejection.
	_, err, pending := f.run(in,
		ApprovalSignal{Step: "03-write", Digest: "0000", Status: "approved", By: "mallory"},
		ApprovalSignal{Step: "05-write", Digest: "x", Status: "approved", By: "mallory"},
	)
	if len(pending) != 2 || errType(err) != ErrTypeRejected || f.orders("true") != 0 {
		t.Fatalf("err = %v (%s), %d pending seen, %d orders", err, errType(err), len(pending), f.orders("true"))
	}
	if !strings.Contains(f.auditLog.String(), `"by":"turgon/approval-timeout"`) && !strings.Contains(f.auditLog.String(), `"actor":"turgon/approval-timeout"`) {
		t.Error("timeout rejection not audited")
	}
}

func TestPolicyDenialStopsBeforeAnyoneIsAsked(t *testing.T) {
	f := newFixture(t)
	// Rebuild the runtime with a freeze pack added to the recipe's policies.
	spec := *f.rt.Spec
	spec.Spec.Policies = append(append([]compiler.PolicyRef{}, spec.Spec.Policies...), compiler.PolicyRef{
		Name: "erp-freeze", Rego: "package turgon.writeback\ndeny contains \"ERP writes are frozen for the year-end close\" if input.recipe == \"shop-orders-to-erp\"",
	})
	spec.Spec.Workflows = append([]compiler.Workflow{}, spec.Spec.Workflows...)
	spec.Spec.Workflows[0].Policies = append(append([]string{}, spec.Spec.Workflows[0].Policies...), "erp-freeze")
	d, err := recipeDeciders(context.Background(), &spec, policy.WritebackDefault{})
	if err != nil {
		t.Fatal(err)
	}
	f.rt.Activities.Guard = mustGuard(t, f, d)

	f.publish(1007, "ada@example.com", "10.00")
	_, err, pending := f.run(f.dispatch()[0], approve("03-write"))
	if errType(err) != ErrTypeDenied || !strings.Contains(err.Error(), "denied") || len(pending) != 0 || f.orders("true") != 0 {
		t.Fatalf("err = %v (%s), pending = %d, orders = %d", err, errType(err), len(pending), f.orders("true"))
	}
	if !strings.Contains(f.auditLog.String(), "frozen for the year-end close") {
		t.Error("the denial reason is not in the audit log")
	}
}

func mustGuard(t *testing.T, f *fixture, d policy.Decider) *writeguard.Guard {
	t.Helper()
	targets := map[string]writeguard.TargetConfig{}
	for _, c := range f.rt.Spec.Spec.Connectors {
		if inst, ok := f.rt.instances[c.Endpoint]; ok {
			targets[c.Endpoint] = writeguard.TargetConfig{Target: inst, Limits: c.Limits, Metered: c.Metered}
		}
	}
	g, err := writeguard.New(writeguard.Config{Targets: targets, Policy: d, Audit: audit.New(&syncWriter{w: f.auditLog}), Store: f.store})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// newShopifyFixture runs the shopify-store-orders-to-erp recipe against the
// fake Shopify store and Postgres.
func newShopifyFixture(t *testing.T) (*fixture, *shoptest.Shop, int64) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	f := newFixtureFor(t, "shopify-store-orders-to-erp", connector.StaticSecrets{"openbao://shopify-store/token": "shpat_test"},
		func(cfg string) string {
			return strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		})
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", "C-100"); err != nil {
		t.Fatal(err)
	}
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-09-24T09:30:00-04:00",
		"subtotal_price": "310.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 3}},
	})
	return f, shop, id
}

func TestShopifyOrderBecomesERPOrderAndIsNotedBack(t *testing.T) {
	f, shop, id := newShopifyFixture(t)
	runs := f.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != fmt.Sprint(id) {
		t.Fatalf("runs = %+v", runs)
	}
	res, err, pending := f.run(runs[0], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Writes) != 2 || res.Writes[1].Status != writeguard.StatusCommitted || len(pending) != 1 {
		t.Fatalf("writes = %+v, pending = %d", res.Writes, len(pending))
	}
	ext := fmt.Sprintf("SHOPIFY-%d", id)
	if f.orders(`external_id = '`+ext+`' AND customer_id = 'C-100' AND net_value = 310.00 AND currency = 'EUR'
		AND lines = '[{"material":"M-1","quantity":3}]'`) != 1 {
		t.Fatal("ERP order missing or mis-mapped")
	}
	var erpID int64
	_ = f.pool.QueryRow(context.Background(), "SELECT id FROM "+f.schema+"_erp.sales_orders").Scan(&erpID)
	if got := shop.Order(id)["note"]; got != fmt.Sprintf("ERP order %d", erpID) {
		t.Fatalf("Shopify note = %v", got)
	}
	// The write-back was previewed from the order's current note, read back
	// after it was written, and audited with its previous value.
	log := f.auditLog.String()
	if !strings.Contains(log, `"proposed":{"note":"ERP order`) || !strings.Contains(log, `"previous":{"note":null}`) {
		t.Fatalf("write-back not previewed or audited:\n%s", log)
	}
	if shop.Requests["GET /orders/"+fmt.Sprint(id)+".json"] < 3 {
		t.Errorf("expected capture, preview and confirmation reads: %v", shop.Requests)
	}

	// A second poll finds nothing new: the cursor moved past the order.
	if again := f.dispatch(); len(again) != 0 {
		t.Fatalf("re-dispatched %+v", again)
	}
	f.linked("erp-db", id)
}

func TestShopifyRejectionCancelsTheERPOrder(t *testing.T) {
	f, shop, id := newShopifyFixture(t)
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("03-write"))
	if errType(err) != ErrTypeInvalid || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if f.orders(fmt.Sprintf(`external_id = 'SHOPIFY-%d' AND status = 'cancelled'`, id)) != 1 {
		t.Fatal("ERP order was not cancelled after Shopify rejected the note")
	}
	if shop.Order(id)["note"] != nil {
		t.Fatal("Shopify order changed")
	}
}

// newS4Fixture runs the shopify-store-orders-to-s4 recipe against the fake
// Shopify store and the fake S/4HANA system.
func newS4Fixture(t *testing.T) (*fixture, *shoptest.Shop, *saptest.S4, int64) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	s4 := saptest.New("TURGON_COMM", "s3cret", "")
	srv := httptest.NewServer(s4)
	t.Cleanup(srv.Close)
	f := newFixtureFor(t, "shopify-store-orders-to-s4", connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test", "openbao://s4-prod/comm-user": "TURGON_COMM:s3cret",
	}, func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		return strings.ReplaceAll(cfg, "https://my300000-api.s4hana.cloud.sap", srv.URL)
	})
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", "C-100"); err != nil {
		t.Fatal(err)
	}
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-09-24T09:30:00-04:00",
		"subtotal_price": "705.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 3}},
	})
	return f, shop, s4, id
}

func TestShopifyOrderBecomesS4Order(t *testing.T) {
	f, shop, s4, id := newS4Fixture(t)
	res, err, pending := f.run(f.dispatch()[0], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	// The approver saw SAP's simulation: SAP's price for the order.
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"TotalNetAmount":"705.00"`) || !strings.Contains(string(pending[0].Preview), `"mode":"testrun"`) {
		t.Fatalf("pending = %+v", pending)
	}
	orders := s4.Orders()
	if len(orders) != 1 || len(res.Writes) != 2 {
		t.Fatalf("S/4 orders %v, writes %+v", orders, res.Writes)
	}
	o := s4.Order(orders[0])
	if o["SoldToParty"] != "C-100" || o["PurchaseOrderByCustomer"] != fmt.Sprintf("SHOPIFY-%d", id) || o["SalesOrderDate"] != "/Date(1790208000000)/" {
		t.Fatalf("S/4 order = %v", o)
	}
	if got := shop.Order(id)["note"]; got != "ERP order "+orders[0] {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("s4-prod", id)
}

func TestShopifyRejectionDeletesTheS4Order(t *testing.T) {
	f, shop, s4, _ := newS4Fixture(t)
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("03-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if n := s4.Requests["DELETE API_SALES_ORDER_SRV/A_SalesOrder('1')"]; n != 1 || len(s4.Orders()) != 0 {
		t.Fatalf("the S/4 order was not deleted: orders %v, requests %v", s4.Orders(), s4.Requests)
	}
}

// newStripeFixture runs the stripe-payments-to-erp recipe against the fake
// Stripe account and Postgres.
func newStripeFixture(t *testing.T) (*fixture, *stripetest.Stripe) {
	t.Helper()
	st := stripetest.New("rk_test_turgon")
	t.Cleanup(st.Close)
	f := newFixtureFor(t, "stripe-payments-to-erp", connector.StaticSecrets{"openbao://stripe-billing/restricted-key": "rk_test_turgon"},
		func(cfg string) string { return strings.ReplaceAll(cfg, "https://api.stripe.com", st.URL()) })
	if err := f.store.PutXref(context.Background(), "Customer", "stripe-billing", "cus_ada", "C-100"); err != nil {
		t.Fatal(err)
	}
	return f, st
}

func (f *fixture) payments(where string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+f.schema+"_erp.payments WHERE "+where).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestStripePaymentsAreRecordedWithoutAPerson(t *testing.T) {
	f, st := newStripeFixture(t)
	a := st.PayInvoice("cus_ada", 123450, "eur")
	b := st.PayInvoice("cus_ada", 9900, "eur")
	runs := f.dispatch()
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	for _, in := range runs {
		res, err, pending := f.run(in)
		if err != nil {
			t.Fatal(err)
		}
		// Low-risk writes under the threshold need no approval.
		if len(pending) != 0 || len(res.Writes) != 2 || res.Writes[1].Status != writeguard.StatusCommitted {
			t.Fatalf("writes = %+v, pending = %d", res.Writes, len(pending))
		}
	}
	if f.payments(`external_id = '`+a+`' AND customer_id = 'C-100' AND amount = 1234.50 AND currency = 'EUR'
		AND paid_on = '2026-09-25' AND invoice_ref = 'TURGON-0001'`) != 1 || f.payments("true") != 2 {
		t.Fatal("ERP payments missing or mis-mapped")
	}
	var id int64
	_ = f.pool.QueryRow(context.Background(), "SELECT id FROM "+f.schema+"_erp.payments WHERE external_id = $1", b).Scan(&id)
	if md := st.Invoice(b)["metadata"].(map[string]any); md["erp_payment_id"] != fmt.Sprint(id) {
		t.Fatalf("invoice metadata %v, want ERP payment %d", md, id)
	}
	if again := f.dispatch(); len(again) != 0 {
		t.Fatalf("re-dispatched %d", len(again))
	}
}

func TestLargePaymentsWaitForApproval(t *testing.T) {
	f, st := newStripeFixture(t)
	st.PayInvoice("cus_ada", 6_000_000, "eur") // 60,000.00: above the approval threshold
	_, err, pending := f.run(f.dispatch()[0], approve("03-write"))
	if err != nil || len(pending) != 1 || !strings.Contains(strings.Join(pending[0].Reasons, ","), "amount above approval threshold") {
		t.Fatalf("err %v, pending %+v", err, pending)
	}
}

func TestStripeRejectionVoidsTheERPPayment(t *testing.T) {
	f, st := newStripeFixture(t)
	id := st.PayInvoice("cus_ada", 5000, "eur")
	st.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0])
	if errType(err) != ErrTypeInvalid || !strings.Contains(err.Error(), "locked for accounting review") {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if f.payments(`external_id = '`+id+`' AND status = 'voided'`) != 1 {
		t.Fatal("ERP payment was not voided after Stripe rejected the link")
	}
}

func (f *fixture) runFor(shop *shoptest.Shop, email string) (RunResult, error, []PendingApproval) {
	f.t.Helper()
	id := shop.AddOrder(map[string]any{
		"name": "#2001", "email": email, "created_at": "2026-09-25T09:00:00Z",
		"subtotal_price": "80.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})
	for _, in := range f.dispatch() {
		if in.Event.ID == fmt.Sprint(id) {
			return f.run(in, approve("03-write"))
		}
	}
	f.t.Fatalf("no run for order %d", id)
	return RunResult{}, nil, nil
}

// An address already linked in another system is the same customer: the
// probabilistic strategy links it without a person, and audits the match.
func TestKnownAddressIsMatchedAutomatically(t *testing.T) {
	f, shop, _ := newShopifyFixture(t)
	ctx := context.Background()
	if err := f.store.Link(ctx, "Customer", "shop-db", "grace@lovelace-gmbh.example", "C-100",
		identity.Attributes{"email": "grace@lovelace-gmbh.example", "domain": "lovelace-gmbh.example"}); err != nil {
		t.Fatal(err)
	}
	res, err, _ := f.runFor(shop, "Grace@Lovelace-GmbH.example")
	if err != nil || res.Writes[0].Status != writeguard.StatusCommitted {
		t.Fatalf("err %v, writes %+v", err, res.Writes)
	}
	if f.orders(`customer_id = 'C-100' AND external_id LIKE 'SHOPIFY-%' AND net_value = 80`) != 1 {
		t.Fatal("order not booked to the matched customer")
	}
	log := f.auditLog.String()
	if !strings.Contains(log, `"actor":"turgon/resolver","action":"xref.matched"`) || !strings.Contains(log, "same email address") {
		t.Fatalf("match not audited:\n%s", log)
	}
	if id, ok, _ := f.store.Xref(ctx, "Customer", "shopify-store", "grace@lovelace-gmbh.example"); !ok || id != "C-100" {
		t.Fatal("the match was not kept")
	}
}

// A new buyer at a known company is not certain enough: a steward decides,
// with the company suggested, and the link is learned.
func TestNewBuyerAtKnownCompanyIsSuggestedThenLearned(t *testing.T) {
	f, shop, _ := newShopifyFixture(t)
	ctx := context.Background()
	if err := f.store.Link(ctx, "Customer", "shop-db", "ada@lovelace-gmbh.example", "C-100",
		identity.Attributes{"email": "ada@lovelace-gmbh.example", "domain": "lovelace-gmbh.example"}); err != nil {
		t.Fatal(err)
	}
	_, err, _ := f.runFor(shop, "edsger@lovelace-gmbh.example")
	var app *temporal.ApplicationError
	var u Unresolved
	if errType(err) != ErrTypeUnresolved || !errors.As(err, &app) || app.Details(&u) != nil {
		t.Fatalf("err %v", err)
	}
	if len(u.Suggestions) != 1 || u.Suggestions[0].Master != "C-100" || u.Suggestions[0].Score < 0.5 || u.Suggestions[0].Score >= 0.95 ||
		u.Suggestions[0].Reasons[0] != "same company email domain" || u.Attributes["domain"] != "lovelace-gmbh.example" {
		t.Fatalf("details %+v", u)
	}
	// The steward confirms the suggestion (as the console does, with the
	// run's attributes); the buyer's next order goes straight through.
	if err := f.store.Link(ctx, u.Entity, u.System, u.Ref, "C-100", u.Attributes); err != nil {
		t.Fatal(err)
	}
	if _, err, _ := f.runFor(shop, "edsger@lovelace-gmbh.example"); err != nil {
		t.Fatalf("after the steward's link: %v", err)
	}
	if f.orders(`customer_id = 'C-100' AND external_id LIKE 'SHOPIFY-%' AND net_value = 80`) != 1 {
		t.Fatal("order not booked")
	}
}

// Two master records share a domain: no automatic match, both suggested.
func TestAmbiguousMatchesGoToAPerson(t *testing.T) {
	f, shop, _ := newShopifyFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, "INSERT INTO "+f.schema+"_erp.customers (id, name) VALUES ('C-101', 'Lovelace Holding')"); err != nil {
		t.Fatal(err)
	}
	for master, email := range map[string]string{"C-100": "ada@lovelace.example", "C-101": "cfo@lovelace.example"} {
		if err := f.store.Link(ctx, "Customer", "shop-db", email, master, identity.Attributes{"email": email, "domain": "lovelace.example"}); err != nil {
			t.Fatal(err)
		}
	}
	_, err, _ := f.runFor(shop, "new@lovelace.example")
	var app *temporal.ApplicationError
	var u Unresolved
	if !errors.As(err, &app) || app.Details(&u) != nil || len(u.Suggestions) != 2 {
		t.Fatalf("err %v, details %+v", err, u)
	}
}

// newHubSpotFixture runs the hubspot-won-deals-to-erp recipe against the
// fake HubSpot account and Postgres. The buyer's address is known from the
// web shop, so the probabilistic match links it.
func newHubSpotFixture(t *testing.T) (*fixture, *hubspottest.HubSpot) {
	t.Helper()
	hs := hubspottest.New("pat-eu1-turgon")
	t.Cleanup(hs.Close)
	f := newFixtureFor(t, "hubspot-won-deals-to-erp", connector.StaticSecrets{"openbao://hubspot-crm/private-app-token": "pat-eu1-turgon"},
		func(cfg string) string { return strings.ReplaceAll(cfg, "https://api.hubapi.com", hs.URL()) })
	if err := f.store.Link(context.Background(), "Customer", "shop-db", "ada@lovelace-gmbh.example", "C-100",
		identity.Attributes{"email": "ada@lovelace-gmbh.example", "domain": "lovelace-gmbh.example"}); err != nil {
		t.Fatal(err)
	}
	return f, hs
}

// newDynamicsFixture runs the hubspot-won-deals-to-dynamics recipe
// against the fake HubSpot account and the fake Dataverse environment.
func newDynamicsFixture(t *testing.T) (*fixture, *hubspottest.HubSpot, *dataversetest.Dataverse) {
	t.Helper()
	hs := hubspottest.New("pat-eu1-turgon")
	t.Cleanup(hs.Close)
	dv := dataversetest.New("turgon-app", "s3cret")
	t.Cleanup(dv.Close)
	f := newFixtureFor(t, "hubspot-won-deals-to-dynamics", connector.StaticSecrets{
		"openbao://hubspot-crm/private-app-token": "pat-eu1-turgon",
		"openbao://dynamics-crm/app-registration": `{"clientId": "turgon-app", "clientSecret": "s3cret"}`,
	}, func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://api.hubapi.com", hs.URL())
		cfg = strings.ReplaceAll(cfg, "https://login.microsoftonline.com/contoso.onmicrosoft.com/oauth2/v2.0/token", dv.TokenURL(dv.URL()))
		return strings.ReplaceAll(cfg, "https://contoso.crm4.dynamics.com/api/data/v9.2", dv.URL()+dataversetest.API)
	})
	if err := f.store.PutXref(context.Background(), "Customer", "hubspot-crm", "ada@lovelace-gmbh.example", dataversetest.LovelaceGmbH); err != nil {
		t.Fatal(err)
	}
	return f, hs, dv
}

func TestHubSpotWonDealBecomesDynamicsOrder(t *testing.T) {
	f, hs, dv := newDynamicsFixture(t)
	id := hs.AddDeal(hubspotDeal("Ada@Lovelace-GmbH.example", "1500.50"))
	res, err, pending := f.run(f.dispatch()[0], approve("04-write"))
	if err != nil {
		t.Fatal(err)
	}
	// The approver saw the request Dataverse would get.
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"customerid_account@odata.bind":"/accounts(`+dataversetest.LovelaceGmbH+`)"`) {
		t.Fatalf("pending = %+v", pending)
	}
	o := dv.OrderByKey("hubspot-deal-" + id)
	if o == nil || o["totalamount"] != 1500.5 || o["_customerid_value"] != dataversetest.LovelaceGmbH || o["name"] != "HUBSPOT-"+id {
		t.Fatalf("Dataverse order = %v", o)
	}
	if got := hs.Deal(id)["erp_order_number"]; got != o["salesorderid"] {
		t.Fatalf("deal erp_order_number = %v, want the order GUID %v (writes %+v)", got, o["salesorderid"], res.Writes)
	}
	if n := dv.Orders(); n != 1 {
		t.Fatalf("orders = %d", n)
	}
}

func TestHubSpotRejectionDeletesTheDynamicsOrder(t *testing.T) {
	f, hs, dv := newDynamicsFixture(t)
	hs.AddDeal(hubspotDeal("Ada@Lovelace-GmbH.example", "990"))
	hs.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if dv.Orders() != 0 {
		t.Fatal("the Dynamics order was not deleted after HubSpot rejected the link")
	}
}

// newNetSuiteFixture runs the shopify-store-orders-to-netsuite recipe
// against the fake Shopify store and the fake NetSuite account.
func newNetSuiteFixture(t *testing.T) (*fixture, *shoptest.Shop, *netsuitetest.Account, int64) {
	f, shop, ns, id, _, _ := newNetSuiteFixtures(t)
	return f, shop, ns, id
}

// newNetSuiteFixtures also returns fixtures for the recipes on closed and
// on deleted NetSuite orders, on the same database and systems.
func newNetSuiteFixtures(t *testing.T) (*fixture, *shoptest.Shop, *netsuitetest.Account, int64, func() *fixture, func() *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	creds := rest.OAuth1Credentials{ConsumerKey: "ck", ConsumerSecret: "cs", TokenID: "ti", TokenSecret: "ts"}
	ns := netsuitetest.New("1234567_SB1", creds)
	t.Cleanup(ns.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test",
		"openbao://netsuite-erp/tba":    `{"consumerKey": "ck", "consumerSecret": "cs", "tokenId": "ti", "tokenSecret": "ts"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		return strings.ReplaceAll(cfg, "https://1234567-sb1.suitetalk.api.netsuite.com/services", ns.URL()+"/services")
	}
	f := newFixtureFor(t, "shopify-store-orders-to-netsuite", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", "1001"); err != nil {
		t.Fatal(err)
	}
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-09-24T09:30:00-04:00",
		"subtotal_price": "705.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 3}},
	})
	closed := func() *fixture { return f.also("netsuite-erp-closed-orders-to-shopify-note", secrets, rewrite) }
	deleted := func() *fixture { return f.also("netsuite-erp-deleted-orders-to-shopify-note", secrets, rewrite) }
	return f, shop, ns, id, closed, deleted
}

func TestShopifyOrderBecomesNetSuiteOrder(t *testing.T) {
	f, shop, ns, id := newNetSuiteFixture(t)
	_, err, pending := f.run(f.dispatch()[0], approve("04-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"items":[{"item":{"id":"102"},"quantity":3}]`) {
		t.Fatalf("pending = %+v", pending)
	}
	o := ns.OrderByExternalID(fmt.Sprintf("SHOPIFY-%d", id))
	if o == nil || o["total"] != 705.0 || o["tranDate"] != "2026-09-24" || o["entity"].(map[string]any)["id"] != "1001" {
		t.Fatalf("NetSuite order = %v", o)
	}
	if got := shop.Order(id)["note"]; got != "ERP order "+o["id"].(string) {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("netsuite-erp", id)
}

func TestShopifyRejectionDeletesTheNetSuiteOrder(t *testing.T) {
	f, shop, ns, _ := newNetSuiteFixture(t)
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if ns.Orders() != 0 {
		t.Fatal("the NetSuite order was not deleted after Shopify rejected the note")
	}
}

// newBusinessCentralFixture runs the shopify-store-orders-to-business-central
// recipe against the fake Shopify store and the fake Business Central company.
func newBusinessCentralFixture(t *testing.T) (*fixture, *shoptest.Shop, *bctest.BC) {
	f, shop, bc, _ := newBusinessCentralFixtures(t)
	return f, shop, bc
}

// newBusinessCentralFixtures also returns a fixture for the recipe on
// deleted Business Central orders, on the same database and systems.
func newBusinessCentralFixtures(t *testing.T) (*fixture, *shoptest.Shop, *bctest.BC, func() *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	bc := bctest.New("turgon-app", "s3cret")
	t.Cleanup(bc.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token":               "shpat_test",
		"openbao://business-central/app-registration": `{"clientId": "turgon-app", "clientSecret": "s3cret"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		cfg = strings.ReplaceAll(cfg, "https://login.microsoftonline.com", bc.URL())
		return strings.ReplaceAll(cfg, "https://api.businesscentral.dynamics.com/v2.0", bc.URL()+"/v2.0")
	}
	f := newFixtureFor(t, "shopify-store-orders-to-business-central", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", bctest.Adatum); err != nil {
		t.Fatal(err)
	}
	deleted := func() *fixture { return f.also("business-central-deleted-orders-to-shopify-note", secrets, rewrite) }
	return f, shop, bc, deleted
}

// A shop order becomes a Business Central order, at the shop's prices where
// it has them and the item card's where it has none, and its number goes on
// the Shopify order.
func TestShopifyOrderBecomesBusinessCentralOrder(t *testing.T) {
	f, shop, bc := newBusinessCentralFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "612.80", "currency": "eur", "line_items": []any{
			map[string]any{"sku": "M-1", "quantity": 1, "price": "420.00"},
			map[string]any{"sku": "M-2", "quantity": 1}},
	})
	_, err, pending := f.run(f.dispatch()[0], approve("04-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"lineObjectNumber":"1896-S"`) {
		t.Fatalf("pending = %+v", pending)
	}
	o := bc.OrderByExternal(fmt.Sprintf("SHOPIFY-%d", id))
	if o == nil || o["totalAmountExcludingTax"] != 612.8 || o["orderDate"] != "2026-11-05" || o["customerNumber"] != bctest.Adatum {
		t.Fatalf("Business Central order = %v", o)
	}
	if got := shop.Order(id)["note"]; got != "ERP order "+o["number"].(string) {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("business-central", id)
}

func TestShopifyRejectionDeletesTheBusinessCentralOrder(t *testing.T) {
	f, shop, bc := newBusinessCentralFixture(t)
	shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "192.80", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if bc.Orders() != 0 {
		t.Fatal("the Business Central order was not deleted after Shopify rejected the note")
	}
}

// newOdooFixture runs the shopify-store-orders-to-odoo recipe against the
// fake Shopify store and the fake Odoo database.
func newOdooFixture(t *testing.T) (*fixture, *shoptest.Shop, *odootest.Odoo) {
	f, shop, od, _ := newOdooFixtures(t)
	return f, shop, od
}

// newOdooFixtures also returns a fixture for the recipe on Odoo's cancelled
// orders, on the same database and systems.
func newOdooFixtures(t *testing.T) (*fixture, *shoptest.Shop, *odootest.Odoo, func() *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	od := odootest.New("odoo-key")
	t.Cleanup(od.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test",
		"openbao://odoo-erp/api-key":    "odoo-key",
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		return strings.ReplaceAll(cfg, "https://acme.odoo.com", od.URL())
	}
	f := newFixtureFor(t, "shopify-store-orders-to-odoo", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", "7"); err != nil {
		t.Fatal(err)
	}
	cancelled := func() *fixture { return f.also("odoo-erp-cancelled-orders-to-shopify-note", secrets, rewrite) }
	return f, shop, od, cancelled
}

// The saga links each Odoo quotation to its Shopify order. When a person
// cancels it in Odoo, the Shopify order's note says so, once however often
// the cancelled order changes; a cancelled order Turgon never made ends its
// run without writing, and an order still open starts none.
func TestOdooCancelledOrderIsNotedOnShopify(t *testing.T) {
	f, shop, od, cancelled := newOdooFixtures(t)
	// Records settle a minute before they are read: stamp them earlier.
	clock := time.Now().Add(-10 * time.Minute)
	od.StartAt(1, func() time.Time { return clock })
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	o := od.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))
	sagaOrder := int64(o["id"].(float64))
	// Another order, made in Odoo by hand, also cancelled.
	other := shop.AddOrder(map[string]any{
		"name": "#1002", "email": "Ada@Example.com", "created_at": "2026-11-05T10:30:00-04:00",
		"subtotal_price": "100.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 1, "price": "100.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	byHand := int64(od.OrderByRef(fmt.Sprintf("SHOPIFY-%d", other))["id"].(float64))
	if _, err := f.pool.Exec(context.Background(), "DELETE FROM turgon_xref WHERE entity = 'SalesOrder' AND source_id = $1", fmt.Sprint(byHand)); err != nil {
		t.Fatal(err)
	}

	g := cancelled()
	// The event starts at its first poll (start: now): deployed before the
	// fake's clock began.
	seed := clock.Add(-time.Minute)
	g.now = func() time.Time { return seed }
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("open orders started %d run(s)", len(runs))
	}
	clock = clock.Add(time.Minute)
	od.SetState(byHand, "cancel")
	clock = clock.Add(time.Minute)
	od.SetState(sagaOrder, "cancel")
	runs := g.dispatch()
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	res, err, _ := g.run(runs[0])
	if err != nil || len(res.Writes) != 0 || !strings.Contains(res.Skipped, "without a cross-reference") {
		t.Fatalf("an order made by hand: %+v, %v", res, err)
	}
	res, err, _ = g.run(runs[1])
	if err != nil || len(res.Writes) != 1 || res.Writes[0].Status != writeguard.StatusCommitted {
		t.Fatalf("the saga's order: %+v, %v", res, err)
	}
	want := "ERP order " + o["name"].(string) + " cancelled in Odoo on " + clock.UTC().Format("2006-01-02")
	if got := shop.Order(id)["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	// Changed again once cancelled: a new event, whose write is a duplicate.
	clock = clock.Add(time.Minute)
	od.SetState(sagaOrder, "cancel")
	runs = g.dispatch()
	if len(runs) != 1 {
		t.Fatalf("after another change: %d runs", len(runs))
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 || res.Writes[0].Status != writeguard.StatusDuplicate {
		t.Fatalf("again: %+v, %v", res, err)
	}
}

// A shop order becomes an Odoo quotation at the shop's prices, and its
// number goes on the Shopify order. Odoo's dry run agrees with the shop's
// total, so the write waits only as a high-risk one.
func TestShopifyOrderBecomesOdooQuotation(t *testing.T) {
	f, shop, od := newOdooFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	_, err, pending := f.run(f.dispatch()[0], approve("04-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"amount_untaxed":420`) || pending[0].Request.RequireApproval {
		t.Fatalf("pending = %+v", pending)
	}
	o := od.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))
	if o == nil || o["amount_untaxed"] != 420.0 || o["partner_id"] != 7.0 || o["origin"] != fmt.Sprintf("Shopify SHOPIFY-%d", id) {
		t.Fatalf("Odoo quotation = %v", o)
	}
	if got := shop.Order(id)["note"]; got != "ERP order "+o["name"].(string) {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("odoo-erp", id)
}

// A line the shop sold without a price is priced by Odoo's list in the dry
// run; the totals differ, so a person is asked, with both amounts.
func TestOdooPricingDifferentFromTheShopAsksAPerson(t *testing.T) {
	f, shop, _ := newOdooFixture(t)
	shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "200.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})
	_, err, pending := f.run(f.dispatch()[0], approve("04-write"))
	if err != nil {
		t.Fatal(err)
	}
	want := "the target's dry run shows 235.00 at record.amount_untaxed, the source 200.00"
	if len(pending) != 1 || !slices.Contains(pending[0].Reasons, want) || !pending[0].Request.RequireApproval {
		t.Fatalf("pending = %+v", pending)
	}
}

func TestShopifyRejectionCancelsTheOdooQuotation(t *testing.T) {
	f, shop, od, cancelled := newOdooFixtures(t)
	clock := time.Now().Add(-10 * time.Minute)
	od.StartAt(1, func() time.Time { return clock })
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "100.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 1, "price": "100.00"}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if o := od.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id)); o == nil || o["state"] != "cancel" {
		t.Fatalf("the Odoo quotation was not cancelled after Shopify rejected the note: %v", o)
	}
	// The undo removed the quotation's link: its cancellation, which the
	// undo made, ends without writing to the Shopify order that refused.
	f.unlinked("odoo-erp")
	g := cancelled()
	seed := time.Now().Add(-time.Hour) // deployed before the order (start: now)
	g.now = func() time.Time { return seed }
	runs := g.dispatch()
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 0 || res.Skipped == "" {
		t.Fatalf("the undo's cancellation: %+v, %v", res, err)
	}
}

// newBusinessOneFixture runs the shopify-store-orders-to-business-one recipe
// against the fake Shopify store and the fake Service Layer.
func newBusinessOneFixture(t *testing.T) (*fixture, *shoptest.Shop, *b1test.B1) {
	f, shop, b1, _ := newBusinessOneFixtures(t)
	return f, shop, b1
}

// newBusinessOneFixtures also returns a fixture for the recipe on cancelled
// Business One orders, on the same database and systems.
func newBusinessOneFixtures(t *testing.T) (*fixture, *shoptest.Shop, *b1test.B1, func() *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	b1 := b1test.New("SBODEMOUS", "turgon", "s3cret")
	t.Cleanup(b1.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token":        "shpat_test",
		"openbao://business-one/service-layer": `{"CompanyDB": "SBODEMOUS", "UserName": "turgon", "Password": "s3cret"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		return strings.ReplaceAll(cfg, "https://b1.acme.internal:50000", b1.URL())
	}
	f := newFixtureFor(t, "shopify-store-orders-to-business-one", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", b1test.Maxi); err != nil {
		t.Fatal(err)
	}
	cancelled := func() *fixture { return f.also("business-one-cancelled-orders-to-shopify-note", secrets, rewrite) }
	return f, shop, b1, cancelled
}

// A shop order becomes a Business One sales order at the shop's prices, and
// its document number goes on the Shopify order.
func TestShopifyOrderBecomesBusinessOneOrder(t *testing.T) {
	f, shop, b1 := newBusinessOneFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "602.00", "currency": "eur", "line_items": []any{
			map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"},
			map[string]any{"sku": "M-2", "quantity": 1}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	o := b1.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))
	if o == nil || o["DocTotal"] != 602.0 || o["CardCode"] != b1test.Maxi || o["DocDueDate"] != "2026-11-05" {
		t.Fatalf("Business One order = %v", o)
	}
	if got := shop.Order(id)["note"]; got != fmt.Sprintf("ERP order %v", o["DocNum"]) {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("business-one", id)
}

func TestShopifyRejectionCancelsTheBusinessOneOrder(t *testing.T) {
	f, shop, b1 := newBusinessOneFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "182.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if o := b1.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id)); o == nil || o["Cancelled"] != "tYES" {
		t.Fatalf("the Business One order was not cancelled after Shopify rejected the note: %v", o)
	}
}

// newQuickBooksFixture runs the shopify-store-orders-to-quickbooks recipe
// against the fake Shopify store and the fake QuickBooks Online company,
// whose refresh token rotates on every use.
func newQuickBooksFixture(t *testing.T) (*fixture, *shoptest.Shop, *qbotest.QBO) {
	f, shop, q, _ := newQuickBooksFixtures(t)
	return f, shop, q
}

// newQuickBooksFixtures also returns a fixture for the recipe on deleted
// QuickBooks receipts, on the same database, systems and tokens.
func newQuickBooksFixtures(t *testing.T) (*fixture, *shoptest.Shop, *qbotest.QBO, func() *fixture) {
	t.Helper()
	f, shop, q, deleted, _ := newQuickBooksFixturesRW(t)
	return f, shop, q, deleted
}

// newQuickBooksFixturesRW also returns a fixture for any recipe on the
// same systems, with its spec edited by edit.
func newQuickBooksFixturesRW(t *testing.T) (*fixture, *shoptest.Shop, *qbotest.QBO, func() *fixture, func(string, func(*compiler.RuntimeSpec)) *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test",
		"openbao://quickbooks/oauth":    `{"clientId": "qb-app", "clientSecret": "s3cret", "refreshToken": "` + seed + `"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		cfg = strings.ReplaceAll(cfg, "https://oauth.platform.intuit.com", q.URL())
		return strings.ReplaceAll(cfg, "https://quickbooks.api.intuit.com", q.URL())
	}
	f := newFixtureFor(t, "shopify-store-orders-to-quickbooks", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", qbotest.Amy); err != nil {
		t.Fatal(err)
	}
	deleted := func() *fixture { return f.also("quickbooks-deleted-receipts-to-shopify-note", secrets, rewrite) }
	edited := func(recipe string, edit func(*compiler.RuntimeSpec)) *fixture {
		g := *f
		g.edit = edit
		g.rt, g.auditLog = g.runtime(recipe, secrets, false, nil, rewrite)
		return &g
	}
	return f, shop, q, deleted, edited
}

// The saga links each QuickBooks receipt to its Shopify order. When a
// person deletes it in QuickBooks, change data capture reports it and the
// Shopify order's note says so; a deleted receipt Turgon never linked ends
// its run without writing, and receipts only changed start none.
func TestQuickBooksDeletedReceiptIsNotedOnShopify(t *testing.T) {
	f, shop, q, deleted := newQuickBooksFixtures(t)
	// QuickBooks stamps changes to the second: each change here is later.
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	var ids []int64
	for _, name := range []string{"#1001", "#1002"} {
		id := shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "420.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
		})
		if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	sagaReceipt := q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", ids[0]))["Id"].(string)
	byHand := q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", ids[1]))["Id"].(string)
	// As if the second receipt had been made in QuickBooks by hand.
	if _, err := f.pool.Exec(context.Background(), "DELETE FROM turgon_xref WHERE entity = 'SalesOrder' AND system = 'quickbooks' AND source_id = $1", byHand); err != nil {
		t.Fatal(err)
	}

	g := deleted()
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("receipts only changed started %d run(s)", len(runs))
	}
	q.Delete(byHand)
	q.Delete(sagaReceipt)
	runs := g.dispatch()
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	res, err, _ := g.run(runs[0])
	if err != nil || len(res.Writes) != 0 || !strings.Contains(res.Skipped, "without a cross-reference") {
		t.Fatalf("a receipt made by hand: %+v, %v", res, err)
	}
	res, err, _ = g.run(runs[1])
	if err != nil || len(res.Writes) != 1 || res.Writes[0].Status != writeguard.StatusCommitted {
		t.Fatalf("the saga's receipt: %+v, %v", res, err)
	}
	want := "ERP order deleted in QuickBooks Online on " + clock.UTC().Format("2006-01-02")
	if got := shop.Order(ids[0])["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if again := g.dispatch(); len(again) != 0 {
		t.Fatalf("read again: %d runs", len(again))
	}
}

// A paid shop order becomes a QuickBooks sales receipt, and its document
// number goes on the Shopify order; the access token is refreshed once,
// with the rotated refresh token kept for the next.
func TestShopifyOrderBecomesQuickBooksReceipt(t *testing.T) {
	f, shop, q := newQuickBooksFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "655.00", "currency": "usd", "line_items": []any{
			map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"},
			map[string]any{"sku": "M-2", "quantity": 1, "price": "235.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	r := q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", id))
	if r == nil || r["TotalAmt"] != 655.0 || r["CustomerRef"].(map[string]any)["value"] != qbotest.Amy {
		t.Fatalf("QuickBooks receipt = %v", r)
	}
	if got := shop.Order(id)["note"]; got != "ERP order "+r["DocNumber"].(string) {
		t.Fatalf("Shopify note = %v", got)
	}
	if q.Refreshes != 1 || q.Spent != 0 {
		t.Fatalf("refreshes %d, spent %d", q.Refreshes, q.Spent)
	}
	f.linked("quickbooks", id)
}

func TestShopifyRejectionVoidsTheQuickBooksReceipt(t *testing.T) {
	f, shop, q := newQuickBooksFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1, "price": "235.00"}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if r := q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", id)); r == nil || r["TotalAmt"] != 0.0 || r["PrivateNote"] != "Voided" {
		t.Fatalf("the QuickBooks receipt was not voided after Shopify rejected the note: %v", r)
	}
	f.unlinked("quickbooks")
}

// newXeroFixture runs the shopify-store-orders-to-xero recipe against the
// fake Shopify store and the fake Xero organisation.
func newXeroFixture(t *testing.T) (*fixture, *shoptest.Shop, *xerotest.Xero) {
	f, shop, x, _ := newXeroFixtures(t)
	return f, shop, x
}

// newXeroFixtures also returns a fixture for the recipe on voided Xero
// invoices, on the same database and systems.
func newXeroFixtures(t *testing.T) (*fixture, *shoptest.Shop, *xerotest.Xero, func() *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	x, seed := xerotest.New("xero-app", "s3cret")
	t.Cleanup(x.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test",
		"openbao://xero/oauth":          `{"clientId": "xero-app", "clientSecret": "s3cret", "refreshToken": "` + seed + `"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		cfg = strings.ReplaceAll(cfg, "https://identity.xero.com", x.URL())
		return strings.ReplaceAll(cfg, "https://api.xero.com", x.URL())
	}
	f := newFixtureFor(t, "shopify-store-orders-to-xero", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", xerotest.Lovelace); err != nil {
		t.Fatal(err)
	}
	voided := func() *fixture { return f.also("xero-voided-invoices-to-shopify-note", secrets, rewrite) }
	return f, shop, x, voided
}

// The saga links each Xero invoice to its Shopify order. When a person
// voids it in Xero, the Shopify order's note says so. An invoice made in
// Xero by hand, and one the saga's own undo voided (its link removed), end
// their runs without writing; invoices only changed start none.
func TestXeroVoidedInvoiceIsNotedOnShopify(t *testing.T) {
	f, shop, x, voided := newXeroFixtures(t)
	order := func(name, total string) int64 {
		return shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": total, "currency": "usd", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1, "price": total}},
		})
	}
	invoice := func(id int64) map[string]any { return x.InvoiceByReference(fmt.Sprintf("Shopify SHOPIFY-%d", id)) }
	var ids []int64
	for _, name := range []string{"#1001", "#1002"} {
		ids = append(ids, order(name, "235.00"))
		if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
			t.Fatal(err)
		}
	}
	byHand := invoice(ids[1])["InvoiceID"].(string)
	if _, err := f.pool.Exec(context.Background(), "DELETE FROM turgon_xref WHERE entity = 'SalesOrder' AND system = 'xero' AND source_id = $1", byHand); err != nil {
		t.Fatal(err)
	}
	undone := order("#1003", "235.00")
	shop.FailUpdates = true
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); errType(err) != ErrTypeInvalid {
		t.Fatalf("the saga's undo: %v", err)
	}
	shop.FailUpdates = false

	g := voided()
	seed := time.Now().Add(-time.Hour) // deployed before the invoices (start: now)
	g.now = func() time.Time { return seed }
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != invoice(undone)["InvoiceID"] {
		t.Fatalf("before a person voids any: %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 0 || !strings.Contains(res.Skipped, "without a cross-reference") {
		t.Fatalf("the invoice the saga's undo voided: %+v, %v", res, err)
	}
	x.Void(byHand)
	sagaInvoice := invoice(ids[0])
	if !x.Void(sagaInvoice["InvoiceID"].(string)) {
		t.Fatal("void")
	}
	runs = g.dispatch()
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	var wrote int
	for _, in := range runs {
		res, err, _ := g.run(in)
		if err != nil {
			t.Fatal(err)
		}
		wrote += len(res.Writes)
		if in.Event.ID == byHand && (len(res.Writes) != 0 || !strings.Contains(res.Skipped, "without a cross-reference")) {
			t.Fatalf("an invoice made by hand: %+v", res)
		}
	}
	if wrote != 1 {
		t.Fatalf("%d writes", wrote)
	}
	want := "ERP invoice " + sagaInvoice["InvoiceNumber"].(string) + " voided in Xero on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(ids[0])["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if again := g.dispatch(); len(again) != 0 {
		t.Fatalf("read again: %d runs", len(again))
	}
}

// A paid shop order becomes an authorised Xero invoice, and its invoice
// number goes on the Shopify order.
func TestShopifyOrderBecomesXeroInvoice(t *testing.T) {
	f, shop, x := newXeroFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	inv := x.InvoiceByReference(fmt.Sprintf("Shopify SHOPIFY-%d", id))
	if inv == nil || inv["Total"] != 420.0 || inv["Status"] != "AUTHORISED" || inv["Contact"].(map[string]any)["ContactID"] != xerotest.Lovelace {
		t.Fatalf("Xero invoice = %v", inv)
	}
	if got := shop.Order(id)["note"]; got != "ERP order "+inv["InvoiceNumber"].(string) {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("xero", id)
}

func TestShopifyRejectionVoidsTheXeroInvoice(t *testing.T) {
	f, shop, x := newXeroFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1, "price": "235.00"}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if inv := x.InvoiceByReference(fmt.Sprintf("Shopify SHOPIFY-%d", id)); inv == nil || inv["Status"] != "VOIDED" {
		t.Fatalf("the Xero invoice was not voided after Shopify rejected the note: %v", inv)
	}
}

// newExactFixture runs the shopify-store-orders-to-exact-online recipe
// against the fake Shopify store and the fake Exact Online division.
func newExactFixture(t *testing.T) (*fixture, *shoptest.Shop, *exacttest.Exact) {
	f, shop, x, _ := newExactFixtures(t)
	return f, shop, x
}

// newExactFixtures also returns a fixture for the recipe on Exact's deleted
// orders, on the same database and systems.
func newExactFixtures(t *testing.T) (*fixture, *shoptest.Shop, *exacttest.Exact, func() *fixture) {
	t.Helper()
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	x, seed := exacttest.New("exact-app", "s3cret")
	t.Cleanup(x.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test",
		"openbao://exact-online/oauth":  `{"clientId": "exact-app", "clientSecret": "s3cret", "refreshToken": "` + seed + `"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		return strings.ReplaceAll(cfg, "https://start.exactonline.nl", x.URL())
	}
	f := newFixtureFor(t, "shopify-store-orders-to-exact-online", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", exacttest.Lovelace); err != nil {
		t.Fatal(err)
	}
	deleted := func() *fixture { return f.also("exact-online-deleted-orders-to-shopify-note", secrets, rewrite) }
	return f, shop, x, deleted
}

// The saga links each Exact order to its Shopify order. When a person
// deletes that order in Exact, the Shopify order's note says so; a deleted
// order Turgon never made (nor linked) ends its run without writing.
func TestExactDeletedOrderIsNotedOnShopify(t *testing.T) {
	f, shop, x, deleted := newExactFixtures(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-09T09:30:00+01:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	o := x.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))
	master, found, err := f.store.Xref(context.Background(), "SalesOrder", "exact-online", o["OrderID"].(string))
	if err != nil || !found || master != fmt.Sprint(id) {
		t.Fatalf("link of the Exact order: %q %v %v", master, found, err)
	}

	x.Deleted(exacttest.EntitySalesOrderHeader, "0d9c8b7a-1111-4e3a-8b2c-6f1e0d9c8b7a") // made by hand
	x.Deleted(exacttest.EntityAccount, exacttest.Hopper)
	x.Remove(o["OrderID"].(string))
	g := deleted()
	runs := g.dispatch()
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	res, err, _ := g.run(runs[0])
	if err != nil || len(res.Writes) != 0 || !strings.Contains(res.Skipped, "without a cross-reference") {
		t.Fatalf("an order made by hand: %+v, %v", res, err)
	}
	res, err, _ = g.run(runs[1])
	if err != nil || len(res.Writes) != 1 || res.Writes[0].Status != writeguard.StatusCommitted {
		t.Fatalf("the saga's order: %+v, %v", res, err)
	}
	want := "ERP order deleted in Exact Online on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(id)["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if again := g.dispatch(); len(again) != 0 {
		t.Fatalf("read again: %d runs", len(again))
	}
}

// A paid shop order becomes an Exact Online sales order at the shop's
// prices, and its order number goes on the Shopify order.
func TestShopifyOrderBecomesExactSalesOrder(t *testing.T) {
	f, shop, x := newExactFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-09T09:30:00+01:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	o := x.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))
	if o == nil || o["AmountDC"] != 420.0 || o["OrderedBy"] != exacttest.Lovelace {
		t.Fatalf("Exact order = %v", o)
	}
	if got := shop.Order(id)["note"]; got != fmt.Sprintf("ERP order %v", o["OrderNumber"]) {
		t.Fatalf("Shopify note = %v", got)
	}
	f.linked("exact-online", id)
}

func TestShopifyRejectionDeletesTheExactSalesOrder(t *testing.T) {
	f, shop, x := newExactFixture(t)
	shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-09T09:30:00+01:00",
		"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1, "price": "235.00"}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if x.Orders() != 0 || x.Requests["DELETE salesorder/SalesOrders"] != 1 {
		t.Fatalf("the Exact order was not deleted after Shopify rejected the note: %d orders", x.Orders())
	}
	f.unlinked("exact-online")
}

func hubspotDeal(email, amount string) map[string]string {
	return map[string]string{"dealname": "Lovelace rollout", "customer_email": email, "amount": amount,
		"deal_currency_code": "eur", "dealstage": "closedwon", "closedate": "2026-09-24T15:00:00.000Z"}
}

func TestHubSpotWonDealBecomesERPOrderAndIsLinkedBack(t *testing.T) {
	f, hs := newHubSpotFixture(t)
	id := hs.AddDeal(hubspotDeal("Ada@Lovelace-GmbH.example", "1500.50"))
	open := hs.AddDeal(map[string]string{"dealname": "Turing pilot", "dealstage": "qualifiedtobuy", "customer_email": "alan@turing.example"})
	runs := f.dispatch()
	if len(runs) != 1 || connector.RecordID(runs[0].Event.ID) != id {
		t.Fatalf("runs = %+v", runs)
	}
	res, err, pending := f.run(runs[0], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	// The sales order waited for approval; the deal update did not.
	if len(res.Writes) != 2 || res.Writes[1].Status != writeguard.StatusCommitted || len(pending) != 1 || pending[0].Step != "03-write" {
		t.Fatalf("writes = %+v, pending = %+v", res.Writes, pending)
	}
	if f.orders(`external_id = 'HUBSPOT-`+id+`' AND customer_id = 'C-100' AND net_value = 1500.50 AND currency = 'EUR'
		AND order_date = '2026-09-24'`) != 1 {
		t.Fatal("ERP order missing or mis-mapped")
	}
	var erpID int64
	_ = f.pool.QueryRow(context.Background(), "SELECT id FROM "+f.schema+"_erp.sales_orders").Scan(&erpID)
	if got := hs.Deal(id)["erp_order_number"]; got != fmt.Sprint(erpID) {
		t.Fatalf("deal erp_order_number = %q, want %d", got, erpID)
	}
	log := f.auditLog.String()
	if !strings.Contains(log, `"action":"xref.matched"`) || !strings.Contains(log, `"previous":{"properties.erp_order_number":null}`) {
		t.Fatalf("match or write-back not audited:\n%s", log)
	}
	// The update changed the deal, but a linked deal is no longer searched,
	// so it does not start a second run. A deal won later does.
	if again := f.dispatch(); len(again) != 0 {
		t.Fatalf("re-dispatched %+v", again)
	}
	hs.SetStage(open, "closedwon")
	if later := f.dispatch(); len(later) != 1 || connector.RecordID(later[0].Event.ID) != open {
		t.Fatalf("later = %+v", later)
	}
}

func TestHubSpotRejectionCancelsTheERPOrder(t *testing.T) {
	f, hs := newHubSpotFixture(t)
	id := hs.AddDeal(hubspotDeal("ada@lovelace-gmbh.example", "99"))
	hs.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("03-write"))
	if errType(err) != ErrTypeInvalid || !strings.Contains(err.Error(), "read-only in this portal") {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if f.orders(`external_id = 'HUBSPOT-`+id+`' AND status = 'cancelled'`) != 1 {
		t.Fatal("ERP order was not cancelled after HubSpot rejected the update")
	}
	if _, ok := hs.Deal(id)["erp_order_number"]; ok {
		t.Fatal("deal changed")
	}
}

// A buyer nobody knows stops the run for a steward before anything is
// written, and the deal stays in the search for won deals.
func TestHubSpotUnknownBuyerWaitsForASteward(t *testing.T) {
	f, hs := newHubSpotFixture(t)
	hs.AddDeal(hubspotDeal("someone@elsewhere.example", "10"))
	_, err, _ := f.run(f.dispatch()[0])
	if errType(err) != ErrTypeUnresolved || f.orders("true") != 0 {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
}

// The shop sold the order for less than SAP prices it: the approver is
// told both totals, and the commit insists on the approval.
func TestS4PricingTheOrderDifferentlyAsksAPerson(t *testing.T) {
	f, shop, s4, _ := newS4Fixture(t)
	shop.AddOrder(map[string]any{
		"name": "#1002", "email": "Ada@Example.com", "created_at": "2026-09-24T10:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 3}},
	})
	evs := f.dispatch()
	if len(evs) != 2 {
		t.Fatalf("events %v", evs)
	}
	_, err, pending := f.run(evs[1], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	want := "the target's dry run shows 705.00 at record.TotalNetAmount, the source 420.00"
	if len(pending) != 1 || !slices.Contains(pending[0].Reasons, want) || !pending[0].Request.RequireApproval {
		t.Fatalf("pending = %+v", pending)
	}
	if len(s4.Orders()) != 1 {
		t.Fatalf("S/4 orders %v", s4.Orders())
	}
	// The order the shop and SAP agree on asks only for its usual approval.
	_, err, pending = f.run(evs[0], approve("03-write"))
	if err != nil || len(pending) != 1 || slices.Contains(pending[0].Reasons, want) || pending[0].Request.RequireApproval {
		t.Fatalf("agreeing order: %v %+v", err, pending)
	}
}

// A shop line that carries its price reaches SAP as a manual price
// condition: SAP keeps the shop's price, and the totals agree.
func TestShopPricesReachS4(t *testing.T) {
	f, shop, s4, _ := newS4Fixture(t)
	shop.AddOrder(map[string]any{
		"name": "#1003", "email": "Ada@Example.com", "created_at": "2026-09-24T11:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 3, "price": "140.00"}},
	})
	evs := f.dispatch()
	_, err, pending := f.run(evs[len(evs)-1], approve("03-write"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Request.RequireApproval || !strings.Contains(string(pending[0].Preview), `"TotalNetAmount":"420.00"`) {
		t.Fatalf("pending %+v", pending)
	}
	o := s4.Order(s4.Orders()[0])
	item := o["to_Item"].([]any)[0].(map[string]any)
	if o["TotalNetAmount"] != "420.00" || item["NetAmount"] != "420.00" {
		t.Fatalf("S/4 order %v", o)
	}
}

// A shop line's unit price reaches NetSuite as the line's rate, so the
// order keeps the shop's total instead of NetSuite's base prices.
func TestShopPricesReachNetSuite(t *testing.T) {
	f, shop, ns, _ := newNetSuiteFixture(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1002", "email": "Ada@Example.com", "created_at": "2026-09-24T10:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 3, "price": "140.00"}},
	})
	evs := f.dispatch()
	if _, err, _ := f.run(evs[len(evs)-1], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	o := ns.OrderByExternalID(fmt.Sprintf("SHOPIFY-%d", id))
	if o == nil || o["total"] != 420.0 {
		t.Fatalf("NetSuite order = %v", o)
	}
}
