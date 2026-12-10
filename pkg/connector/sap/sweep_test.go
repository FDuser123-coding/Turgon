package sap_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector/sap"
	"github.com/fduser123-coding/turgon/pkg/connector/sap/saptest"
)

// sweepConfig adds SalesOrder.Deleted, a subscription named by the order,
// and its sweep.
func sweepConfig(base string) sap.Config {
	cfg := config(base)
	cfg.EventMesh = &sap.EventMesh{URL: "http://127.0.0.1:1", TokenURL: "http://127.0.0.1:1/oauth/token", SecretRef: "openbao://s4/mesh"}
	cfg.Subscriptions = map[string]sap.Subscription{"SalesOrder.Deleted": {
		Queue: "acme/s4/deleted", Types: []string{saptest.SalesOrderDeleted}, ID: "SalesOrder"}}
	cfg.Sweeps = map[string]sap.Sweep{"SalesOrder.Deleted": {Entity: "SalesOrder", Every: "6h",
		Service: "API_SALES_ORDER_SRV", EntitySet: "A_SalesOrder", Key: "SalesOrder", Batch: 20,
		Missing: map[string]string{"deletedAt": "{{now}}"}}}
	return cfg
}

// The sweep asks which linked orders S/4HANA still has, in one $filter of
// "SalesOrder eq '…' or …", and makes SalesOrder.Deleted for those gone,
// named by the order's number.
func TestSweepFindsDeletedOrders(t *testing.T) {
	s4 := saptest.New("TURGON_COMM", "s3cret", "100")
	srv := httptest.NewServer(s4)
	t.Cleanup(srv.Close)
	conn, err := sap.New(sweepConfig(srv.URL), "TURGON_COMM:s3cret", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s4.CreateOrder("C-100", "M-2", "1")
	b, _ := s4.CreateOrder("C-100", "M-2", "2")
	if !s4.Remove(b) {
		t.Fatal("remove")
	}
	entity, every, ok := conn.Sweeps("SalesOrder.Deleted")
	if !ok || entity != "SalesOrder" || every != 6*time.Hour || conn.SweepBatch("SalesOrder.Deleted") != 20 {
		t.Fatalf("sweeps: %s %s %v", entity, every, ok)
	}
	gone, err := conn.Missing(context.Background(), "SalesOrder.Deleted", []string{a, b, "x' or '1'='1"})
	if err != nil || len(gone) != 1 || gone[0].ID != b {
		t.Fatalf("missing: %+v, %v", gone, err)
	}
	var rec struct{ SalesOrder, DeletedAt string }
	if err := json.Unmarshal(gone[0].Payload, &rec); err != nil || rec.SalesOrder != b || rec.DeletedAt == "" {
		t.Fatalf("payload %s", gone[0].Payload)
	}
	if n := s4.Requests["GET API_SALES_ORDER_SRV/A_SalesOrder"]; n != 1 {
		t.Fatalf("%d queries", n)
	}
}

// An answer with a next page fails the pass: the orders on it are there.
func TestSweepRefusesAPagedAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.URL.Query().Get("$filter") == "" {
			w.Header().Set("X-CSRF-Token", "t")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"d": {"results": [{"SalesOrder": "1"}], "__next": "A_SalesOrder?$skiptoken=1"}}`))
	}))
	t.Cleanup(srv.Close)
	conn, err := sap.New(sweepConfig(srv.URL), "TURGON_COMM:s3cret", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Missing(context.Background(), "SalesOrder.Deleted", []string{"1", "2"}); err == nil || !strings.Contains(err.Error(), "more pages") {
		t.Fatalf("a paged answer: %v", err)
	}
}

func TestSweepAndStartConfigRejected(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(*sap.Config)
		want string
	}{
		"no such event": {func(c *sap.Config) { c.Sweeps["Other"] = c.Sweeps["SalesOrder.Deleted"] }, "no event or subscription"},
		"polled":        {func(c *sap.Config) { c.Sweeps["SalesOrder.Changed"] = c.Sweeps["SalesOrder.Deleted"] }, "only a subscription"},
		"no id": {func(c *sap.Config) {
			s := c.Subscriptions["SalesOrder.Deleted"]
			s.ID = ""
			c.Subscriptions["SalesOrder.Deleted"] = s
		}, "needs an id field"},
		"too often": {func(c *sap.Config) {
			s := c.Sweeps["SalesOrder.Deleted"]
			s.Every = "10s"
			c.Sweeps["SalesOrder.Deleted"] = s
		}, "a minute or more"},
		"start": {func(c *sap.Config) {
			e := c.Events["SalesOrder.Changed"]
			e.Start = "yesterday"
			c.Events["SalesOrder.Changed"] = e
		}, "start must be now"},
	} {
		cfg := sweepConfig("https://s4.example.com")
		c.edit(&cfg)
		if _, err := sap.New(cfg, "u:p", http.DefaultClient); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An event with start: now begins at the time of its first poll.
func TestStartNow(t *testing.T) {
	cfg := sweepConfig("https://s4.example.com")
	e := cfg.Events["SalesOrder.Changed"]
	e.Start = "now"
	cfg.Events["SalesOrder.Changed"] = e
	conn, err := sap.New(cfg, "u:p", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	if pos, ok := conn.StartPosition("SalesOrder.Changed", at); !ok || pos != at.UnixMilli() {
		t.Fatalf("start: %d %v", pos, ok)
	}
	if _, ok := conn.StartPosition("SalesOrder.Deleted", at); ok {
		t.Fatal("a subscription has a start position")
	}
}

// An event with versioned: false names its events by the entity's key, so
// later changes to the same entity start no second run.
func TestUnversionedEvent(t *testing.T) {
	s4 := saptest.New("TURGON_COMM", "s3cret", "100")
	at := time.Date(2026, 9, 24, 8, 0, 0, 0, time.UTC)
	s4.StartAt(1000, func() time.Time { return at })
	srv := httptest.NewServer(s4)
	t.Cleanup(srv.Close)
	cfg := config(srv.URL)
	no := false
	e := cfg.Events["SalesOrder.Changed"]
	e.Versioned = &no
	cfg.Events["SalesOrder.Changed"] = e
	conn, err := sap.New(cfg, "TURGON_COMM:s3cret", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := s4.CreateOrder("C-100", "M-2", "1")
	s4.Change(id, "PurchaseOrderByCustomer", "PO-1")
	evs, err := conn.Poll(context.Background(), "SalesOrder.Changed", 0, 10)
	if err != nil || len(evs) != 1 || evs[0].ID != id {
		t.Fatalf("unversioned: %+v %v", evs, err)
	}
}
