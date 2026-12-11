package secrets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A numeric KV value must come back exactly as stored: decoding it as a
// float64 rounds integers above 2^53 (account numbers, numeric API keys)
// and re-renders others (1e+21).
func TestOpenBaoKeepsNumbersExact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"data":{"id":9007199254740993,"obj":{"n":12345678901234567890}}}}`))
	}))
	defer srv.Close()
	o, err := NewOpenBao(Config{Address: srv.URL, Token: "root"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := o.Resolve(context.Background(), "openbao://acct/id")
	if err != nil || got != "9007199254740993" {
		t.Fatalf("id = %q, %v; want 9007199254740993", got, err)
	}
	got, err = o.Resolve(context.Background(), "openbao://acct/obj")
	if err != nil || got != `{"n":12345678901234567890}` {
		t.Fatalf("obj = %q, %v", got, err)
	}
}
