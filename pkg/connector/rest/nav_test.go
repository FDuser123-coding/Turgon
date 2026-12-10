package rest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/navtest"
)

// Dynamics NAV takes an order and its lines in one POST to the SalesOrder
// page, finds a retried create's order by External_Document_No, deletes an
// order by its key with If-Match, and reads customers from the Customer
// page.
func TestDynamicsNAVOrders(t *testing.T) {
	nav := navtest.New("TURGON", "wsKey123")
	t.Cleanup(nav.Close)
	cfg := exampleConfig(t, "dynamics-nav", func(s string) string {
		return strings.ReplaceAll(s, "http://nav.acme.local:7048/DynamicsNAV110/ODataV4/Company('CRONUS')", nav.URL())
	})
	c, err := rest.New(cfg, "TURGON:wsKey123", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res := c.Check(ctx); len(res) == 0 || !res[0].OK {
		t.Fatalf("check: %+v", res)
	}
	order := json.RawMessage(`{"customerId": "10000", "orderDate": "2026-12-10",
		"navLines": [{"Type": "Item", "No": "1000", "Quantity": 2, "Unit_Price": 90}, {"Type": "Item", "No": "1100", "Quantity": 1}]}`)
	res, err := c.Commit(ctx, "create-sales-order", "SHOPIFY-1", order)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		No                   string
		Amount               float64
		External_Document_No string
	}
	if err := json.Unmarshal(res, &created); err != nil || created.No != "S-ORD101001" || created.Amount != 415 || created.External_Document_No != "SHOPIFY-1" {
		t.Fatalf("created %s", res)
	}
	again, err := c.Commit(ctx, "create-sales-order", "SHOPIFY-1", order)
	if err != nil || nav.Orders() != 1 || !strings.Contains(string(again), `"existing":true`) || nav.Requests["POST SalesOrder"] != 1 {
		t.Fatalf("retry: %s %v %v", again, err, nav.Requests)
	}
	if _, err := c.Commit(ctx, "create-sales-order", "SHOPIFY-2", json.RawMessage(strings.Replace(string(order), "10000", "99999", 1))); err == nil || !strings.Contains(err.Error(), "Customer does not exist") {
		t.Fatalf("unknown customer: %v", err)
	}
	if _, err := c.Commit(ctx, "delete-sales-order", "SHOPIFY-1#compensate", res); err != nil || nav.Orders() != 0 {
		t.Fatalf("undo: %v", err)
	}
	got, err := c.Read(ctx, "get-customer", "10000")
	if err != nil || !strings.Contains(string(got), "The Cannon Group PLC") {
		t.Fatalf("customer: %s %v", got, err)
	}
}
