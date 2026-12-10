package engine

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/dataversetest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/shoptest"
	"github.com/fduser123-coding/turgon/pkg/connector/sap/saptest"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

const s4Queue = "acme/s4/turgon/salesorders"

// newEventMeshFixture runs s4-sales-orders-to-dynamics: orders created in
// the fake S/4HANA are published to the fake Event Mesh's queue, and become
// orders in the fake Dataverse.
func newEventMeshFixture(t *testing.T) (*fixture, *saptest.S4, *saptest.Mesh, *dataversetest.Dataverse) {
	t.Helper()
	s4 := saptest.New("TURGON_COMM", "s3cret", "")
	srv := httptest.NewServer(s4)
	t.Cleanup(srv.Close)
	mesh := saptest.NewMesh("sb-turgon!b1|xbem-service-broker!b2", "mesh-secret")
	mesh.CreateQueue(s4Queue)
	s4.Events = mesh.Publisher(s4Queue, "/default/sap.s4.beh/100")
	msrv := httptest.NewServer(mesh)
	t.Cleanup(msrv.Close)
	dv := dataversetest.New("turgon-app", "s3cret")
	t.Cleanup(dv.Close)
	f := newFixtureFor(t, "s4-sales-orders-to-dynamics", connector.StaticSecrets{
		"openbao://s4-prod/comm-user":             "TURGON_COMM:s3cret",
		"openbao://s4-prod/event-mesh":            `{"clientid": "sb-turgon!b1|xbem-service-broker!b2", "clientsecret": "mesh-secret"}`,
		"openbao://dynamics-crm/app-registration": `{"clientId": "turgon-app", "clientSecret": "s3cret"}`,
	}, func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://my300000-api.s4hana.cloud.sap", srv.URL)
		cfg = strings.ReplaceAll(cfg, "https://enterprise-messaging-pubsub.cfapps.eu10.hana.ondemand.com", msrv.URL)
		cfg = strings.ReplaceAll(cfg, "https://acme.authentication.eu10.hana.ondemand.com/oauth/token", msrv.URL+saptest.TokenPath)
		cfg = strings.ReplaceAll(cfg, "https://login.microsoftonline.com/contoso.onmicrosoft.com/oauth2/v2.0/token", dv.TokenURL(dv.URL()))
		return strings.ReplaceAll(cfg, "https://contoso.crm4.dynamics.com/api/data/v9.2", dv.URL()+dataversetest.API)
	})
	return f, s4, mesh, dv
}

func TestS4OrderPushedThroughEventMeshBecomesDynamicsOrder(t *testing.T) {
	f, s4, mesh, dv := newEventMeshFixture(t)
	if !f.rt.Streams["s4-prod"]["SalesOrder.Created"] {
		t.Fatalf("streams = %v", f.rt.Streams)
	}
	if err := f.store.PutXref(context.Background(), "Customer", "s4-prod", "C-100", dataversetest.LovelaceGmbH); err != nil {
		t.Fatal(err)
	}
	delivered, stop := subscribe(t, f)
	id, err := s4.CreateOrder("C-100", "M-2", "3")
	if err != nil {
		t.Fatal(err)
	}
	wait(t, delivered)
	waitFor(t, "the acknowledgement", func() bool { return mesh.Depth(s4Queue) == 0 })

	d := &Dispatcher{Runtime: f.rt, Cursors: f.store, Starter: &recorder{}, Inbox: f.store}
	rec := d.Starter.(*recorder)
	if _, err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rec.ids) != 1 {
		t.Fatalf("runs = %v", rec.ids)
	}
	res, err, pending := f.run(rec.runs[rec.ids[0]], approve("04-write"))
	if err != nil {
		t.Fatal(err)
	}
	// The approver saw SAP's order, read through OData, in Dataverse's shape.
	if len(pending) != 1 || !strings.Contains(string(pending[0].Preview), `"name":"SAP-`+id+`"`) ||
		!strings.Contains(string(pending[0].Preview), `/accounts(`+dataversetest.LovelaceGmbH+`)`) {
		t.Fatalf("pending = %+v", pending)
	}
	o := dv.OrderByKey("s4-sales-order-" + id)
	if res.Writes[0].Status != writeguard.StatusCommitted || o == nil || o["totalamount"] != 705.0 || o["_customerid_value"] != dataversetest.LovelaceGmbH {
		t.Fatalf("Dataverse order = %v (writes %+v)", o, res.Writes)
	}

	// The worker stops before acknowledging (it crashed after storing the
	// event): Event Mesh delivers the message again, and the inbox knows it.
	stop()
	s4.Change(id, "PurchaseOrderByCustomer", "PO-7") // a Changed event: dropped
	body := `{"specversion":"1.0","id":"dup-1","type":"` + saptest.SalesOrderCreated + `","source":"/default/sap.s4.beh/100","data":{"SalesOrder":"` + id + `","SalesOrderType":"OR"}}`
	mesh.Publish(s4Queue, []byte(body), "application/json")
	mesh.Publish(s4Queue, []byte(body), "application/json")
	delivered, _ = subscribe(t, f)
	wait(t, delivered)
	waitFor(t, "the queue to drain", func() bool { return mesh.Depth(s4Queue) == 0 })
	if _, err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rec.ids) != 2 {
		t.Fatalf("runs after the duplicate = %v", rec.ids)
	}
	if mesh.Acked[s4Queue] != 4 {
		t.Fatalf("acked = %d", mesh.Acked[s4Queue])
	}
}

