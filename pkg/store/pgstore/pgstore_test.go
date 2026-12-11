package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fduser123-coding/turgon/internal/pgtest"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/identity"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

func newPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, schema := pgtest.Pool(t)
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	return pool, schema
}

func newStore(t *testing.T) *Store {
	t.Helper()
	pool, _ := pgtest.Pool(t)
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatalf("migration is not idempotent: %v", err)
	}
	return New(pool)
}

func TestIdempotencyLifecycle(t *testing.T) {
	s := newStore(t)
	if out, err := s.Begin("k"); err != nil || out != nil {
		t.Fatalf("first claim: %v %v", out, err)
	}
	if _, err := s.Begin("k"); !errors.Is(err, writeguard.ErrInFlight) {
		t.Fatalf("second claim: %v", err)
	}
	if out, _ := s.Lookup("k"); out != nil {
		t.Fatal("in-flight key reported as done")
	}
	want := writeguard.Outcome{Status: writeguard.StatusCommitted, Result: json.RawMessage(`{"document":"4500000001"}`)}
	if err := s.Complete("k", want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Begin("k")
	if err != nil || got == nil || !sameJSON(got.Result, want.Result) {
		t.Fatalf("completed key: %+v %v", got, err)
	}

	if _, err := s.Begin("aborted"); err != nil {
		t.Fatal(err)
	}
	if err := s.Abort("aborted"); err != nil {
		t.Fatal(err)
	}
	if out, err := s.Begin("aborted"); err != nil || out != nil {
		t.Fatalf("reclaim after abort: %v %v", out, err)
	}
}

func TestExpiredLeaseIsTakenOver(t *testing.T) {
	s := newStore(t)
	s.Lease = 50 * time.Millisecond
	if _, err := s.Begin("crashed"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if out, err := s.Begin("crashed"); err != nil || out != nil {
		t.Fatalf("takeover: %v %v", out, err)
	}
}

func TestConcurrentClaimsHaveOneWinner(t *testing.T) {
	s := newStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := s.Begin("race"); err == nil && out == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("%d winners", winners)
	}
}

func TestCursorsAndXref(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if pos, _ := s.Cursor(ctx, "shop-db/Order.Created"); pos != 0 {
		t.Fatalf("new cursor = %d", pos)
	}
	_ = s.SetCursor(ctx, "shop-db/Order.Created", 42)
	_ = s.SetCursor(ctx, "shop-db/Order.Created", 7) // never moves back
	if pos, _ := s.Cursor(ctx, "shop-db/Order.Created"); pos != 42 {
		t.Fatalf("cursor = %d", pos)
	}
	if _, ok, _ := s.Xref(ctx, "Customer", "shop-db", "ada@example.com"); ok {
		t.Fatal("unexpected xref")
	}
	_ = s.PutXref(ctx, "Customer", "shop-db", "ada@example.com", "C-100")
	if id, ok, err := s.Xref(ctx, "Customer", "shop-db", "ada@example.com"); !ok || id != "C-100" || err != nil {
		t.Fatalf("xref = %q %v %v", id, ok, err)
	}
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// A state database created while Turgon was called Porter is renamed in
// place: its idempotency records and audit chain carry over.
func TestMigrateRenamesPorterTables(t *testing.T) {
	ctx := context.Background()
	pool, _ := pgtest.Pool(t)
	// The tables Porter had: the inbox came after the rename.
	body := schema[strings.Index(schema, "CREATE TABLE"):strings.Index(schema, "-- Events delivered by webhook")]
	old := strings.ReplaceAll(body+auditSchema, "turgon_", "porter_")
	if _, err := pool.Exec(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO porter_writes (key, status, outcome) VALUES ('erp-db/create/SHOP-1', 'done', '{"status":"committed"}')`); err != nil {
		t.Fatal(err)
	}
	log := NewAuditLog(pool)
	// The old table has the same shape, so the current code can seed it.
	if _, err := pool.Exec(ctx, `ALTER TABLE porter_audit RENAME TO turgon_audit`); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Record("alice", "approve", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE turgon_audit RENAME TO porter_audit`); err != nil {
		t.Fatal(err)
	}

	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename LIKE 'porter\_%' AND schemaname = current_schema()`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d porter tables left (%v)", n, err)
	}
	out, err := New(pool).Lookup("erp-db/create/SHOP-1")
	if err != nil || out == nil || out.Status != writeguard.StatusCommitted {
		t.Fatalf("idempotency record lost: %+v %v", out, err)
	}
	e, err := log.Record("bob", "reject", nil)
	if err != nil || e.Seq != 2 {
		t.Fatalf("audit chain did not continue: %+v %v", e, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM turgon_audit`); err == nil {
		t.Fatal("renamed audit table is not append-only")
	}
}

func TestLinksKeepAttributesForMatching(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ada := identity.Attributes{"email": "ada@lovelace-gmbh.example", "domain": "lovelace-gmbh.example", "name": "ada lovelace"}
	if err := s.Link(ctx, "Customer", "shopify-store", "ada@lovelace-gmbh.example", "C-100", ada); err != nil {
		t.Fatal(err)
	}
	if err := s.Link(ctx, "Customer", "stripe-billing", "cus_1", "C-100", identity.Attributes{"exact:vatId": "ATU123"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Link(ctx, "Customer", "shopify-store", "zed@other.example", "C-200", identity.Attributes{"email": "zed@other.example", "domain": "other.example", "name": "zed"}); err != nil {
		t.Fatal(err)
	}
	// A colleague shares the domain; a record with the same VAT ID shares it.
	got, err := s.Candidates(ctx, "Customer", identity.Attributes{"email": "grace@lovelace-gmbh.example", "domain": "lovelace-gmbh.example", "exact:vatId": "ATU123"})
	if err != nil || len(got) != 2 || got[0].Master != "C-100" || got[1].Master != "C-100" {
		t.Fatalf("candidates %+v %v", got, err)
	}
	if got, _ := s.Candidates(ctx, "Customer", identity.Attributes{"name": "adam"}); len(got) != 1 || got[0].Attributes["email"] != ada["email"] {
		t.Fatalf("name block %+v", got)
	}
	if got, _ := s.Candidates(ctx, "Order", identity.Attributes{"domain": "lovelace-gmbh.example"}); len(got) != 0 {
		t.Fatalf("other entity %+v", got)
	}
	// Re-linking without attributes keeps the ones already known.
	if err := s.PutXref(ctx, "Customer", "shopify-store", "ada@lovelace-gmbh.example", "C-101"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Candidates(ctx, "Customer", identity.Attributes{"email": "ada@lovelace-gmbh.example"}); len(got) != 1 || got[0].Master != "C-101" || got[0].Attributes["name"] != "ada lovelace" {
		t.Fatalf("after relink %+v", got)
	}
}

// A link moved to another system name keeps its attributes; a link the
// other name already has is kept, and the old name's goes either way.
func TestMoveXrefKeepsAttributesAndAnExistingLink(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.Link(ctx, "SalesOrder", "erp", "130", "1001", identity.Attributes{"exact:doc": "SHOP1001"}); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveXref(ctx, "SalesOrder", "erp", "quickbooks", "130"); err != nil {
		t.Fatal(err)
	}
	if id, ok, _ := s.Xref(ctx, "SalesOrder", "quickbooks", "130"); !ok || id != "1001" {
		t.Fatalf("moved: %q %v", id, ok)
	}
	if _, ok, _ := s.Xref(ctx, "SalesOrder", "erp", "130"); ok {
		t.Fatal("the old name kept its link")
	}
	if got, _ := s.Candidates(ctx, "SalesOrder", identity.Attributes{"exact:doc": "SHOP1001"}); len(got) != 1 {
		t.Fatalf("attributes after the move: %+v", got)
	}

	_ = s.Link(ctx, "SalesOrder", "erp", "131", "1002", identity.Attributes{"email": "old@example.com", "name": "kept"})
	_ = s.Link(ctx, "SalesOrder", "quickbooks", "131", "1003", identity.Attributes{"email": "new@example.com"})
	if err := s.MoveXref(ctx, "SalesOrder", "erp", "quickbooks", "131"); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := s.Xref(ctx, "SalesOrder", "quickbooks", "131"); id != "1003" {
		t.Fatalf("the connection's own link was replaced: %q", id)
	}
	if _, ok, _ := s.Xref(ctx, "SalesOrder", "erp", "131"); ok {
		t.Fatal("the old name kept its link")
	}
	// The kept link gains the attributes it lacked; its own win.
	got, _ := s.Candidates(ctx, "SalesOrder", identity.Attributes{"name": "kept"})
	if len(got) != 1 || got[0].Master != "1003" || got[0].Attributes["email"] != "new@example.com" {
		t.Fatalf("merged attributes: %+v", got)
	}
}

func TestInboxKeepsEachDeliveryOnceInOrder(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ev := func(id string) connector.Event {
		return connector.Event{ID: id, Payload: json.RawMessage(`{"id":"` + id + `"}`)}
	}
	if n, err := s.Deliver(ctx, "stripe-billing/Invoice.Paid", []connector.Event{ev("evt_1"), ev("evt_2")}); err != nil || n != 2 {
		t.Fatalf("deliver: %d %v", n, err)
	}
	// A redelivery, and the same events found by a reconciling poll.
	if n, err := s.Deliver(ctx, "stripe-billing/Invoice.Paid", []connector.Event{ev("evt_2"), ev("evt_1"), ev("evt_3")}); err != nil || n != 1 {
		t.Fatalf("redeliver: %d %v", n, err)
	}
	// Another source keeps its own IDs.
	if n, _ := s.Deliver(ctx, "shopify-store/Order.Created", []connector.Event{ev("evt_1")}); n != 1 {
		t.Fatalf("other source: %d", n)
	}
	got, err := s.Inbox(ctx, "stripe-billing/Invoice.Paid", "Invoice.Paid", 0, 10)
	if err != nil || len(got) != 3 || got[0].ID != "evt_1" || got[2].ID != "evt_3" || got[0].Name != "Invoice.Paid" ||
		!(got[0].Position < got[1].Position && got[1].Position < got[2].Position) || !sameJSON(got[1].Payload, json.RawMessage(`{"id":"evt_2"}`)) {
		t.Fatalf("inbox %+v %v", got, err)
	}
	rest, _ := s.Inbox(ctx, "stripe-billing/Invoice.Paid", "Invoice.Paid", got[0].Position, 1)
	if len(rest) != 1 || rest[0].ID != "evt_2" {
		t.Fatalf("after first: %+v", rest)
	}

	readers := map[string][]string{"stripe-billing/Invoice.Paid": {"a#inbox", "b#inbox"}}
	if n, err := s.PruneInbox(ctx, time.Now().Add(-time.Hour), readers); err != nil || n != 0 {
		t.Fatalf("pruned recent deliveries: %d %v", n, err)
	}
	later := time.Now().Add(time.Hour)
	// Old enough, but no reader has passed them (one has no cursor yet).
	if err := s.SetCursor(ctx, "a#inbox", got[2].Position); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneInbox(ctx, later, readers); err != nil || n != 0 {
		t.Fatalf("pruned what a reader never read: %d %v", n, err)
	}
	// The slower reader passed the first two: only those go.
	if err := s.SetCursor(ctx, "b#inbox", got[1].Position); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneInbox(ctx, later, readers); err != nil || n != 2 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if left, _ := s.Inbox(ctx, "stripe-billing/Invoice.Paid", "Invoice.Paid", 0, 10); len(left) != 1 || left[0].ID != "evt_3" {
		t.Fatalf("left: %+v", left)
	}
	// A source no reader here names (another spec's) is left alone.
	if left, _ := s.Inbox(ctx, "shopify-store/Order.Created", "Order.Created", 0, 10); len(left) != 1 {
		t.Fatalf("another source was pruned: %+v", left)
	}
}

// Concurrent deliveries to one source commit in sequence order, so a
// reader that has passed a sequence number never finds an earlier one.
func TestConcurrentDeliveriesCommitInOrder(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = s.Deliver(ctx, "src", []connector.Event{{ID: fmt.Sprint(i), Payload: json.RawMessage(`{}`)}})
		}(i)
	}
	seen, after := 0, int64(0)
	for deadline := time.Now().Add(10 * time.Second); seen < 20 && time.Now().Before(deadline); {
		got, err := s.Inbox(ctx, "src", "E", after, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range got {
			after = ev.Position
			seen++
		}
	}
	wg.Wait()
	if rest, _ := s.Inbox(ctx, "src", "E", after, 100); seen != 20 || len(rest) != 0 {
		t.Fatalf("a reader skipped deliveries: saw %d, %d left behind", seen, len(rest))
	}
	if all, _ := s.Inbox(ctx, "src", "E", 0, 100); len(all) != 20 {
		t.Fatalf("stored %d", len(all))
	}
}

// A sweep lists the records linked under one entity and system, in order
// and in pages: pending ones (found gone once) included, started ones
// left out. A pending record found there again is forgotten, and a started
// one stays started.
func TestSweepLinksSkipsWhatWasStarted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for _, id := range []string{"130", "131", "132", "133"} {
		_ = s.PutXref(ctx, "SalesOrder", "quickbooks", id, "1"+id)
	}
	_ = s.PutXref(ctx, "SalesOrder", "xero", "130", "x")
	_ = s.PutXref(ctx, "Customer", "quickbooks", "1", "c")
	if err := s.MarkSwept(ctx, "w#sweep", []string{"131"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkSwept(ctx, "w#sweep", []string{"132", "133"}, true); err != nil {
		t.Fatal(err)
	}
	page, err := s.SweepLinks(ctx, "w#sweep", "SalesOrder", "quickbooks", "", 1)
	if err != nil || len(page) != 1 || page[0] != "130" {
		t.Fatalf("first page %v %v", page, err)
	}
	page, _ = s.SweepLinks(ctx, "w#sweep", "SalesOrder", "quickbooks", "130", 10)
	if len(page) != 2 || page[0] != "132" || page[1] != "133" {
		t.Fatalf("second page %v", page)
	}
	pending, err := s.SweepPending(ctx, "w#sweep", []string{"131", "132", "133"})
	if err != nil || len(pending) != 2 || !pending["132"] || !pending["133"] {
		t.Fatalf("pending %v %v", pending, err)
	}
	// 133 is there again; 132 is started; a started record is not made
	// pending again.
	if err := s.ClearPending(ctx, "w#sweep", []string{"133", "131"}); err != nil {
		t.Fatal(err)
	}
	_ = s.MarkSwept(ctx, "w#sweep", []string{"132"}, false)
	_ = s.MarkSwept(ctx, "w#sweep", []string{"131", "132"}, true)
	if pending, _ := s.SweepPending(ctx, "w#sweep", []string{"131", "132", "133"}); len(pending) != 0 {
		t.Fatalf("pending after: %v", pending)
	}
	if page, _ := s.SweepLinks(ctx, "w#sweep", "SalesOrder", "quickbooks", "", 10); len(page) != 2 || page[0] != "130" || page[1] != "133" {
		t.Fatalf("after: %v", page)
	}
	if page, _ := s.SweepLinks(ctx, "other#sweep", "SalesOrder", "quickbooks", "", 10); len(page) != 4 {
		t.Fatalf("another sweep: %v", page)
	}
	if err := s.MarkSwept(ctx, "w#sweep", nil, true); err != nil {
		t.Fatalf("marking none: %v", err)
	}

	if _, _, found, err := s.SweepState(ctx, "w#sweep"); err != nil || found {
		t.Fatalf("state of a new sweep: %v %v", found, err)
	}
	due := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := s.SetSweepState(ctx, "w#sweep", due, "132", "", false); err != nil {
		t.Fatal(err)
	}
	got, after, found, err := s.SweepState(ctx, "w#sweep")
	if err != nil || !found || !got.Equal(due) || after != "132" {
		t.Fatalf("state %v %q %v %v", got, after, found, err)
	}

	// The console's view: a round under way with its last error, then one
	// ended; the records it found gone, pending and started.
	if err := s.SetSweepState(ctx, "w#sweep", due, "132", "HTTP 429", false); err != nil {
		t.Fatal(err)
	}
	sts, err := s.SweepStatuses(ctx)
	if err != nil || len(sts) != 1 {
		t.Fatalf("statuses %+v %v", sts, err)
	}
	st := sts[0]
	if st.Sweep != "w#sweep" || !st.InRound || st.Error != "HTTP 429" || st.LastRound != nil || st.Pending != 0 || st.Started != 2 {
		t.Fatalf("status during a round: %+v", st)
	}
	_ = s.MarkSwept(ctx, "w#sweep", []string{"133"}, true)
	if err := s.SetSweepState(ctx, "w#sweep", due, "", "", true); err != nil {
		t.Fatal(err)
	}
	sts, _ = s.SweepStatuses(ctx)
	if st := sts[0]; st.InRound || st.Error != "" || st.LastRound == nil || st.Pending != 1 || st.Started != 2 {
		t.Fatalf("status after a round: %+v", st)
	}
	// A pass that carries on keeps the last round's end.
	_ = s.SetSweepState(ctx, "w#sweep", due, "130", "", false)
	if sts, _ = s.SweepStatuses(ctx); sts[0].LastRound == nil {
		t.Fatal("a pass in a round forgot when the last round ended")
	}
}

// A record its own event started is marked only if it is linked: the sweep
// asks about no other. A record gone another way is counted skipped, not
// started.
func TestMarkHandledAndSkipped(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	_ = s.PutXref(ctx, "SalesOrder", "netsuite-erp", "5000", "1")
	_ = s.PutXref(ctx, "SalesOrder", "netsuite-erp", "5001", "2")
	if err := s.MarkHandled(ctx, "w#sweep", "SalesOrder", "netsuite-erp", []string{"5000", "9999"}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkSkipped(ctx, "w#sweep", []string{"5001"}); err != nil {
		t.Fatal(err)
	}
	if page, _ := s.SweepLinks(ctx, "w#sweep", "SalesOrder", "netsuite-erp", "", 10); len(page) != 0 {
		t.Fatalf("links still swept: %v", page)
	}
	_ = s.SetSweepState(ctx, "w#sweep", time.Now(), "", "", true)
	sts, err := s.SweepStatuses(ctx)
	if err != nil || len(sts) != 1 || sts[0].Started != 1 || sts[0].Skipped != 1 || sts[0].Pending != 0 {
		t.Fatalf("statuses %+v %v (the unlinked 9999 is not counted)", sts, err)
	}
	if err := s.MarkHandled(ctx, "w#sweep", "SalesOrder", "netsuite-erp", nil); err != nil {
		t.Fatalf("marking none: %v", err)
	}
	if at, ok, err := s.SweepLastRound(ctx, "w#sweep"); err != nil || !ok || time.Since(at) > time.Minute {
		t.Fatalf("last round: %v %v %v", at, ok, err)
	}
	_ = s.SetSweepState(ctx, "new#sweep", time.Now(), "5", "", false)
	if _, ok, err := s.SweepLastRound(ctx, "new#sweep"); err != nil || ok {
		t.Fatalf("a sweep without a round: %v %v", ok, err)
	}
}

// A sweep's passes are summed by UTC day for the console; passes older
// than the days kept are forgotten.
func TestSweepHistory(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	_ = s.SetSweepState(ctx, "w#sweep", time.Now(), "", "", true)
	_ = s.SetSweepState(ctx, "quiet#sweep", time.Now(), "", "", true)
	for _, p := range []connector.SweepPass{
		{Asked: 20, Found: 2},
		{Asked: 20, Started: 1, Skipped: 1},
		{Asked: 5, Error: "HTTP 429"},
	} {
		if err := s.RecordSweepPass(ctx, "w#sweep", p); err != nil {
			t.Fatal(err)
		}
	}
	// A pass from long ago, and one from yesterday.
	if _, err := s.pool.Exec(ctx, `INSERT INTO turgon_sweep_passes (sweep, at, asked, found, started, skipped)
		VALUES ('w#sweep', now() - interval '20 days', 9, 9, 9, 9), ('w#sweep', now() - interval '1 day', 3, 1, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSweepPass(ctx, "w#sweep", connector.SweepPass{Asked: 1}); err != nil {
		t.Fatal(err)
	}
	var old int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM turgon_sweep_passes WHERE at < now() - interval '15 days'`).Scan(&old)
	if old != 0 {
		t.Fatalf("%d passes older than the days kept", old)
	}
	sts, err := s.SweepStatuses(ctx)
	if err != nil || len(sts) != 2 {
		t.Fatalf("statuses %+v %v", sts, err)
	}
	if h := sts[0].History; sts[0].Sweep != "quiet#sweep" || h == nil || len(h) != 0 {
		t.Fatalf("a sweep without passes: %+v", sts[0])
	}
	h := sts[1].History
	today := time.Now().UTC().Format("2006-01-02")
	if len(h) < 1 || h[len(h)-1].Day != today {
		t.Fatalf("history %+v", h)
	}
	d := h[len(h)-1]
	if d.Passes != 4 || d.Asked != 46 || d.Found != 2 || d.Started != 1 || d.Skipped != 1 || d.Errors != 1 {
		t.Fatalf("today %+v", d)
	}
	var total int
	for _, d := range h {
		total += d.Passes
	}
	if total != 5 {
		t.Fatalf("history %+v: the pass from yesterday is kept, the one from 20 days ago is not", h)
	}
}
