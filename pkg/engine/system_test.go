package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/metrics"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// asSlot edits a recipe's spec as a blueprint would compile it with the
// endpoint filling a slot: the endpoint is renamed to the slot, and the
// system its records are linked by stays the connection's name
// (TestBlueprintNamesSystemsByConnection checks the compiler does that).
func asSlot(connection, slot string) func(*compiler.RuntimeSpec) {
	return func(spec *compiler.RuntimeSpec) {
		for i := range spec.Spec.Connectors {
			if c := &spec.Spec.Connectors[i]; c.Endpoint == connection {
				c.Endpoint = slot
			}
		}
		for i := range spec.Spec.Workflows {
			wf := &spec.Spec.Workflows[i]
			if wf.Trigger.Endpoint == connection {
				wf.Trigger.Endpoint, wf.Trigger.System = slot, connection
			}
			for _, st := range wf.Steps {
				if w := st.Write; w != nil && w.Endpoint == connection {
					w.Endpoint, w.System = slot, connection
				}
			}
		}
	}
}

// A saga in a stack writes to QuickBooks through the erp slot, and the
// deletion recipe on its own reads QuickBooks by its connection. The link
// is kept by the connection's name, so the deletion resolves back.
func TestSlotLinksResolveByConnection(t *testing.T) {
	_, shop, q, deleted, edited := newQuickBooksFixturesRW(t)
	f := edited("shopify-store-orders-to-quickbooks", asSlot("quickbooks", "erp"))
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	f.linked("quickbooks", id)
	f.unlinked("erp")

	g := deleted()
	g.dispatch()
	q.Delete(q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", id))["Id"].(string))
	runs := g.dispatch()
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	res, err, _ := g.run(runs[0])
	if err != nil || len(res.Writes) != 1 || res.Writes[0].Status != writeguard.StatusCommitted {
		t.Fatalf("deleted receipt: %+v, %v", res, err)
	}
	if got, _ := shop.Order(id)["note"].(string); !strings.HasPrefix(got, "ERP order deleted in QuickBooks Online") {
		t.Fatalf("Shopify note = %q", got)
	}
}

// Links made before systems were named by connection are kept under the
// slot's name. A resolve that misses under the connection's name reads
// the slot's, and moves the link (with its attributes) to the connection.
func TestEndpointLinksMoveToTheConnection(t *testing.T) {
	f, shop, q, _, edited := newQuickBooksFixturesRW(t)
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	// As a stack linked it before: under the slot's name, with attributes.
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE turgon_xref SET system = 'erp', attributes = '{"exact:doc":"x"}' WHERE entity = 'SalesOrder' AND system = 'quickbooks'`); err != nil {
		t.Fatal(err)
	}

	g := edited("quickbooks-deleted-receipts-to-shopify-note", asSlot("quickbooks", "erp"))
	g.dispatch()
	q.Delete(q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", id))["Id"].(string))
	runs := g.dispatch()
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("deleted receipt: %+v, %v", res, err)
	}
	f.linked("quickbooks", id)
	f.unlinked("erp")
	var attrs string
	if err := f.pool.QueryRow(ctx, `SELECT attributes->>'exact:doc' FROM turgon_xref WHERE entity = 'SalesOrder' AND system = 'quickbooks'`).Scan(&attrs); err != nil || attrs != "x" {
		t.Fatalf("moved link's attributes: %q, %v", attrs, err)
	}
}

// A link the store took, though its activity then failed (its answer
// lost), is removed when the saga undoes the write, so a later event about
// the undone record does not resolve back.
func TestUndoRemovesALinkWhoseActivityFailed(t *testing.T) {
	f, shop, q, _, _ := newQuickBooksFixturesRW(t)
	f.mock = func(env *testsuite.TestWorkflowEnvironment) {
		env.OnActivity(f.rt.Activities.LinkWrite, mock.Anything, mock.Anything).Return(func(ctx context.Context, in LinkInput) error {
			if err := f.rt.Activities.LinkWrite(ctx, in); err != nil {
				return err
			}
			return temporal.NewNonRetryableApplicationError("the link's answer was lost", ErrTypeInvalid, nil)
		})
	}
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1, "price": "235.00"}},
	})
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeInvalid {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if r := q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", id)); r == nil || r["PrivateNote"] != "Voided" {
		t.Fatalf("the receipt was not voided: %v", r)
	}
	f.unlinked("quickbooks")
}

// A receipt deleted where change data capture no longer shows it (more
// than 30 days back, or behind 1000 later changes) is found by the sweep:
// the receipts Turgon linked are looked up, and one gone two rounds running
// starts the deletion recipe as change data capture would have. A deletion
// change data capture reports, even after the sweep first found it gone,
// is started by its own event, with the time it happened, and never again
// by the sweep; a receipt started either way is not asked about again.
func TestSweepFindsDeletionsChangeDataCaptureCannotShow(t *testing.T) {
	f, shop, q, deleted, _ := newQuickBooksFixturesRW(t)
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	var orders []int64
	for _, name := range []string{"#1001", "#1002", "#1003"} {
		id := shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "420.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
		})
		if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
			t.Fatal(err)
		}
		orders = append(orders, id)
	}
	receipt := func(order int64) string { return q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", order))["Id"].(string) }
	old, read, late := receipt(orders[0]), receipt(orders[1]), receipt(orders[2])

	g := deleted()
	g.sweeps = true
	at := time.Now()
	g.now = func() time.Time { return at }
	round := func(n int) []RunInput {
		t.Helper()
		at = at.Add(7 * time.Hour)
		return g.dispatch()
	}
	q.Delete(old)
	q.Forget(old) // its deletion is beyond change data capture
	// Deleted just now: change data capture holds it back for its settle.
	q.StartAt(2001, time.Now)
	q.Delete(late)
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("first round: %+v (a receipt found gone once waits for the next round)", runs)
	}
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("swept again before its period: %d runs", len(runs))
	}
	// Change data capture now reports the late deletion, as it happened.
	happened := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	q.Restamp(late, happened)
	q.StartAt(3001, func() time.Time { return happened.Add(time.Second) })
	q.Delete(read)
	runs := round(2)
	byID := map[string]RunInput{}
	for _, in := range runs {
		byID[in.Event.ID] = in
	}
	if len(runs) != 3 || byID[old].Event.ID == "" || byID[read].Event.ID == "" || byID[late].Event.ID == "" {
		t.Fatalf("second round: %+v", runs)
	}
	if !strings.Contains(string(byID[late].Event.Payload), happened.UTC().Format("2006-01-02T15:04:05")) {
		t.Fatalf("the late deletion was started by the sweep, not by its own event: %s", byID[late].Event.Payload)
	}
	if res, err, _ := g.run(byID[old]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept deletion: %+v, %v", res, err)
	}
	want := "ERP order deleted in QuickBooks Online on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(orders[0])["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	// Every receipt was started once: nothing is asked or started again,
	// whatever became of those runs (one a person rejects stays rejected).
	asked := q.Requests["GET query ids"]
	if runs := round(3); len(runs) != 0 || q.Requests["GET query ids"] != asked {
		t.Fatalf("third round: %d runs, %d queries", len(runs), q.Requests["GET query ids"]-asked)
	}
}

// A sweep spreads over passes, a few batches each, so a large one never
// holds up other events; a failed one is tried again after a while, from
// where it stopped, not on every pass from the start.
func TestSweepPacesItselfAndBacksOff(t *testing.T) {
	f, _, q, deleted, _ := newQuickBooksFixturesRW(t)
	ctx := context.Background()
	for i := 0; i < 2500; i++ { // 25 batches of 100
		if err := f.store.PutXref(ctx, "SalesOrder", "quickbooks", fmt.Sprintf("%06d", i), "1"); err != nil {
			t.Fatal(err)
		}
	}
	g := deleted()
	g.sweeps = true
	at := time.Now()
	g.now = func() time.Time { return at }
	queries := func() int { return q.Requests["GET query ids"] }
	g.dispatch()
	if n := queries(); n != sweepBatchesPerPass {
		t.Fatalf("first pass: %d queries, want %d", n, sweepBatchesPerPass)
	}
	g.dispatch()
	g.dispatch() // the round ends here: 25 batches
	if n := queries(); n != 25 {
		t.Fatalf("three passes: %d queries, want 25", n)
	}
	g.dispatch()
	if n := queries(); n != 25 {
		t.Fatalf("a pass before the next round: %d queries", n)
	}

	// The next round fails on its second batch (QuickBooks refuses), and is
	// tried again only after sweepRetry, from that batch.
	at = at.Add(7 * time.Hour)
	q.FailQueriesAfter(1)
	if _, err := g.tryDispatch(); err == nil || !strings.Contains(err.Error(), "#sweep") {
		t.Fatalf("failing pass: %v", err)
	}
	if n := queries(); n != 27 {
		t.Fatalf("failing pass: %d queries, want 27", n)
	}
	g.dispatch()
	if n := queries(); n != 27 {
		t.Fatalf("a pass right after a failure asked again: %d queries", n)
	}
	if sts, err := f.store.SweepStatuses(ctx); err != nil || len(sts) != 1 || !strings.Contains(sts[0].Error, "HTTP 400") || !sts[0].InRound {
		t.Fatalf("the failed pass's status: %+v %v", sts, err)
	}
	q.FailQueriesAfter(-1)
	at = at.Add(sweepRetry)
	g.dispatch()
	if n := queries(); n != 37 {
		t.Fatalf("retry: %d queries, want 37 (from the failed batch on)", n)
	}
	if sts, _ := f.store.SweepStatuses(ctx); sts[0].Error != "" {
		t.Fatalf("a pass that worked kept the error: %+v", sts[0])
	}
}

// An Exact order deleted where the sync API no longer lists the deletion
// is found by the sweep, and its Shopify order says so.
func TestSweepFindsExactDeletionsTheSyncAPINoLongerLists(t *testing.T) {
	f, shop, x, deleted := newExactFixtures(t)
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-09T09:30:00+01:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	order := x.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))["OrderID"].(string)
	g := deleted()
	g.sweeps = true
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("an order that exists started %d run(s)", len(runs))
	}
	x.Remove(order)
	x.Purge(order)
	at := time.Now().Add(7 * time.Hour)
	g.now = func() time.Time { return at }
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("found gone once: %d runs", len(runs))
	}
	at = at.Add(7 * time.Hour)
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != order {
		t.Fatalf("runs = %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept deletion: %+v, %v", res, err)
	}
	want := "ERP order deleted in Exact Online on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(id)["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
}

// An Odoo order deleted before the cancellation search read it is found
// by the sweep; its note has no number left to give.
func TestSweepFindsOdooOrdersDeletedUnseen(t *testing.T) {
	f, shop, od, cancelled := newOdooFixtures(t)
	clock := time.Now().Add(-10 * time.Minute)
	od.StartAt(1, func() time.Time { return clock })
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
		t.Fatal(err)
	}
	order := int64(od.OrderByRef(fmt.Sprintf("SHOPIFY-%d", id))["id"].(float64))
	g := cancelled()
	g.sweeps = true
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("an open order started %d run(s)", len(runs))
	}
	od.SetState(order, "cancel")
	if !od.Unlink(order) {
		t.Fatal("unlink")
	}
	at := time.Now().Add(7 * time.Hour)
	g.now = func() time.Time { return at }
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("found gone once: %d runs", len(runs))
	}
	at = at.Add(7 * time.Hour)
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != fmt.Sprint(order) {
		t.Fatalf("runs = %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept deletion: %+v, %v", res, err)
	}
	want := "ERP order cancelled in Odoo on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(id)["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
}

// A saga removes a write's link before undoing it, so nothing sees the
// record gone while its link still leads back. When the undo fails, the
// write stands, and its link is made again.
func TestFailedUndoKeepsTheLink(t *testing.T) {
	f, shop, q, _, _ := newQuickBooksFixturesRW(t)
	f.mock = func(env *testsuite.TestWorkflowEnvironment) {
		env.OnActivity(f.rt.Activities.Compensate, mock.Anything, mock.Anything).Return(
			temporal.NewNonRetryableApplicationError("QuickBooks refused the void", ErrTypeInvalid, nil))
	}
	id := shop.AddOrder(map[string]any{
		"name": "#1001", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "usd", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1, "price": "235.00"}},
	})
	shop.FailUpdates = true
	_, err, _ := f.run(f.dispatch()[0], approve("04-write"))
	if errType(err) != ErrTypeCompensationFailed {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if r := q.ReceiptByDocNumber(fmt.Sprintf("SHOP%d", id)); r == nil || r["PrivateNote"] == "Voided" {
		t.Fatalf("the receipt should stand: %v", r)
	}
	f.linked("quickbooks", id)
}

// Business Central's API lists no deletions: the sweep finds them. An
// order deleted in Business Central, gone two rounds running, is noted on
// its Shopify order; one posted as an invoice is deleted too, but that is
// no deletion, and starts nothing; one that still exists starts nothing.
func TestBusinessCentralDeletedOrderIsSwept(t *testing.T) {
	f, shop, bc, deleted := newBusinessCentralFixtures(t)
	var orders []int64
	for _, name := range []string{"#1001", "#1002", "#1003"} {
		id := shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 1, "price": "420.00"}},
		})
		if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err != nil {
			t.Fatal(err)
		}
		orders = append(orders, id)
	}
	bcOrder := func(i int) string { return bc.OrderByExternal(fmt.Sprintf("SHOPIFY-%d", orders[i]))["id"].(string) }
	gone, posted := bcOrder(0), bcOrder(1)
	if !bc.Remove(gone) || bc.Post(posted) == "" {
		t.Fatal("remove or post")
	}

	g := deleted()
	g.sweeps = true
	at := time.Now()
	g.now = func() time.Time { return at }
	// Prometheus's counters are process-wide: measure from here.
	wf := "business-central-deleted-orders-to-shopify-note"
	passes0 := testutil.ToFloat64(metrics.SweepPasses.WithLabelValues(wf, "ok"))
	records0 := map[string]float64{}
	for _, kind := range []string{"asked", "found", "started", "skipped"} {
		records0[kind] = testutil.ToFloat64(metrics.SweepRecords.WithLabelValues(wf, kind))
	}
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("first round: %d runs (an order found gone once waits)", len(runs))
	}
	at = at.Add(7 * time.Hour)
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != gone {
		t.Fatalf("second round: %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept deletion: %+v, %v", res, err)
	}
	want := "ERP order deleted in Business Central on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(orders[0])["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if got := shop.Order(orders[1])["note"]; !strings.HasPrefix(fmt.Sprint(got), "ERP order ") || strings.Contains(fmt.Sprint(got), "deleted") {
		t.Fatalf("the posted order's note changed: %v", got)
	}
	sts, err := f.store.SweepStatuses(context.Background())
	if err != nil || len(sts) != 1 || sts[0].Started != 1 || sts[0].Skipped != 1 || sts[0].Pending != 0 {
		t.Fatalf("status: %+v %v (the deleted order started, the posted one skipped)", sts, err)
	}
	at = at.Add(7 * time.Hour)
	asked := bc.Requests["GET salesOrders"]
	if runs := g.dispatch(); len(runs) != 0 || bc.Requests["GET salesOrders"] != asked+1 {
		t.Fatalf("third round: %d runs, %d queries (only the order that exists is asked about)", len(runs), bc.Requests["GET salesOrders"]-asked)
	}
	// The console's history: three passes today, which asked about 3, 2
	// and 1 orders; the deleted one found once, then started; the posted
	// one skipped.
	sts, _ = f.store.SweepStatuses(context.Background())
	if h := sts[0].History; len(h) != 1 || h[0].Passes != 3 || h[0].Asked != 6 || h[0].Found != 1 || h[0].Started != 1 || h[0].Skipped != 1 || h[0].Errors != 0 {
		t.Fatalf("history: %+v", h)
	}
	// And Prometheus's: three passes that worked, the records they handled,
	// none pending, a round just ended, due every 6 hours.
	if n := testutil.ToFloat64(metrics.SweepPasses.WithLabelValues(wf, "ok")) - passes0; n != 3 {
		t.Fatalf("passes: %v", n)
	}
	for kind, want := range map[string]float64{"asked": 6, "found": 1, "started": 1, "skipped": 1} {
		if n := testutil.ToFloat64(metrics.SweepRecords.WithLabelValues(wf, kind)) - records0[kind]; n != want {
			t.Fatalf("%s: %v, want %v", kind, n, want)
		}
	}
	if p, last, every := testutil.ToFloat64(metrics.SweepPending.WithLabelValues(wf)), testutil.ToFloat64(metrics.SweepLastRound.WithLabelValues(wf)),
		testutil.ToFloat64(metrics.SweepEvery.WithLabelValues(wf)); p != 0 || time.Since(time.Unix(int64(last), 0)) > time.Minute || every != 6*3600 {
		t.Fatalf("pending %v, last round %v, every %v", p, last, every)
	}
}

// A NetSuite order closed or cancelled is read with SuiteQL and noted on
// its Shopify order; one deleted is found by the sweep, gone two rounds
// running. An order closed and then deleted is noted once, as closed; one
// that is still open starts nothing.
func TestNetSuiteClosedOrDeletedOrderIsNotedOnShopify(t *testing.T) {
	f, shop, ns, first, closed, _ := newNetSuiteFixtures(t)
	// The events settle a minute: NetSuite stamps the orders two minutes
	// back, so a poll now reads them.
	ns.StartAt(5000, func() time.Time { return time.Now().Add(-2 * time.Minute) })
	orders := []int64{first}
	for _, name := range []string{"#1002", "#1003", "#1004"} {
		orders = append(orders, shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
		}))
	}
	made := f.dispatch()
	if len(made) != len(orders) {
		t.Fatalf("%d runs for %d orders", len(made), len(orders))
	}
	for _, in := range made {
		if _, err, _ := f.run(in, approve("04-write")); err != nil {
			t.Fatal(err)
		}
	}
	nsOrder := func(i int) string { return ns.OrderByExternalID(fmt.Sprintf("SHOPIFY-%d", orders[i]))["id"].(string) }
	closedID, cancelledID, deletedID, openID := nsOrder(0), nsOrder(1), nsOrder(2), nsOrder(3)
	if !ns.CloseOrder(closedID, false) || !ns.CloseOrder(cancelledID, true) || !ns.Remove(deletedID) {
		t.Fatal("close, cancel or remove")
	}

	g := closed()
	g.sweeps = true
	// The event starts at its first poll (start: now): a few minutes
	// back, before the orders were closed.
	at := time.Now().Add(-5 * time.Minute)
	g.now = func() time.Time { return at }
	runs := g.dispatch()
	if len(runs) != 2 || runs[0].Event.ID != closedID || runs[1].Event.ID != cancelledID {
		t.Fatalf("first pass: %+v (the closed and the cancelled order; the deleted one waits)", runs)
	}
	today := time.Now().UTC().Format("2006-01-02")
	for i, want := range []string{"ERP order SO" + closedID + " closed in NetSuite on " + today, "ERP order SO" + cancelledID + " cancelled in NetSuite on " + today} {
		if res, err, _ := g.run(runs[i]); err != nil || len(res.Writes) != 1 {
			t.Fatalf("run %d: %+v, %v", i, res, err)
		}
		if got := shop.Order(orders[i])["note"]; got != want {
			t.Fatalf("Shopify note = %v, want %q", got, want)
		}
	}

	// The closed order is deleted too: it was started by its own event,
	// and the sweep no longer asks about it.
	ns.Remove(closedID)
	at = at.Add(7 * time.Hour)
	runs = g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != deletedID {
		t.Fatalf("second round: %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept deletion: %+v, %v", res, err)
	}
	if got, want := shop.Order(orders[2])["note"], "ERP order deleted in NetSuite on "+today; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if got := shop.Order(orders[3])["note"]; got != "ERP order "+openID {
		t.Fatalf("the open order's note changed: %v", got)
	}
	at = at.Add(7 * time.Hour)
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("third round: %+v", runs)
	}
	sts, err := f.store.SweepStatuses(context.Background())
	if err != nil || len(sts) != 1 || sts[0].Started != 3 || sts[0].Pending != 0 {
		t.Fatalf("status: %+v %v", sts, err)
	}
}

// Business One keeps every order and lists no changes by time: a sweep asks
// which linked orders are still not cancelled. One cancelled, and still so
// at the next round, is noted on its Shopify order; one still open starts
// nothing; the saga's own undo, which cancels its order, is never swept.
func TestBusinessOneCancelledOrderIsSwept(t *testing.T) {
	f, shop, b1, cancelled := newBusinessOneFixtures(t)
	var orders []int64
	for _, name := range []string{"#1001", "#1002"} {
		orders = append(orders, shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
		}))
	}
	made := f.dispatch()
	if len(made) != 2 {
		t.Fatalf("%d runs", len(made))
	}
	for _, in := range made {
		if _, err, _ := f.run(in, approve("04-write")); err != nil {
			t.Fatal(err)
		}
	}
	// A third order's note is refused: the saga cancels its order.
	shop.FailUpdates = true
	shop.AddOrder(map[string]any{
		"name": "#1003", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "420.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-1", "quantity": 2, "price": "210.00"}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err == nil {
		t.Fatal("the refused note did not fail the saga")
	}
	shop.FailUpdates = false
	entry := func(i int) int { return int(b1.OrderByRef(fmt.Sprintf("SHOPIFY-%d", orders[i]))["DocEntry"].(float64)) }
	gone := entry(0)
	if !b1.Cancel(gone) {
		t.Fatal("cancel")
	}

	g := cancelled()
	g.sweeps = true
	at := time.Now()
	g.now = func() time.Time { return at }
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("first round: %+v (an order found cancelled once waits)", runs)
	}
	at = at.Add(2 * time.Hour)
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != strconv.Itoa(gone) {
		t.Fatalf("second round: %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept cancellation: %+v, %v", res, err)
	}
	want := "ERP order cancelled in Business One on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(orders[0])["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if got := shop.Order(orders[1])["note"]; got != fmt.Sprintf("ERP order %v", b1.OrderByRef(fmt.Sprintf("SHOPIFY-%d", orders[1]))["DocNum"]) {
		t.Fatalf("the open order's note changed: %v", got)
	}
	at = at.Add(2 * time.Hour)
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("third round: %+v", runs)
	}
	sts, err := f.store.SweepStatuses(context.Background())
	if err != nil || len(sts) != 1 || sts[0].Started != 1 || sts[0].Pending != 0 || sts[0].Skipped != 0 {
		t.Fatalf("status: %+v %v (only the cancelled order; the saga's own undo is unlinked)", sts, err)
	}
}

// Where the account's role can read SuiteQL's DeletedRecord, a deleted
// NetSuite order is noted within a minute, without waiting for the sweep's
// two rounds. The closed-orders recipe writes with the same idempotency
// key: an order closed and then deleted keeps its one "closed" note, and
// the sweep, finding a deleted order later, writes nothing more. The saga's
// own undo deletes its order unlinked, and that run writes nothing.
func TestNetSuiteDeletedRecordNotesDeletionsOnce(t *testing.T) {
	f, shop, ns, first, closed, deleted := newNetSuiteFixtures(t)
	ns.StartAt(5000, func() time.Time { return time.Now().Add(-2 * time.Minute) })
	orders := []int64{first}
	for _, name := range []string{"#1002", "#1003"} {
		orders = append(orders, shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
		}))
	}
	for _, in := range f.dispatch() {
		if _, err, _ := f.run(in, approve("04-write")); err != nil {
			t.Fatal(err)
		}
	}
	nsOrder := func(i int) string { return ns.OrderByExternalID(fmt.Sprintf("SHOPIFY-%d", orders[i]))["id"].(string) }
	deletedID, closedID := nsOrder(0), nsOrder(1)
	notes := func(i int) int { return shop.Requests[fmt.Sprintf("PUT /orders/%d.json", orders[i])] }
	before := []int{notes(0), notes(1)}

	// The second order is closed, and its note says so.
	ns.CloseOrder(closedID, false)
	g := closed()
	g.sweeps = true
	// The event starts at its first poll (start: now): a few minutes
	// back, before the orders were closed.
	at := time.Now().Add(-5 * time.Minute)
	g.now = func() time.Time { return at }
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != closedID {
		t.Fatalf("closed: %+v", runs)
	}
	if _, err, _ := g.run(runs[0]); err != nil {
		t.Fatal(err)
	}
	// Both orders are deleted: DeletedRecord lists them.
	ns.Remove(deletedID)
	ns.Remove(closedID)
	h := deleted()
	h.now = func() time.Time { return time.Now().Add(-5 * time.Minute) }
	runs = h.dispatch()
	if len(runs) != 2 || runs[0].Event.ID != deletedID || runs[1].Event.ID != closedID {
		t.Fatalf("deleted: %+v", runs)
	}
	for _, in := range runs {
		if _, err, _ := h.run(in); err != nil {
			t.Fatal(err)
		}
	}
	today := time.Now().UTC().Format("2006-01-02")
	if got, want := shop.Order(orders[0])["note"], "ERP order deleted in NetSuite on "+today; got != want {
		t.Fatalf("deleted order's note = %v, want %q", got, want)
	}
	if got := fmt.Sprint(shop.Order(orders[1])["note"]); !strings.Contains(got, " closed in NetSuite") {
		t.Fatalf("closed, then deleted order's note = %v (the first note stays)", got)
	}
	if notes(0) != before[0]+1 || notes(1) != before[1]+1 {
		t.Fatalf("notes written: %d and %d, want one each", notes(0)-before[0], notes(1)-before[1])
	}

	// The sweep finds the deleted order gone two rounds running, and starts
	// its run; the write is the one DeletedRecord's run made.
	at = at.Add(7 * time.Hour)
	g.dispatch()
	at = at.Add(7 * time.Hour)
	runs = g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != deletedID {
		t.Fatalf("sweep: %+v", runs)
	}
	if _, err, _ := g.run(runs[0]); err != nil {
		t.Fatal(err)
	}
	if notes(0) != before[0]+1 {
		t.Fatalf("the sweep wrote the note again: %d writes", notes(0)-before[0])
	}

	// The saga's own undo: Shopify refuses a note, the saga deletes its
	// order, unlinked first; DeletedRecord lists it, and its run writes
	// nothing. The fake's clock moves on a few seconds: the cursor reads
	// after the second it last read, and the stamps are still old enough
	// to have settled.
	ns.StartAt(6000, func() time.Time { return time.Now().Add(-2*time.Minute + 5*time.Second) })
	shop.FailUpdates = true
	shop.AddOrder(map[string]any{
		"name": "#1004", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("04-write")); err == nil {
		t.Fatal("the refused note did not fail the saga")
	}
	shop.FailUpdates = false
	runs = h.dispatch()
	if len(runs) != 1 {
		t.Fatalf("the undone order: %+v", runs)
	}
	if res, err, _ := h.run(runs[0]); err != nil || len(res.Writes) != 0 {
		t.Fatalf("the undone order's run: %+v, %v", res, err)
	}

	// An account whose role cannot read DeletedRecord: the poll fails, and
	// says why; the sweep still covers deletions.
	ns.NoDeletedRecord = true
	ns.Remove(nsOrder(2))
	if _, err := h.tryDispatch(); err == nil || !strings.Contains(err.Error(), "DeletedRecord") {
		t.Fatalf("no access: %v", err)
	}
}

// An event with start: now reads from its first poll, not its history: an
// order closed before the recipe was deployed starts nothing, and one
// closed after does. The cursor is kept, so a restart does not move it.
func TestStartNowSkipsTheHistory(t *testing.T) {
	f, shop, ns, first, closed, _ := newNetSuiteFixtures(t)
	orders := []int64{first, shop.AddOrder(map[string]any{
		"name": "#1002", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})}
	for _, in := range f.dispatch() {
		if _, err, _ := f.run(in, approve("04-write")); err != nil {
			t.Fatal(err)
		}
	}
	nsOrder := func(i int) string { return ns.OrderByExternalID(fmt.Sprintf("SHOPIFY-%d", orders[i]))["id"].(string) }
	// Closed ten minutes ago, before the recipe was deployed.
	ns.StartAt(6000, func() time.Time { return time.Now().Add(-10 * time.Minute) })
	ns.CloseOrder(nsOrder(0), false)
	g := closed()
	g.now = func() time.Time { return time.Now().Add(-5 * time.Minute) } // deployed five minutes ago
	if runs := g.dispatch(); len(runs) != 0 {
		t.Fatalf("history: %+v", runs)
	}
	// Closed two minutes ago, after the first poll.
	ns.StartAt(7000, func() time.Time { return time.Now().Add(-2 * time.Minute) })
	ns.CloseOrder(nsOrder(1), false)
	g.now = time.Now // the cursor is kept: a later poll does not move the start
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != nsOrder(1) {
		t.Fatalf("after the first poll: %+v", runs)
	}
}
