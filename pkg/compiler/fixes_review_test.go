package compiler

import (
	"strings"
	"testing"
	"time"
)

// Setting a trigger's age rewrites the connection's config; its other
// values must survive unchanged. Decoding them into float64 rounds large
// integers (a company or account ID above 2^53).
func TestSetAgesKeepsConfigNumbers(t *testing.T) {
	b := newBuilder(nil)
	b.connectors["erp"] = &ConnectorConfig{Endpoint: "erp", Config: []byte(`{"companyId":9007199254740993,"events":{"order.created":{"batch":100}}}`)}
	b.ages["erp"] = map[string]time.Duration{"order.created": time.Hour}
	b.setAges()
	if b.err != nil {
		t.Fatal(b.err)
	}
	got := string(b.connectors["erp"].Config)
	if !strings.Contains(got, `"companyId":9007199254740993`) || !strings.Contains(got, `"age":"1h0m0s"`) {
		t.Fatalf("config = %s", got)
	}
}

// A connection whose config is JSON null still gets its trigger's age.
func TestSetAgesNullConfig(t *testing.T) {
	b := newBuilder(nil)
	b.connectors["erp"] = &ConnectorConfig{Endpoint: "erp", Config: []byte(`null`)}
	b.ages["erp"] = map[string]time.Duration{"order.created": time.Hour}
	b.setAges()
	if b.err != nil {
		t.Fatal(b.err)
	}
	if got := string(b.connectors["erp"].Config); got != `{"events":{"order.created":{"age":"1h0m0s"}}}` {
		t.Fatalf("config = %s", got)
	}
}
