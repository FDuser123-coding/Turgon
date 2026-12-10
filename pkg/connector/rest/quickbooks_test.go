package rest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/qbotest"
)

func qboSecret(refresh string) string {
	return `{"clientId": "qb-app", "clientSecret": "s3cret", "refreshToken": "` + refresh + `"}`
}

func newQuickBooksConn(t *testing.T, q *qbotest.QBO, secret string, tokens connector.TokenStore) *rest.Conn {
	t.Helper()
	cfg := exampleConfig(t, "quickbooks", func(s string) string {
		s = strings.ReplaceAll(s, "https://oauth.platform.intuit.com", q.URL())
		return strings.ReplaceAll(s, "https://quickbooks.api.intuit.com", q.URL())
	})
	c, err := rest.New(cfg, secret, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if tokens != nil {
		c.UseTokens(tokens)
	}
	return c
}

const qboReceipt = `{"customerId": "1", "orderDate": "2026-11-05", "docNumber": "SHOP1001", "note": "Shopify order SHOPIFY-1",
	"qboLines": [{"DetailType": "SalesItemLineDetail", "Amount": 420, "SalesItemLineDetail": {"ItemRef": {"value": "11"}, "Qty": 2, "UnitPrice": 210}}]}`

// Intuit rotates the refresh token on every use. Two workers sharing the
// token store refresh once and share the access token; when it expires, the
// rotated refresh token (not the seed, which Intuit no longer takes) gets
// the next one.
func TestQuickBooksRotatingRefreshTokens(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	store := &connector.MemoryTokens{}
	a := newQuickBooksConn(t, q, qboSecret(seed), store)
	b := newQuickBooksConn(t, q, qboSecret(seed), store)
	ctx := context.Background()
	if _, err := a.Poll(ctx, "SalesReceipt.Changed", 0, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Poll(ctx, "SalesReceipt.Changed", 0, 10); err != nil {
		t.Fatal(err)
	}
	if q.Refreshes != 1 || q.Spent != 0 {
		t.Fatalf("refreshes %d, spent %d: the second worker should reuse the first one's access token", q.Refreshes, q.Spent)
	}
	q.ExpireAccessTokens()
	for _, c := range []*rest.Conn{a, b} {
		if _, err := c.Poll(ctx, "SalesReceipt.Changed", 0, 10); err != nil {
			t.Fatal(err)
		}
	}
	if q.Refreshes != 2 || q.Spent != 0 {
		t.Fatalf("after expiry: refreshes %d, spent %d", q.Refreshes, q.Spent)
	}
	// The seed was spent long ago: a worker without the store would spend
	// it again and be refused, so none runs without one.
	alone := newQuickBooksConn(t, q, qboSecret(seed), nil)
	if _, err := alone.Poll(ctx, "SalesReceipt.Changed", 0, 10); !errors.Is(err, rest.ErrNoTokenStore) {
		t.Fatalf("without a token store: %v", err)
	}
	// A refused (spent) token says what to do.
	fresh := newQuickBooksConn(t, q, qboSecret(seed), &connector.MemoryTokens{})
	if _, err := fresh.Poll(ctx, "SalesReceipt.Changed", 0, 10); err == nil || !strings.Contains(err.Error(), "authorize the app again") {
		t.Fatalf("a spent seed: %v", err)
	}
}

// A new authorization (a new refresh token in the secret) replaces the
// rotated token the store holds, even one that still works.
func TestQuickBooksNewSeedReplacesStoredToken(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	store := &connector.MemoryTokens{}
	ctx := context.Background()
	if _, err := newQuickBooksConn(t, q, qboSecret(seed), store).Poll(ctx, "SalesReceipt.Changed", 0, 10); err != nil {
		t.Fatal(err)
	}
	q.ExpireAccessTokens()
	seed2 := q.Authorize()
	if _, err := newQuickBooksConn(t, q, qboSecret(seed2), store).Poll(ctx, "SalesReceipt.Changed", 0, 10); err != nil {
		t.Fatalf("a new seed: %v", err)
	}
	// The new seed was spent (rotated), not the token the old one rotated to.
	if q.Refreshes != 2 || q.Spent != 0 {
		t.Fatalf("refreshes %d, spent %d", q.Refreshes, q.Spent)
	}
	if _, err := newQuickBooksConn(t, q, qboSecret(seed2), &connector.MemoryTokens{}).Poll(ctx, "SalesReceipt.Changed", 0, 10); err == nil {
		t.Fatal("the new seed was not spent")
	}
}

// requestid makes a retried create answer the first receipt; a void needs
// the create's SyncToken; changed receipts are queried oldest first, and a
// query that finds nothing (QuickBooks leaves the list out) is empty.
func TestQuickBooksReceiptRetryVoidAndQuery(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	c := newQuickBooksConn(t, q, qboSecret(seed), &connector.MemoryTokens{})
	ctx := context.Background()
	if evs, err := c.Poll(ctx, "SalesReceipt.Changed", 0, 10); err != nil || len(evs) != 0 {
		t.Fatalf("no receipts yet: %v, %v", evs, err)
	}
	res, err := c.Commit(ctx, "create-sales-receipt", "SHOPIFY-1", json.RawMessage(qboReceipt))
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Id, SyncToken, DocNumber string
		TotalAmt                 float64
	}
	_ = json.Unmarshal(res, &r)
	if r.Id == "" || r.DocNumber != "SHOP1001" || r.TotalAmt != 420 {
		t.Fatalf("result %s", res)
	}
	again, err := c.Commit(ctx, "create-sales-receipt", "SHOPIFY-1", json.RawMessage(qboReceipt))
	if err != nil || q.Receipts() != 1 || !strings.Contains(string(again), `"Id":"`+r.Id+`"`) {
		t.Fatalf("retry: %s, %v, receipts %d", again, err, q.Receipts())
	}
	// Receipts are read once they have settled for a minute.
	c.SetClock(func() time.Time { return time.Now().Add(2 * time.Minute) })
	evs, err := c.Poll(ctx, "SalesReceipt.Changed", 0, 10)
	if err != nil || len(evs) != 1 || connector.RecordID(evs[0].ID) != r.Id {
		t.Fatalf("changed receipts = %+v, %v", evs, err)
	}
	if _, err := c.Commit(ctx, "void-sales-receipt", "SHOPIFY-1#compensate", res); err != nil {
		t.Fatal(err)
	}
	if got := q.Receipt(r.Id); got["TotalAmt"] != 0.0 || got["PrivateNote"] != "Voided" {
		t.Fatalf("voided receipt %v", got)
	}
	// The result's SyncToken is stale now; QuickBooks refuses a second void.
	if _, err := c.Commit(ctx, "void-sales-receipt", "k", res); err == nil || !strings.Contains(err.Error(), "Stale Object") {
		t.Fatalf("a stale void: %v", err)
	}
	wrong := strings.ReplaceAll(qboReceipt, `"Amount": 420`, `"Amount": 400`)
	if _, err := c.Commit(ctx, "create-sales-receipt", "SHOPIFY-2", json.RawMessage(wrong)); err == nil || !strings.Contains(err.Error(), "UnitPrice * Qty") {
		t.Fatalf("a wrong amount: %v", err)
	}
	got, err := c.Read(ctx, "get-customer", qbotest.Bill)
	if err != nil || !strings.Contains(string(got), `"name":"Bill's Windsurf Shop"`) || !strings.Contains(string(got), `"email":"grace@example.com"`) {
		t.Fatalf("read = %s, %v", got, err)
	}
	for _, r := range c.Check(ctx) {
		if !r.OK {
			t.Errorf("check %s: %s", r.Name, r.Detail)
		}
	}
}

// Deleted receipts come from change data capture, which answers every
// receipt changed since a time: the filter keeps the deleted ones, and the
// cursor moves past the rest with a skip marker. The first poll starts
// within the 30 days QuickBooks looks back (lookback), not at the epoch,
// which it would refuse.
func TestQuickBooksDeletedReceipts(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	// QuickBooks stamps changes to the second; each change here is a
	// second later than the one before.
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	c := newQuickBooksConn(t, q, qboSecret(seed), &connector.MemoryTokens{})
	ctx := context.Background()
	var ids []string
	for _, key := range []string{"SHOPIFY-1", "SHOPIFY-2"} {
		res, err := c.Commit(ctx, "create-sales-receipt", key, json.RawMessage(strings.Replace(qboReceipt, "SHOP1001", key, 1)))
		if err != nil {
			t.Fatal(err)
		}
		var r struct{ Id string }
		_ = json.Unmarshal(res, &r)
		ids = append(ids, r.Id)
	}
	// Two receipts changed, none deleted: one skip marker, past both.
	evs, err := c.Poll(ctx, "SalesReceipt.Deleted", 0, 100)
	if err != nil || len(evs) != 1 || !evs[0].Skip {
		t.Fatalf("before deleting: %+v, %v", evs, err)
	}
	after := evs[0].Position
	if !q.Delete(ids[1]) {
		t.Fatal("delete")
	}
	evs, err = c.Poll(ctx, "SalesReceipt.Deleted", after, 100)
	if err != nil || len(evs) != 1 || evs[0].Skip || evs[0].ID != ids[1] || !strings.Contains(string(evs[0].Payload), `"status":"Deleted"`) {
		t.Fatalf("after deleting: %+v, %v", evs, err)
	}
	if q.Requests["GET cdc"] != 2 {
		t.Fatalf("cdc requests %d", q.Requests["GET cdc"])
	}
	// A cursor older than 30 days is refused by QuickBooks; without the
	// lookback, the first poll would fail.
	c.SetClock(func() time.Time { return time.Now().Add(-31 * 24 * time.Hour) })
	if _, err := c.Poll(ctx, "SalesReceipt.Deleted", 0, 100); err == nil || !strings.Contains(err.Error(), "30 days") {
		t.Fatalf("a changedSince 61 days back: %v", err)
	}
}

// A stored cursor older than the lookback is moved up to it with a
// warning: the changes between them are beyond what the API answers. The
// first poll's cursor (0) moves silently.
func TestLookbackWarnsWhenItSkipsAStoredCursor(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	c := newQuickBooksConn(t, q, qboSecret(seed), &connector.MemoryTokens{})
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	if _, err := c.Poll(context.Background(), "SalesReceipt.Deleted", 0, 10); err != nil || logs.Len() != 0 {
		t.Fatalf("first poll: %v, logged %q", err, logs.String())
	}
	old := time.Now().Add(-45 * 24 * time.Hour).UnixMilli()
	if _, err := c.Poll(context.Background(), "SalesReceipt.Deleted", old, 10); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "older than the event's lookback") || !strings.Contains(logs.String(), "lookback=720h") {
		t.Fatalf("logged %q", logs.String())
	}
}

