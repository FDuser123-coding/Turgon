package rest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
	"github.com/fduser123-coding/turgon/pkg/connector/rest/sfcctest"
)

// Commerce Cloud's orders are found with order_search by creation_date,
// after a client credentials grant from Account Manager; the ERP's number
// goes back as an order note, and the undo deletes that note.
func TestCommerceCloudOrdersAndNotes(t *testing.T) {
	sfcc := sfcctest.New("api-client", "s3cret", "RefArch")
	t.Cleanup(sfcc.Close)
	cfg := exampleConfig(t, "commerce-cloud-store", func(s string) string {
		s = strings.ReplaceAll(s, "https://acme.dx.commercecloud.salesforce.com", sfcc.URL())
		return strings.ReplaceAll(s, "https://account.demandware.com", sfcc.URL())
	})
	c, err := rest.New(cfg, `{"clientId": "api-client", "clientSecret": "s3cret"}`, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	c.SetClock(func() time.Time { return time.Now().Add(time.Minute) }) // settled
	ctx := context.Background()
	first := sfcc.AddOrder("ada@example.com", "EUR", sfcctest.Line{ProductID: "M-1", Qty: 2, Price: 49.5})
	second := sfcc.AddOrder("grace@example.com", "EUR", sfcctest.Line{ProductID: "M-2", Qty: 1, Price: 235})
	evs, err := c.Poll(ctx, "Order.Created", 0, 1)
	if err != nil || len(evs) != 1 || evs[0].ID != first {
		t.Fatalf("first: %+v %v", evs, err)
	}
	var hit struct {
		Data struct {
			OrderNo         string  `json:"order_no"`
			ProductSubTotal float64 `json:"product_sub_total"`
		}
	}
	if err := json.Unmarshal(evs[0].Payload, &hit); err != nil || hit.Data.ProductSubTotal != 99 {
		t.Fatalf("payload %s", evs[0].Payload)
	}
	if more, err := c.Poll(ctx, "Order.Created", evs[0].Position, 10); err != nil || len(more) != 1 || more[0].ID != second {
		t.Fatalf("after it: %+v %v", more, err)
	}
	res, err := c.Commit(ctx, "add-order-note", "SFCC-"+first, json.RawMessage(`{"orderId": "`+first+`", "comment": "ERP order SO1042"}`))
	if err != nil || len(sfcc.Notes(first)) != 1 || sfcc.Notes(first)[0] != "ERP order SO1042" {
		t.Fatalf("note: %s %v %q", res, err, sfcc.Notes(first))
	}
	if _, err := c.Commit(ctx, "delete-order-note", "SFCC-"+first+"#compensate", res); err != nil || len(sfcc.Notes(first)) != 0 {
		t.Fatalf("undo: %v %q", err, sfcc.Notes(first))
	}
	if sfcc.Tokens != 1 {
		t.Fatalf("one token for all calls, got %d", sfcc.Tokens)
	}
}