func TestS4CustomerWithoutLinkWaitsForASteward(t *testing.T) {
	f, s4, _, dv := newEventMeshFixture(t)
	delivered, _ := subscribe(t, f)
	if _, err := s4.CreateOrder("C-200", "TG11", "1"); err != nil {
		t.Fatal(err)
	}
	wait(t, delivered)
	d := &Dispatcher{Runtime: f.rt, Cursors: f.store, Starter: &recorder{}, Inbox: f.store}
	rec := d.Starter.(*recorder)
	if _, err := d.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err, _ := f.run(rec.runs[rec.ids[0]])
	if errType(err) != ErrTypeUnresolved {
		t.Fatalf("err = %v (%s)", err, errType(err))
	}
	if dv.Orders() != 0 {
		t.Fatal("an order was written for an unlinked customer")
	}
}

const s4DeletedQueue = "acme/s4/turgon/salesorders-deleted"

// An S/4HANA order made for a Shopify order is rejected (polled) or deleted
// (a business event through Event Mesh, or found by the sweep when its
// message was lost); the Shopify order's note says so, once.
func TestS4RejectedOrDeletedOrderIsNotedOnShopify(t *testing.T) {
	shop := shoptest.New("shpat_test")
	t.Cleanup(shop.Close)
	s4 := saptest.New("TURGON_COMM", "s3cret", "")
	srv := httptest.NewServer(s4)
	t.Cleanup(srv.Close)
	mesh := saptest.NewMesh("sb-turgon!b1|xbem-service-broker!b2", "mesh-secret")
	mesh.CreateQueue(s4Queue)
	mesh.CreateQueue(s4DeletedQueue)
	created := mesh.Publisher(s4Queue, "/default/sap.s4.beh/100")
	deleted := mesh.Publisher(s4DeletedQueue, "/default/sap.s4.beh/100")
	lose := false
	s4.Events = func(eventType string, data map[string]any) {
		switch {
		case eventType == saptest.SalesOrderDeleted && !lose:
			deleted(eventType, data)
		case eventType == saptest.SalesOrderCreated:
			created(eventType, data)
		}
	}
	msrv := httptest.NewServer(mesh)
	t.Cleanup(msrv.Close)
	secrets := connector.StaticSecrets{
		"openbao://shopify-store/token": "shpat_test", "openbao://s4-prod/comm-user": "TURGON_COMM:s3cret",
		"openbao://s4-prod/event-mesh": `{"clientid": "sb-turgon!b1|xbem-service-broker!b2", "clientsecret": "mesh-secret"}`,
	}
	rewrite := func(cfg string) string {
		cfg = strings.ReplaceAll(cfg, "https://turgon-demo.myshopify.com/admin/api/"+shoptest.Version, shop.URL())
		cfg = strings.ReplaceAll(cfg, "https://my300000-api.s4hana.cloud.sap", srv.URL)
		cfg = strings.ReplaceAll(cfg, "https://enterprise-messaging-pubsub.cfapps.eu10.hana.ondemand.com", msrv.URL)
		return strings.ReplaceAll(cfg, "https://acme.authentication.eu10.hana.ondemand.com/oauth/token", msrv.URL+saptest.TokenPath)
	}
	f := newFixtureFor(t, "shopify-store-orders-to-s4", secrets, rewrite)
	if err := f.store.PutXref(context.Background(), "Customer", "shopify-store", "ada@example.com", "C-100"); err != nil {
		t.Fatal(err)
	}
	var orders []int64
	for _, name := range []string{"#1001", "#1002", "#1003"} {
		orders = append(orders, shop.AddOrder(map[string]any{
			"name": name, "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
			"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
		}))
	}
	for _, in := range f.dispatch() {
		if _, err, _ := f.run(in, approve("03-write")); err != nil {
			t.Fatal(err)
		}
	}
	s4Order := func(i int) string {
		for _, id := range s4.Orders() {
			if s4.Order(id)["PurchaseOrderByCustomer"] == fmt.Sprintf("SHOPIFY-%d", orders[i]) {
				return id
			}
		}
		t.Fatalf("no S/4 order for %d", orders[i])
		return ""
	}
	rejected, gone, lost := s4Order(0), s4Order(1), s4Order(2)
	notes := func(i int) int { return shop.Requests[fmt.Sprintf("PUT /orders/%d.json", orders[i])] }
	before := []int{notes(0), notes(1), notes(2)}
	today := time.Now().UTC().Format("2006-01-02")

	// Rejected: polled from the recipe's first poll on (start: now).
	r := f.also("s4-prod-rejected-orders-to-shopify-note", secrets, rewrite)
	r.now = func() time.Time { return time.Now().Add(-time.Minute) }
	if runs := r.dispatch(); len(runs) != 0 {
		t.Fatalf("rejected before any: %+v", runs)
	}
	s4.Reject(rejected)
	runs := r.dispatch()
	if len(runs) != 1 {
		t.Fatalf("rejected: %+v", runs)
	}
	if _, err, _ := r.run(runs[0]); err != nil {
		t.Fatal(err)
	}
	if got, want := shop.Order(orders[0])["note"], "ERP order "+rejected+" rejected in SAP S/4HANA on "+today; got != want {
		t.Fatalf("rejected note = %v, want %q", got, want)
	}

	// Deleted: the rejected order and another, as business events; the
	// third's message is lost.
	d := f.also("s4-prod-deleted-orders-to-shopify-note", secrets, rewrite)
	d.inbox, d.sweeps = true, true
	at := time.Now()
	d.now = func() time.Time { return at }
	delivered, _ := subscribe(t, d)
	s4.Remove(rejected)
	s4.Remove(gone)
	lose = true
	s4.Remove(lost)
	lose = false
	wait(t, delivered)
	waitFor(t, "the deleted queue to drain", func() bool { return mesh.Depth(s4DeletedQueue) == 0 })
	runs = d.dispatch()
	ids := map[string]bool{}
	for _, in := range runs {
		ids[in.Event.ID] = true
		if _, err, _ := d.run(in); err != nil {
			t.Fatal(err)
		}
	}
	if len(runs) != 2 || !ids[rejected] || !ids[gone] {
		t.Fatalf("deleted events: %+v (runs named by the order, not the message)", runs)
	}
	if got, want := shop.Order(orders[1])["note"], "ERP order "+gone+" deleted in SAP S/4HANA on "+today; got != want {
		t.Fatalf("deleted note = %v, want %q", got, want)
	}
	if notes(0) != before[0]+1 || notes(1) != before[1]+1 {
		t.Fatalf("notes written: %d, %d (the rejected, then deleted order keeps one)", notes(0)-before[0], notes(1)-before[1])
	}

	// The sweep finds the lost one, gone two rounds running (the dispatch
	// above was its first); the others were started by their own events,
	// and are not asked about again.
	at = at.Add(7 * time.Hour)
	runs = d.dispatch()
	if len(runs) != 1 || runs[0].Event.ID != lost {
		t.Fatalf("second round: %+v", runs)
	}
	if _, err, _ := d.run(runs[0]); err != nil {
		t.Fatal(err)
	}
	if got, want := shop.Order(orders[2])["note"], "ERP order "+lost+" deleted in SAP S/4HANA on "+today; got != want || notes(2) != before[2]+1 {
		t.Fatalf("swept note = %v (%d writes), want %q", got, notes(2)-before[2], want)
	}
	sts, err := f.store.SweepStatuses(context.Background())
	if err != nil || len(sts) != 1 || sts[0].Started != 3 || sts[0].Pending != 0 {
		t.Fatalf("status: %+v %v (two by their events, one by the sweep)", sts, err)
	}

	// The saga's own undo deletes its order, unlinked first: that run
	// writes nothing.
	shop.FailUpdates = true
	shop.AddOrder(map[string]any{
		"name": "#1004", "email": "Ada@Example.com", "created_at": "2026-11-05T09:30:00-04:00",
		"subtotal_price": "235.00", "currency": "eur", "line_items": []any{map[string]any{"sku": "M-2", "quantity": 1}},
	})
	if _, err, _ := f.run(f.dispatch()[0], approve("03-write")); err == nil {
		t.Fatal("the refused note did not fail the saga")
	}
	shop.FailUpdates = false
	wait(t, delivered)
	waitFor(t, "the deleted queue to drain", func() bool { return mesh.Depth(s4DeletedQueue) == 0 })
	runs = d.dispatch()
	if len(runs) != 1 {
		t.Fatalf("the undone order: %+v", runs)
	}
	if res, err, _ := d.run(runs[0]); err != nil || len(res.Writes) != 0 {
		t.Fatalf("the undone order's run: %+v, %v", res, err)
	}
}
