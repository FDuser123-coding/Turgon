package remote

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// TestCppSidecar drives the C++ SDK's reference connector, file-ledger,
// over the protocol: the path a worker takes. Set
// TURGON_TEST_CONNECTOR_FILE_LEDGER to its binary (connectors-cpp, built
// with CMake).
func TestCppSidecar(t *testing.T) {
	bin := os.Getenv("TURGON_TEST_CONNECTOR_FILE_LEDGER")
	if bin == "" {
		t.Skip("TURGON_TEST_CONNECTOR_FILE_LEDGER is not set (connectors-cpp: cmake --build)")
	}
	dir := t.TempDir()
	sock := filepath.Join(dir, "ledger.sock")
	ledger := filepath.Join(dir, "orders.jsonl")
	cmd := sidecar(t, bin, sock)
	pool := NewPool()
	defer pool.Close()
	ctx := context.Background()
	cfg := compiler.ConnectorConfig{Endpoint: "ledger", Name: "file-ledger", Version: "0.1.0", Runtime: "cpp",
		Config: json.RawMessage(`{"path":"` + ledger + `"}`)}
	factory := pool.Factory(Address{Target: "unix://" + sock, Token: "tok"})
	inst, err := factory(ctx, cfg, connector.StaticSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	for _, c := range inst.(connector.Checker).Check(ctx) {
		if !c.OK {
			t.Fatalf("check %+v", c)
		}
	}
	order := json.RawMessage(`{"orderNo":"SO-1","amount":1234.56,"lines":[{"sku":"A","qty":2}]}`)
	prev, err := inst.Simulate(ctx, "append", order)
	if err != nil || !strings.Contains(string(prev), `"dryRun":true`) {
		t.Fatalf("simulate %s %v", prev, err)
	}
	res, err := inst.Commit(ctx, "append", "K1", order)
	if err != nil || !strings.Contains(string(res), `"id":1`) {
		t.Fatalf("commit %s %v", res, err)
	}
	if err := inst.(writeguard.Confirmer).Confirm(ctx, "append", res); err != nil {
		t.Fatal(err)
	}
	// A retried write returns the line it already wrote.
	again, err := inst.Commit(ctx, "append", "K1", order)
	if err != nil || !strings.Contains(string(again), `"existing":true`) || !strings.Contains(string(again), `"id":1`) {
		t.Fatalf("retry %s %v", again, err)
	}
	if _, err := inst.Commit(ctx, "append", "K2", json.RawMessage(`{"orderNo":"SO-2"}`)); err != nil {
		t.Fatal(err)
	}
	rec, err := inst.(writeguard.Reader).Read(ctx, "get", "1")
	if err != nil || !strings.Contains(string(rec), `"amount":1234.56`) {
		t.Fatalf("read %s %v", rec, err)
	}
	if _, err := inst.(writeguard.Reader).Read(ctx, "get", "9"); !errors.Is(err, writeguard.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := inst.Commit(ctx, "append", "K3", json.RawMessage(`[]`)); !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	// An amount a double cannot keep is refused, not rounded.
	if _, err := inst.Commit(ctx, "append", "K4", json.RawMessage(`{"amount":12345678901234567.89}`)); !errors.Is(err, writeguard.ErrInvalid) || !strings.Contains(err.Error(), "send it as a string") {
		t.Fatalf("precision: %v", err)
	}
	src := inst.(connector.Source)
	evs, err := src.Poll(ctx, "Appended", 0, 10)
	if err != nil || len(evs) != 2 || evs[0].ID != "line:1" || evs[1].Position != 2 || !strings.Contains(string(evs[1].Payload), "SO-2") {
		t.Fatalf("poll %+v %v", evs, err)
	}
	if more, err := src.Poll(ctx, "Appended", 2, 10); err != nil || len(more) != 0 {
		t.Fatalf("after the cursor %+v %v", more, err)
	}
	lines, _ := os.ReadFile(ledger)
	if strings.Count(string(lines), "\n") != 2 {
		t.Fatalf("ledger:\n%s", lines)
	}

	// The sidecar restarts: its instances are gone, and the worker configures again on ABORTED.
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	sidecar(t, bin, sock)
	if again, err := inst.Commit(ctx, "append", "K1", order); err != nil || !strings.Contains(string(again), `"existing":true`) {
		t.Fatalf("after a restart %s %v", again, err)
	}
	// Without the token, nothing.
	bad, err := pool.Factory(Address{Target: "unix://" + sock, Token: "wrong"})(ctx, cfg, connector.StaticSecrets{})
	if err == nil {
		bad.Close()
		t.Fatal("configured without the right token")
	}
}
