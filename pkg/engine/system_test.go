package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/fduser123-coding/turgon/pkg/compiler"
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
// the receipts Turgon linked are looked up, and one that is gone starts
// the deletion recipe as change data capture would have. A deletion both
// read and swept starts one run, and a receipt found gone is not asked
// about again.
func TestSweepFindsDeletionsChangeDataCaptureCannotShow(t *testing.T) {
	f, shop, q, deleted, _ := newQuickBooksFixturesRW(t)
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	var orders []int64
	for _, name := range []string{"#1001", "#1002"} {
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
	old, recent := receipt(orders[0]), receipt(orders[1])

	g := deleted()
	g.sweeps = true
	at := time.Now()
	g.now = func() time.Time { return at }
	q.Delete(old)
	q.Forget(old) // its deletion is beyond change data capture
	runs := g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != old {
		t.Fatalf("runs = %+v", runs)
	}
	if res, err, _ := g.run(runs[0]); err != nil || len(res.Writes) != 1 {
		t.Fatalf("swept deletion: %+v, %v", res, err)
	}
	want := "ERP order deleted in QuickBooks Online on " + time.Now().UTC().Format("2006-01-02")
	if got := shop.Order(orders[0])["note"]; got != want {
		t.Fatalf("Shopify note = %v, want %q", got, want)
	}
	if again := g.dispatch(); len(again) != 0 {
		t.Fatalf("swept again before its period: %d runs", len(again))
	}

	// Both ways at once: one run.
	q.Delete(recent)
	at = at.Add(7 * time.Hour)
	asked := q.Requests["GET query ids"]
	runs = g.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != recent {
		t.Fatalf("a deletion read and swept: %+v", runs)
	}
	if n := q.Requests["GET query ids"] - asked; n != 1 {
		t.Fatalf("%d sweep queries, want 1 (the receipt found gone is not asked about again)", n)
	}
	// Both receipts are found gone now: the next sweep asks nothing.
	at = at.Add(7 * time.Hour)
	asked = q.Requests["GET query ids"]
	if runs := g.dispatch(); len(runs) != 0 || q.Requests["GET query ids"] != asked {
		t.Fatalf("third sweep: %d runs, %d queries", len(runs), q.Requests["GET query ids"]-asked)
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
