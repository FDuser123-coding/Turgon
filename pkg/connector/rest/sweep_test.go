package rest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/connector/rest"
)

// sweepAPI answers a sweep's GET /things?ids=... with the items given, and
// records the ids asked about.
func sweepAPI(t *testing.T, answer map[string]any, sweep rest.Sweep) (*rest.Conn, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("ids"))
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	no := false
	sweep.Entity, sweep.Every, sweep.Path, sweep.Params = "Thing", "6h", "/things", map[string]string{"ids": "{{ids}}"}
	cfg := rest.Config{BaseURL: srv.URL, Auth: rest.Auth{Type: "header", Header: "X-Key"},
		Events: map[string]rest.Event{"Thing.Deleted": {Versioned: &no, Sweep: &sweep}}}
	c, err := rest.New(cfg, "k", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	return c, &asked
}

// An ID that does not match idPattern is left out of the request, rather
// than break its batch, and is not reported gone.
func TestSweepIDPatternLeavesOutOtherIDs(t *testing.T) {
	c, asked := sweepAPI(t, map[string]any{"items": []any{map[string]any{"id": "5000"}}},
		rest.Sweep{Items: "items", Each: "{{id}}", IDPattern: "^[0-9]+$"})
	gone, err := c.Missing(context.Background(), "Thing.Deleted", []string{"5000", "SO-12) OR (1=1", "5002"})
	if err != nil || len(gone) != 1 || gone[0].ID != "5002" {
		t.Fatalf("gone: %+v, %v", gone, err)
	}
	if len(*asked) != 1 || (*asked)[0] != "5000,5002" {
		t.Fatalf("asked %q", *asked)
	}
}

// An answer with more pages than the sweep reads fails the pass: the
// records on the next page would otherwise be taken for gone.
func TestSweepRefusesAPagedAnswer(t *testing.T) {
	for name, answer := range map[string]map[string]any{
		"netsuite": {"items": []any{map[string]any{"id": "1"}}, "hasMore": true},
		"odata v4": {"items": []any{map[string]any{"id": "1"}}, "@odata.nextLink": "https://api.example.com/things?$skiptoken=1"},
	} {
		c, _ := sweepAPI(t, answer, rest.Sweep{Items: "items"})
		if _, err := c.Missing(context.Background(), "Thing.Deleted", []string{"1", "2"}); err == nil || !strings.Contains(err.Error(), "more pages") {
			t.Errorf("%s: %v", name, err)
		}
	}
	c, _ := sweepAPI(t, map[string]any{"d": map[string]any{"results": []any{}, "__next": "https://api.example.com/next"}}, rest.Sweep{Items: "d.results"})
	if _, err := c.Missing(context.Background(), "Thing.Deleted", []string{"1"}); err == nil {
		t.Error("odata v2: a paged answer was read as complete")
	}
}
