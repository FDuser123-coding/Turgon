package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

// TestJavaSidecarDynamicsAX drives the Dynamics AX connector over the
// protocol against the fake AIF port: a create, its retry found by the
// purchase order number, the read back, and the saga's undo. Set
// TURGON_TEST_CONNECTOR_DYNAMICS_AX to the connector's start script and
// TURGON_TEST_FAKE_DYNAMICS_AX to the fake's.
func TestJavaSidecarDynamicsAX(t *testing.T) {
	bin, fake := os.Getenv("TURGON_TEST_CONNECTOR_DYNAMICS_AX"), os.Getenv("TURGON_TEST_FAKE_DYNAMICS_AX")
	if bin == "" || fake == "" {
		t.Skip("TURGON_TEST_CONNECTOR_DYNAMICS_AX and TURGON_TEST_FAKE_DYNAMICS_AX are not set (connectors: gradle :dynamics-ax:installDist :dynamics-ax-fake:installDist)")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	ax := exec.Command(fake, fmt.Sprint(port), `ACME\turgon`, "pw", "USMF")
	ax.Stdout, ax.Stderr = os.Stderr, os.Stderr
	if err := ax.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ax.Process.Kill(); _, _ = ax.Process.Wait() })
	for i := 0; ; i++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = c.Close()
			break
		}
		if i == 300 {
			t.Fatal("the fake AX did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	sock := filepath.Join(t.TempDir(), "ax.sock")
	sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "dynamics-ax-prod", Name: "dynamics-ax", Version: "0.1.0", Runtime: "camel-java",
		SecretRef: "openbao://dynamics-ax/aif",
		Config:    json.RawMessage(fmt.Sprintf(`{"url":"http://127.0.0.1:%d/MicrosoftDynamicsAXAif60/TurgonSales/xppservice.svc","company":"USMF"}`, port))}
	inst, err := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})(ctx, cfg, connector.StaticSecrets{"openbao://dynamics-ax/aif": `ACME\turgon:pw`})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for _, c := range inst.(connector.Checker).Check(ctx) {
		if !c.OK {
			t.Fatalf("check %+v", c)
		}
	}
	order := json.RawMessage(`{"customerAccount":"US-001","requestedDate":"2026-12-10","lines":[{"item":"D0001","quantity":2,"price":"90.00"}]}`)
	if prev, err := inst.Simulate(ctx, "create-sales-order", order); err != nil || !strings.Contains(string(prev), `"netValue":"180.00"`) {
		t.Fatalf("simulate %s %v", prev, err)
	}
	res, err := inst.Commit(ctx, "create-sales-order", "SH-1001", order)
	if err != nil || !strings.Contains(string(res), `"salesId":"SO-000001"`) {
		t.Fatalf("commit %s %v", res, err)
	}
	if err := inst.(writeguard.Confirmer).Confirm(ctx, "create-sales-order", res); err != nil {
		t.Fatal(err)
	}
	if again, err := inst.Commit(ctx, "create-sales-order", "SH-1001", order); err != nil || !strings.Contains(string(again), `"existing":true`) {
		t.Fatalf("retry %s %v", again, err)
	}
	if _, err := inst.Commit(ctx, "create-sales-order", "SH-1002", json.RawMessage(strings.Replace(string(order), "US-001", "US-999", 1))); err == nil ||
		!errors.Is(err, writeguard.ErrRejected) || !strings.Contains(err.Error(), "US-999 does not exist") {
		t.Fatalf("refused %v", err)
	}
	if _, err := inst.Commit(ctx, "delete-sales-order", "SH-1001#compensate", res); err != nil {
		t.Fatal(err)
	}
	if err := inst.(writeguard.Confirmer).Confirm(ctx, "create-sales-order", res); err == nil {
		t.Fatal("the deleted order is still read back")
	}
}
