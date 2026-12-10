package remote

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/legacy"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// TestJavaSidecarMainframe drives the mainframe connector over the protocol
// with the example z/OS connection (its copybooks, as they sit in a PDS),
// its transport swapped for the fake mainframe: a create, its retry found
// by ORD-REF, a refusal with the program's message, a read and the undo.
// Set TURGON_TEST_CONNECTOR_MAINFRAME to the demo distribution's start
// script (connectors: gradle :mainframe-fake:installDist).
func TestJavaSidecarMainframe(t *testing.T) {
	bin := os.Getenv("TURGON_TEST_CONNECTOR_MAINFRAME")
	if bin == "" {
		t.Skip("TURGON_TEST_CONNECTOR_MAINFRAME is not set (connectors: gradle :mainframe-fake:installDist)")
	}
	data, err := os.ReadFile("../../../examples/connections/zos-cics.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var conn struct {
		Spec struct {
			Config json.RawMessage `json:"config"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &conn); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TURGON_MAINFRAME_TRANSPORT", "fake")
	sock := filepath.Join(t.TempDir(), "mf.sock")
	sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "zos-cics", Name: "mainframe", Version: "0.1.0", Runtime: "camel-java",
		SecretRef: "openbao://mainframe/zos-mq", Config: conn.Spec.Config}
	inst, err := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})(ctx, cfg, connector.StaticSecrets{"openbao://mainframe/zos-mq": "TURGON:pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for _, c := range inst.(connector.Checker).Check(ctx) {
		if !c.OK {
			t.Fatalf("check %+v", c)
		}
	}
	order := json.RawMessage(`{"CUST-NO": 1000, "ORD-DATE": 20261210, "LINE-COUNT": 1, "ORD-LINE": [{"ITEM-NO": "A100", "QTY": 2, "PRICE": 90}]}`)
	if prev, err := inst.Simulate(ctx, "create-order", order); err != nil || !strings.Contains(string(prev), `"bytes":316`) {
		t.Fatalf("simulate %s %v", prev, err)
	}
	res, err := inst.Commit(ctx, "create-order", "SH-1001", order)
	if err != nil || !strings.Contains(string(res), `"ORDER-NO":"ORD0000001"`) || !strings.Contains(string(res), `"ORD-TOTAL":180.00`) {
		t.Fatalf("commit %s %v", res, err)
	}
	if again, err := inst.Commit(ctx, "create-order", "SH-1001", order); err != nil || !strings.Contains(string(again), "ORD0000001") || !strings.Contains(string(again), "ALREADY ON FILE") {
		t.Fatalf("retry %s %v", again, err)
	}
	if _, err := inst.Commit(ctx, "create-order", "SH-1002", json.RawMessage(strings.Replace(string(order), "1000", "3000", 1))); err == nil || !strings.Contains(err.Error(), "CUSTOMER 3000 NOT FOUND") {
		t.Fatalf("refused %v", err)
	}
	if got, err := inst.(writeguard.Reader).Read(ctx, "get-customer", "2000"); err != nil || !strings.Contains(string(got), "HOPPER INDUSTRIES") {
		t.Fatalf("read %s %v", got, err)
	}
	if _, err := inst.Commit(ctx, "cancel-order", "SH-1001#compensate", res); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Commit(ctx, "cancel-order", "SH-1001#compensate", res); err == nil || !strings.Contains(err.Error(), "ORDER NOT FOUND") {
		t.Fatalf("cancelled twice: %v", err)
	}
}

// The connection turgon legacy analyze drafts from pkg/legacy's sample
// source works as written: its copybooks are the programs' own, read from
// the COBOL, and its programs are called with them.
func TestJavaSidecarMainframeLegacyDraft(t *testing.T) {
	bin := os.Getenv("TURGON_TEST_CONNECTOR_MAINFRAME")
	if bin == "" {
		t.Skip("TURGON_TEST_CONNECTOR_MAINFRAME is not set (connectors: gradle :mainframe-fake:installDist)")
	}
	f, err := legacy.Analyze("../../legacy/testdata/src")
	if err != nil {
		t.Fatal(err)
	}
	d, err := legacy.MakeDraft(f, nil, legacy.DraftOptions{System: "zos-orders"})
	if err != nil {
		t.Fatal(err)
	}
	var conn struct {
		Spec struct {
			Config json.RawMessage `json:"config"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(d.Connection, &conn); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TURGON_MAINFRAME_TRANSPORT", "fake")
	sock := filepath.Join(t.TempDir(), "mf.sock")
	sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "zos-orders", Name: "mainframe", Version: "0.1.0", Runtime: "camel-java",
		SecretRef: "openbao://mainframe/zos-orders", Config: conn.Spec.Config}
	inst, err := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})(ctx, cfg, connector.StaticSecrets{"openbao://mainframe/zos-orders": "TURGON:pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for _, c := range inst.(connector.Checker).Check(ctx) {
		if !c.OK {
			t.Fatalf("check %+v", c)
		}
	}
	order := json.RawMessage(`{"CUST-NO": 1000, "ORD-DATE": 20261210, "LINE-COUNT": 1, "ORD-LINE": [{"ITEM-NO": "A200", "QTY": 1, "PRICE": 235}]}`)
	if res, err := inst.Commit(ctx, "ordcrt", "SH-2001", order); err != nil || !strings.Contains(string(res), `"ORDER-NO":"ORD0000001"`) {
		t.Fatalf("commit %s %v", res, err)
	}
	if got, err := inst.(writeguard.Reader).Read(ctx, "custinq", "2000"); err != nil || !strings.Contains(string(got), "HOPPER INDUSTRIES") {
		t.Fatalf("read %s %v", got, err)
	}
}