// QuickBooks stamps changes to the second, and the cursor reads after its
// position. Without settle, a receipt stamped in the second last read but
// made after the poll is skipped; with it (60s), a second is read once
// every receipt stamped in it is there.
func TestQuickBooksSameSecondReceipts(t *testing.T) {
	for _, settle := range []bool{false, true} {
		q, seed := qbotest.New("qb-app", "s3cret")
		t.Cleanup(q.Close)
		second := time.Now().Add(-time.Hour).Truncate(time.Second)
		q.StartAt(1001, func() time.Time { return second }) // every change in that second
		cfg := exampleConfig(t, "quickbooks", func(s string) string {
			s = strings.ReplaceAll(s, "https://oauth.platform.intuit.com", q.URL())
			s = strings.ReplaceAll(s, "https://quickbooks.api.intuit.com", q.URL())
			if !settle {
				s = strings.ReplaceAll(s, `"settle":"60s"`, `"settle":""`)
			}
			return s
		})
		c, err := rest.New(cfg, qboSecret(seed), http.DefaultClient)
		if err != nil {
			t.Fatal(err)
		}
		c.UseTokens(&connector.MemoryTokens{})
		ctx := context.Background()
		poll := func(at time.Time, after int64) []connector.Event {
			c.SetClock(func() time.Time { return at })
			evs, err := c.Poll(ctx, "SalesReceipt.Changed", after, 10)
			if err != nil {
				t.Fatal(err)
			}
			return evs
		}
		if _, err := c.Commit(ctx, "create-sales-receipt", "SHOPIFY-1", json.RawMessage(qboReceipt)); err != nil {
			t.Fatal(err)
		}
		var after int64
		seen := 0
		take := func(evs []connector.Event) {
			for _, ev := range evs {
				seen++
				after = ev.Position
			}
		}
		take(poll(second.Add(500*time.Millisecond), after)) // within the receipt's second
		if _, err := c.Commit(ctx, "create-sales-receipt", "SHOPIFY-2", json.RawMessage(strings.Replace(qboReceipt, "SHOP1001", "SHOP1002", 1))); err != nil {
			t.Fatal(err)
		}
		take(poll(second.Add(2*time.Minute), after))
		switch {
		case settle && seen != 2:
			t.Fatalf("with settle: %d of 2 receipts read", seen)
		case !settle && seen != 1:
			t.Fatalf("without settle, the second receipt was expected to be missed (the limit settle removes): %d read", seen)
		}
	}
}

