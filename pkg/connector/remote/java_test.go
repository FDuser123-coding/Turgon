package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// sidecar starts the Camel/Java SAP ECC connector with its fake ECC
// (connectors/sap-ecc-fake, built with installDist) on a Unix socket.
func sidecar(t *testing.T, bin, sock string) *exec.Cmd {
	t.Helper()
	_ = os.Remove(sock)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "TURGON_CONNECTOR_LISTEN=unix://"+sock, "TURGON_CONNECTOR_TOKEN=tok")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	for i := 0; i < 300; i++ {
		if _, err := os.Stat(sock); err == nil {
			return cmd
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the sidecar did not open its socket")
	return nil
}

// TestJavaSidecar drives the Java connector over the protocol: the same
// path a worker takes. Set TURGON_TEST_CONNECTOR_SAP_ECC to the demo
// distribution's start script.
func TestJavaSidecar(t *testing.T) {
	bin := os.Getenv("TURGON_TEST_CONNECTOR_SAP_ECC")
	if bin == "" {
		t.Skip("TURGON_TEST_CONNECTOR_SAP_ECC is not set (connectors: gradle :sap-ecc-fake:installDist)")
	}
	sock := filepath.Join(t.TempDir(), "sap-ecc.sock")
	cmd := sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "sap-ecc", Name: "sap-ecc", Version: "0.5.0", Runtime: "camel-java",
		SecretRef: "openbao://sap/ecc/prod", Config: json.RawMessage(`{"rfc":{"provider":"fake","destination":{"ashost":"ecc-it"}},
			"changePointers":{"settleSeconds":0,"events":{"SalesOrder.Changed":{"messageType":"ZTURGON_ORDERS"},
				"SalesOrder.Ended":{"messageType":"ZTURGON_ORDERS","ended":true}}}}`)}
	inst, err := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})(ctx, cfg, connector.StaticSecrets{"openbao://sap/ecc/prod": "TURGON:pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	checks := inst.(connector.Checker).Check(ctx)
	for _, c := range checks {
		if !c.OK {
			t.Fatalf("check %+v", c)
		}
	}
	if !strings.Contains(checks[0].Detail, "sap-ecc 0.5.5") || !strings.Contains(checks[1].Detail, "fake ECC") {
		t.Fatalf("checks %+v", checks)
	}

	order := json.RawMessage(`{"customerId":"1000","orderDate":"2026-10-01","currency":"EUR","lines":[{"material":"M-7","quantity":2}]}`)
	prev, err := inst.Simulate(ctx, "create-sales-order", order)
	if err != nil || !strings.Contains(string(prev), `"testRun":true`) {
		t.Fatalf("simulate %s %v", prev, err)
	}
	res, err := inst.Commit(ctx, "create-sales-order", "006A", order)
	if err != nil || !strings.Contains(string(res), `"salesOrder":"0000012000"`) {
		t.Fatalf("commit %s %v", res, err)
	}
	if err := inst.(writeguard.Confirmer).Confirm(ctx, "create-sales-order", res); err != nil {
		t.Fatal(err)
	}
	if again, err := inst.Commit(ctx, "create-sales-order", "006A", order); err != nil || !strings.Contains(string(again), `"existing":true`) {
		t.Fatalf("retried create %s %v", again, err)
	}
	if _, err := inst.Commit(ctx, "create-sales-order", "K2", json.RawMessage(strings.Replace(string(order), `"1000"`, `"1002"`, 1))); !errors.Is(err, writeguard.ErrRejected) || !strings.Contains(err.Error(), "blocked for sales") {
		t.Fatalf("blocked customer: %v", err)
	}
	if _, err := inst.Commit(ctx, "create-sales-order", "K3", json.RawMessage(`{"customerId":"1000","lines":[]}`)); !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	rec, err := inst.(writeguard.Reader).Read(ctx, "get-customer", "1000")
	if err != nil || !strings.Contains(string(rec), "Ada Lovelace GmbH") {
		t.Fatalf("read %s %v", rec, err)
	}
	if _, err := inst.(writeguard.Reader).Read(ctx, "get-customer", "4711"); !errors.Is(err, writeguard.ErrNotFound) {
		t.Fatalf("read missing: %v", err)
	}
	// The saved order wrote a change pointer (BDCP2), polled as an event.
	src, ok := inst.(connector.Source)
	if !ok {
		t.Fatal("sap-ecc does not poll")
	}
	evs, err := src.Poll(ctx, "SalesOrder.Changed", 0, 10)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"objectId":"0000012000"`) ||
		!strings.Contains(string(evs[0].Payload), `"kind":"I"`) || evs[0].ID != fmt.Sprintf("BDCP2:ZTURGON_ORDERS:%d", evs[0].Position) {
		t.Fatalf("change pointers %+v %v", evs, err)
	}
	if more, err := src.Poll(ctx, "SalesOrder.Changed", evs[0].Position, 10); err != nil || len(more) != 0 {
		t.Fatalf("after the cursor %+v %v", more, err)
	}
	// The credit status a plugin proposes is the order's delivery block.
	blocked, err := inst.Commit(ctx, "update-sales-order", "CR-1", json.RawMessage(`{"id":"12000","creditStatus":"review"}`))
	if err != nil || !strings.Contains(string(blocked), `"deliveryBlock":"01"`) || !strings.Contains(string(blocked), `"previous":{"deliveryBlock":""}`) {
		t.Fatalf("update-sales-order %s %v", blocked, err)
	}
	if err := inst.(writeguard.Confirmer).Confirm(ctx, "update-sales-order", blocked); err != nil {
		t.Fatal(err)
	}
	if out, err := inst.Commit(ctx, "restore-sales-order", "CR-1#compensate", blocked); err != nil || !strings.Contains(string(out), `"restored":true`) {
		t.Fatalf("restore-sales-order %s %v", out, err)
	}

	// The sidecar restarts (and its fake ECC forgets everything): the
	// worker configures its instance again on the next call.
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	sidecar(t, bin, sock)
	var cancelled json.RawMessage
	for i := 0; i < 50; i++ { // the connection reconnects with backoff
		if cancelled, err = inst.Commit(ctx, "create-sales-order", "006B", order); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("after the restart: %v", err)
	}
	if out, err := inst.Commit(ctx, "cancel-sales-order", "006B#compensate", cancelled); err != nil || !strings.Contains(string(out), `"deleted":true`) {
		t.Fatalf("cancel %s %v", out, err)
	}
	// Orders ended (deleted or rejected) only: the deleted order is one
	// event, named by the order; a saved order still open is read past, a
	// skip the worker moves its cursor to.
	ended, err := inst.(connector.Source).Poll(ctx, "SalesOrder.Ended", 0, 10)
	if err != nil || len(ended) != 1 || ended[0].Skip || !strings.HasSuffix(ended[0].ID, ":deleted") ||
		!strings.Contains(string(ended[0].Payload), `"ended":"deleted"`) {
		t.Fatalf("ended orders %+v %v", ended, err)
	}
	if _, err := inst.Commit(ctx, "create-sales-order", "006C", order); err != nil {
		t.Fatal(err)
	}
	open, err := inst.(connector.Source).Poll(ctx, "SalesOrder.Ended", ended[0].Position, 10)
	if err != nil || len(open) != 1 || !open[0].Skip || open[0].Position <= ended[0].Position {
		t.Fatalf("an open order %+v %v", open, err)
	}
}

// TestJavaSidecarStream: ECC's order confirmations (ORDRSP IDocs) stream
// to the worker; one the worker does not store is sent again by SAP.
func TestJavaSidecarStream(t *testing.T) {
	bin := os.Getenv("TURGON_TEST_CONNECTOR_SAP_ECC")
	if bin == "" {
		t.Skip("TURGON_TEST_CONNECTOR_SAP_ECC is not set (connectors: gradle :sap-ecc-fake:installDist)")
	}
	sock := filepath.Join(t.TempDir(), "sap-ecc.sock")
	sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "sap-ecc", Name: "sap-ecc", Version: "0.5.0", Runtime: "camel-java", SecretRef: "s",
		Config: json.RawMessage(`{"rfc":{"provider":"fake","destination":{"ashost":"ecc-stream"}},
			"idoc":{"server":{"gwhost":"ecc-stream","gwserv":"sapgw00","progid":"TURGON_IDOC"},
			        "events":{"SalesOrder.Created":{"messageTypes":["ORDRSP"]}}}}`)}
	inst, err := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})(ctx, cfg, connector.StaticSecrets{"s": "TURGON:pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	st, ok := inst.(connector.Streamer)
	if !ok || !st.Streams("SalesOrder.Created") {
		t.Fatal("SalesOrder.Created does not stream")
	}
	order := json.RawMessage(`{"customerId":"1000","lines":[{"material":"M-7","quantity":2}]}`)

	// The first delivery fails (the inbox is away): not acknowledged, the
	// stream ends, and SAP keeps the IDoc.
	if _, err := inst.Commit(ctx, "create-sales-order", "006A", order); err != nil {
		t.Fatal(err)
	}
	fail := errors.New("the inbox is away")
	err = st.Stream(ctx, "SalesOrder.Created", nil, func([]connector.Event, []byte) error { return fail })
	if !errors.Is(err, fail) {
		t.Fatalf("first stream: %v", err)
	}

	// Reopened: SAP sends it again, then the next order's too.
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var got []connector.Event
	committed := false
	err = st.Stream(sctx, "SalesOrder.Created", nil, func(evs []connector.Event, _ []byte) error {
		got = append(got, evs...)
		if !committed {
			committed = true
			go func() { _, _ = inst.Commit(ctx, "create-sales-order", "006B", order) }()
		}
		if len(got) == 2 {
			cancel()
		}
		return nil
	})
	if len(got) != 2 {
		t.Fatalf("got %d events: %v", len(got), err)
	}
	var p struct {
		Idoc     map[string]string `json:"idoc"`
		Segments []struct {
			Segment string            `json:"segment"`
			Fields  map[string]string `json:"fields"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(got[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if got[0].ID != "ECCCLNT100/0000000000004711" || got[1].ID != "ECCCLNT100/0000000000004712" || p.Idoc["mestyp"] != "ORDRSP" ||
		p.Segments[0].Segment != "E1EDK01" || p.Segments[0].Fields["BELNR"] != "0000012000" {
		t.Fatalf("events %s %s %+v", got[0].ID, got[1].ID, p)
	}
}

// TestJavaSidecarDiscover: the worker reads what ECC holds through the
// sidecar (BAPI interfaces, dictionary structures, IDoc segments).
func TestJavaSidecarDiscover(t *testing.T) {
	bin := os.Getenv("TURGON_TEST_CONNECTOR_SAP_ECC")
	if bin == "" {
		t.Skip("TURGON_TEST_CONNECTOR_SAP_ECC is not set (connectors: gradle :sap-ecc-fake:installDist)")
	}
	sock := filepath.Join(t.TempDir(), "sap-ecc.sock")
	sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "sap-ecc", Name: "sap-ecc", Version: "0.5.0", Runtime: "camel-java", SecretRef: "s",
		Config: json.RawMessage(`{"rfc":{"provider":"fake","destination":{"ashost":"ecc-discover"}}}`)}
	inst, err := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})(ctx, cfg, connector.StaticSecrets{"s": "TURGON:pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	d, ok := inst.(connector.Discoverer)
	if !ok {
		t.Fatal("sap-ecc does not discover")
	}
	cat, err := d.Discover(ctx, []string{"IDOC:ORDERS05"})
	if err != nil {
		t.Fatal(err)
	}
	if cat.Connector != "sap-ecc" || cat.Endpoint != "sap-ecc" || cat.Version != "0.5.5" {
		t.Fatalf("catalog %s/%s %s", cat.Endpoint, cat.Connector, cat.Version)
	}
	hd, ok := cat.Object("BAPISDHD1")
	if !ok {
		t.Fatal("no BAPISDHD1")
	}
	if f, _ := hd.Field("PURCH_NO_C"); f.Length != 35 || f.Type != "CHAR" {
		t.Fatalf("PURCH_NO_C %+v", f)
	}
	if fn, _ := cat.Object("BAPI_SALESORDER_CREATEFROMDAT2"); fn.Kind != "function" {
		t.Fatalf("function %+v", fn)
	}
	if seg, _ := cat.Object("ORDERS05/E1EDK01"); seg.Kind != "idoc-segment" {
		t.Fatalf("segment %+v", seg)
	}
	used := false
	for _, u := range cat.Uses {
		used = used || (u.Object == "BAPISDHD1" && u.Field == "PURCH_NO_C" && u.By == "operation create-sales-order" && u.Creates)
	}
	if !used {
		t.Fatalf("uses %+v", cat.Uses)
	}
	if _, err := d.Discover(ctx, []string{"FUNCTION:Z_NOPE"}); err == nil {
		t.Fatal("an unknown function discovered")
	}
}
