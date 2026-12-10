package rest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/magentotest"
)

// Magento's orders are read by entity_id with searchCriteria, oldest first
// and a page at a time; the ERP's number goes back as a status-history
// comment, and the undo adds one withdrawing it (Magento deletes none).
func TestMagentoOrdersAndComments(t *testing.T) {
	store := magentotest.New("mag-token")
	t.Cleanup(store.Close)
	cfg := exampleConfig(t, "magento-store", func(s string) string {
		return strings.ReplaceAll(s, "https://shop.acme.example/rest/V1", store.URL())
	})
	c, err := rest.New(cfg, "mag-token", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res := c.Check(ctx); len(res) == 0 || !res[0].OK {
		t.Fatalf("check: %+v", res)
	}
	first := store.AddOrder("ada@example.com", "EUR", magentotest.Line{SKU: "M-1", Qty: 2, Price: 49.5})
	second := store.AddOrder("grace@example.com", "EUR", magentotest.Line{SKU: "M-2", Qty: 1, Price: 235})
	evs, err := c.Poll(ctx, "Order.Created", 0, 1)
	if err != nil || len(evs) != 1 || evs[0].ID != "1" || evs[0].Position != int64(first) {
		t.Fatalf("first page: %+v %v", evs, err)
	}
	var o struct {
		IncrementID string `json:"increment_id"`
		Subtotal    float64
		Items       []struct{ SKU string }
	}
	if err := json.Unmarshal(evs[0].Payload, &o); err != nil || o.IncrementID != "000000001" || o.Subtotal != 99 || o.Items[0].SKU != "M-1" {
		t.Fatalf("payload %s", evs[0].Payload)
	}
	if evs, err := c.Poll(ctx, "Order.Created", evs[0].Position, 10); err != nil || len(evs) != 1 || evs[0].Position != int64(second) {
		t.Fatalf("after it: %+v %v", evs, err)
	}

	note := json.RawMessage(`{"orderId": 1, "comment": "ERP order SO1042"}`)
	if _, err := c.Simulate(ctx, "add-order-comment", note); err != nil {
		t.Fatal(err)
	}
	res, err := c.Commit(ctx, "add-order-comment", "MAGENTO-1", note)
	if err != nil || !strings.Contains(string(res), `"orderId":1`) || !strings.Contains(string(res), `"response":true`) {
		t.Fatalf("result %s %v", res, err)
	}
	// The undo is given the write's result.
	if _, err := c.Commit(ctx, "withdraw-order-comment", "MAGENTO-1#compensate", res); err != nil {
		t.Fatal(err)
	}
	if got := store.Comments(first); len(got) != 2 || got[1] != "ERP order SO1042" || !strings.Contains(got[0], "withdrawn") {
		t.Fatalf("comments %q", got)
	}
	if _, err := rest.New(cfg, "wrong", http.DefaultClient); err != nil {
		t.Fatal(err)
	}
	bad, _ := rest.New(cfg, "wrong", http.DefaultClient)
	if _, err := bad.Poll(ctx, "Order.Created", 0, 10); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a wrong token: %v", err)
	}
}