// settle is a positive duration on an event with a time position.
func TestSettleValidation(t *testing.T) {
	for name, c := range map[string]struct {
		settle, format, want string
	}{
		"not a duration":   {"a minute", "rfc3339", "positive duration"},
		"negative":         {"-1s", "rfc3339", "positive duration"},
		"number positions": {"60s", "number", "time position"},
	} {
		cfg := rest.Config{BaseURL: "https://api.example.com", Auth: rest.Auth{Type: "header", Header: "X-Key"}, Events: map[string]rest.Event{
			"Thing.Changed": {Path: "/things", Position: "updated", PositionFormat: c.format, Settle: c.settle},
		}}
		if _, err := rest.New(cfg, "k", http.DefaultClient); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUnorderedValidation(t *testing.T) {
	for name, e := range map[string]rest.Event{
		"no maxItems":      {Path: "/things", Position: "updated", PositionFormat: "rfc3339", Unordered: true},
		"number positions": {Path: "/things", Position: "updated", PositionFormat: "number", MaxItems: 100, Unordered: true},
	} {
		cfg := rest.Config{BaseURL: "https://api.example.com", Auth: rest.Auth{Type: "header", Header: "X-Key"}, Events: map[string]rest.Event{"Thing.Changed": e}}
		if _, err := rest.New(cfg, "k", http.DefaultClient); err == nil || !strings.Contains(err.Error(), "unordered needs") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Change data capture answers 1000 objects at most, active ones before
// deleted ones, and names none it leaves out. More than 1000 changes since
// the cursor used to hide deletions: the answer filled with active
// receipts, and the cursor moved past the deletions it left out, whichever
// end QuickBooks keeps. With unordered, the poll narrows the window to the
// newest one whose answer is complete, so every deletion in it is read,
// and logs the window it cannot read: a deletion older than the newest
// 999 changes is beyond what the API answers.
func TestQuickBooksDeletionsBeyondAFullAnswer(t *testing.T) {
	for _, newestFirst := range []bool{false, true} {
		for _, unordered := range []bool{false, true} {
			q, seed := qbotest.New("qb-app", "s3cret")
			t.Cleanup(q.Close)
			q.CDCNewestFirst = newestFirst
			start := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
			clock := start
			q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
			cfg := exampleConfig(t, "quickbooks", func(s string) string {
				s = strings.ReplaceAll(s, "https://oauth.platform.intuit.com", q.URL())
				s = strings.ReplaceAll(s, "https://quickbooks.api.intuit.com", q.URL())
				if !unordered {
					s = strings.ReplaceAll(s, `"unordered":true`, `"unordered":false`)
				}
				return s
			})
			c, err := rest.New(cfg, qboSecret(seed), http.DefaultClient)
			if err != nil {
				t.Fatal(err)
			}
			c.UseTokens(&connector.MemoryTokens{})

			early := q.AddReceipts(5)
			q.Delete(early[0]) // buried under the 1200 changes after it
			mid := q.AddReceipts(795)
			q.Delete(mid[0]) // the newest 999 changes include it
			q.AddReceipts(405)
			c.SetClock(func() time.Time { return clock.Add(time.Hour) }) // all settled

			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			found := map[string]bool{}
			after := start.UnixMilli()
			for i := 0; i < 5; i++ {
				evs, err := c.Poll(context.Background(), "SalesReceipt.Deleted", after, 1000)
				if err != nil {
					t.Fatal(err)
				}
				if len(evs) == 0 {
					break
				}
				for _, ev := range evs {
					if !ev.Skip {
						found[ev.ID] = true
					}
					after = ev.Position
				}
			}
			slog.SetDefault(prev)
			name := fmt.Sprintf("newestFirst=%v unordered=%v", newestFirst, unordered)
			switch {
			case unordered && (!found[mid[0]] || found[early[0]] || !strings.Contains(logs.String(), "unread_from")):
				t.Errorf("%s: found %v; log %q", name, found, logs.String())
			case !unordered && found[mid[0]]:
				t.Errorf("%s: the deletion was expected to be missed without unordered (the limit it removes): %v", name, found)
			case q.Requests["GET cdc"] > 30:
				t.Errorf("%s: %d change data capture requests", name, q.Requests["GET cdc"])
			}
		}
	}
}

// A full answer can hold deletions that the narrowed window starts after:
// with fewer than 1000 active receipts, QuickBooks lists the oldest
// deletions after them. Those deletions were in hand and are read; only
// the ones the full answer left out are beyond reach.
func TestQuickBooksFullAnswerKeepsTheDeletionsItHolds(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	start := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	clock := start
	q.StartAt(1001, func() time.Time { clock = clock.Add(time.Second); return clock })
	cfg := exampleConfig(t, "quickbooks", func(s string) string {
		s = strings.ReplaceAll(s, "https://oauth.platform.intuit.com", q.URL())
		return strings.ReplaceAll(s, "https://quickbooks.api.intuit.com", q.URL())
	})
	c, err := rest.New(cfg, qboSecret(seed), http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	c.UseTokens(&connector.MemoryTokens{})

	early := q.AddReceipts(40)
	for _, id := range early[:30] {
		q.Delete(id) // the 30 oldest deletions; the full answer holds the first 10
	}
	q.AddReceipts(980) // 990 active receipts and 30 deleted: 1020 objects
	c.SetClock(func() time.Time { return clock.Add(time.Hour) })
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	found := map[string]bool{}
	after := start.UnixMilli()
	for i := 0; i < 5; i++ {
		evs, err := c.Poll(context.Background(), "SalesReceipt.Deleted", after, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) == 0 {
			break
		}
		for _, ev := range evs {
			if !ev.Skip {
				if found[ev.ID] {
					t.Fatalf("deletion %s read twice", ev.ID)
				}
				found[ev.ID] = true
			}
			after = ev.Position
		}
	}
	for _, id := range early[:10] {
		if !found[id] {
			t.Errorf("deletion %s was in the full answer but not read (found %d)", id, len(found))
		}
	}
}

// With the cursor already as late as settle allows, a full answer cannot
// be narrowed: the poll says so, naming the cursor, instead of asking from
// before it.
func TestNarrowingStopsAtTheCursorUnderSettle(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	q.StartAt(1001, func() time.Time { return second })
	cfg := exampleConfig(t, "quickbooks", func(s string) string {
		s = strings.ReplaceAll(s, "https://oauth.platform.intuit.com", q.URL())
		return strings.ReplaceAll(s, "https://quickbooks.api.intuit.com", q.URL())
	})
	c, err := rest.New(cfg, qboSecret(seed), http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	c.UseTokens(&connector.MemoryTokens{})
	q.AddReceipts(1000)
	c.SetClock(func() time.Time { return second.Add(30 * time.Second) }) // settle is 60s
	before := q.Requests["GET cdc"]
	cursor := second.Add(-time.Second).UnixMilli()
	_, err = c.Poll(context.Background(), "SalesReceipt.Deleted", cursor, 1000)
	if err == nil || !strings.Contains(err.Error(), "settle") || !strings.Contains(err.Error(), time.UnixMilli(cursor).UTC().Format("2006-01-02T15:04:05")) {
		t.Fatalf("err = %v", err)
	}
	if n := q.Requests["GET cdc"] - before; n != 1 {
		t.Fatalf("%d change data capture requests, want only the full one", n)
	}
}

// Missing asks QuickBooks which of the linked receipts it still has: a
// deleted one is reported as change data capture would, a voided one still
// exists, and an ID that cannot go in the query is left out.
func TestQuickBooksSweepReportsGoneReceipts(t *testing.T) {
	q, seed := qbotest.New("qb-app", "s3cret")
	t.Cleanup(q.Close)
	c := newQuickBooksConn(t, q, qboSecret(seed), &connector.MemoryTokens{})
	ids := q.AddReceipts(3)
	q.Delete(ids[1])
	found := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	c.SetClock(func() time.Time { return found })
	if entity, every, ok := c.Sweeps("SalesReceipt.Deleted"); !ok || entity != "SalesOrder" || every != 6*time.Hour {
		t.Fatalf("sweeps: %q %v %v", entity, every, ok)
	}
	if _, _, ok := c.Sweeps("SalesReceipt.Changed"); ok {
		t.Fatal("SalesReceipt.Changed sweeps")
	}
	evs, err := c.Missing(context.Background(), "SalesReceipt.Deleted", append(ids, "x'y"))
	if err != nil || len(evs) != 1 || evs[0].ID != ids[1] {
		t.Fatalf("missing: %+v, %v", evs, err)
	}
	var rec struct {
		Id, Status string
		MetaData   struct{ LastUpdatedTime string }
	}
	if err := json.Unmarshal(evs[0].Payload, &rec); err != nil || rec.Id != ids[1] || rec.Status != "Deleted" || rec.MetaData.LastUpdatedTime != "2026-12-02T10:00:00Z" {
		t.Fatalf("payload %s", evs[0].Payload)
	}
	if q.Requests["GET query ids"] != 1 {
		t.Fatalf("%d queries", q.Requests["GET query ids"])
	}
}

func TestSweepValidation(t *testing.T) {
	sweep := func(every string) *rest.Sweep {
		return &rest.Sweep{Entity: "SalesOrder", Every: every, Path: "/query", Items: "items"}
	}
	no := false
	for name, c := range map[string]struct {
		e    rest.Event
		want string
	}{
		"too often":     {rest.Event{Path: "/things", Versioned: &no, Sweep: sweep("30s")}, "a minute or more"},
		"versioned":     {rest.Event{Path: "/things", Position: "updated", PositionFormat: "rfc3339", Sweep: sweep("6h")}, "versioned: false"},
		"no entity":     {rest.Event{Path: "/things", Versioned: &no, Sweep: &rest.Sweep{Every: "6h", Path: "/q", Items: "i"}}, "needs entity"},
		"get body":      {rest.Event{Path: "/things", Versioned: &no, Sweep: &rest.Sweep{Entity: "E", Every: "6h", Path: "/q", Items: "i", Body: map[string]any{"q": "{{ids}}"}}}, "GET sweep has no body"},
		"method":        {rest.Event{Path: "/things", Versioned: &no, Sweep: &rest.Sweep{Entity: "E", Every: "6h", Path: "/q", Items: "i", Method: "PUT"}}, "GET or POST"},
		"secret header": {rest.Event{Path: "/things", Versioned: &no, Sweep: &rest.Sweep{Entity: "E", Every: "6h", Path: "/q", Items: "i", Headers: map[string]string{"Authorization": "x"}}}, "Authorization"},
		"id pattern":    {rest.Event{Path: "/things", Versioned: &no, Sweep: &rest.Sweep{Entity: "E", Every: "6h", Path: "/q", Items: "i", IDPattern: "[0-9"}}, "idPattern"},
		"start number":  {rest.Event{Path: "/things", Versioned: &no, Start: "now", Sweep: sweep("6h")}, "start: now needs a time position"},
		"start other":   {rest.Event{Path: "/things", Position: "t", PositionFormat: "rfc3339", Versioned: &no, Start: "later", Sweep: sweep("6h")}, "start must be now"},
		"age":           {rest.Event{Path: "/things", Age: "ten days"}, "age must be a positive duration"},
		"negative age":  {rest.Event{Path: "/things", Age: "-1h"}, "age must be a positive duration"},
		"missing field": {rest.Event{Path: "/things", Versioned: &no, Sweep: &rest.Sweep{Entity: "E", Every: "6h", Path: "/q", Items: "i", Missing: map[string]string{"a b": "x"}}}, "invalid missing field"},
	} {
		cfg := rest.Config{BaseURL: "https://api.example.com", Auth: rest.Auth{Type: "header", Header: "X-Key"}, Events: map[string]rest.Event{"Thing.Deleted": c.e}}
		if _, err := rest.New(cfg, "k", http.DefaultClient); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A sweep's missing fields cannot overwrite the event's id field, which
// holds the record's ID.
func TestSweepMissingCannotOverwriteTheID(t *testing.T) {
	no := false
	for _, k := range []string{"Id", "Id.x"} {
		cfg := rest.Config{BaseURL: "https://api.example.com", Auth: rest.Auth{Type: "header", Header: "X-Key"}, Events: map[string]rest.Event{"Thing.Deleted": {
			Path: "/things", ID: "Id", Versioned: &no,
			Sweep: &rest.Sweep{Entity: "E", Every: "6h", Path: "/q", Items: "i", Missing: map[string]string{k: "x"}},
		}}}
		if _, err := rest.New(cfg, "k", http.DefaultClient); err == nil || !strings.Contains(err.Error(), "overwrite") {
			t.Errorf("%s: %v", k, err)
		}
	}
}
