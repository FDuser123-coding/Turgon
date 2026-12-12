package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/internal/pgtest"
	"github.com/fduser123-coding/turgon/pkg/signing"
	"github.com/fduser123-coding/turgon/pkg/store/pgstore"
)

func runAudit(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := auditCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestAuditAnchorCatchesRewrittenLog(t *testing.T) {
	pool, schema := pgtest.Pool(t)
	ctx := context.Background()
	if err := pgstore.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := pgtest.URL(t, schema)
	dir := t.TempDir()
	priv, pub, err := signing.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyFile, pubFile, anchors := filepath.Join(dir, "a.key"), filepath.Join(dir, "a.pub"), filepath.Join(dir, "anchors.jsonl")
	os.WriteFile(keyFile, priv, 0o600)
	os.WriteFile(pubFile, pub, 0o644)

	log := pgstore.NewAuditLog(pool)
	for _, a := range []string{"write.approved", "write.committed", "write.approved"} {
		if _, err := log.Record("ops@acme.it", a, map[string]string{"run": "r1"}); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := runAudit(t, "anchor", "--database-url", db, "--key", keyFile, "--out", anchors); err != nil || !strings.Contains(out, "anchored entry 3") {
		t.Fatalf("anchor: %q %v", out, err)
	}
	if _, err := log.Record("ops@acme.it", "write.committed", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runAudit(t, "anchor", "--database-url", db, "--key", keyFile, "--out", anchors); err != nil {
		t.Fatal(err)
	}
	verify := []string{"verify", "--database-url", db, "--anchors", anchors, "--public-key", pubFile}
	if out, err := runAudit(t, verify...); err != nil || !strings.Contains(out, "2 anchors honoured") {
		t.Fatalf("honest verify: %q %v", out, err)
	}

	// The table's owner switches off the append-only trigger and cuts off
	// the last entry: the chain that is left is still valid, but the anchor
	// of entry 4 is no longer met.
	if _, err := pool.Exec(ctx, `ALTER TABLE turgon_audit DISABLE TRIGGER USER; DELETE FROM turgon_audit WHERE seq = 4`); err != nil {
		t.Fatal(err)
	}
	if out, err := runAudit(t, "verify", "--database-url", db); err != nil {
		t.Fatalf("plain chain check should still pass on the truncated log: %q %v", out, err)
	}
	if _, err := runAudit(t, verify...); err == nil || !strings.Contains(err.Error(), "entries were removed") {
		t.Fatalf("truncated log: %v", err)
	}

	// Without the public key, --anchors is refused rather than ignored.
	if _, err := runAudit(t, "verify", "--database-url", db, "--anchors", anchors); err == nil {
		t.Fatal("--anchors without --public-key accepted")
	}
}

func TestRevokeSessionsCommandIsAudited(t *testing.T) {
	pool, schema := pgtest.Pool(t)
	ctx := context.Background()
	if err := pgstore.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := pgtest.URL(t, schema)
	before := time.Now().Add(-time.Minute)
	cmd := revokeSessionsCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--database-url", db, "--user", "Olga@acme.it", "--by", "security@acme.it"})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if revoked, err := pgstore.New(pool).SessionRevoked(ctx, "any", "olga@acme.it", before); err != nil || !revoked {
		t.Fatalf("revoked=%v %v", revoked, err)
	}
	if revoked, _ := pgstore.New(pool).SessionRevoked(ctx, "any", "olga@acme.it", time.Now().Add(time.Minute)); revoked {
		t.Fatal("a later sign-in is revoked too")
	}
	entries, err := pgstore.NewAuditLog(pool).Tail(ctx, 1)
	if err != nil || len(entries) != 1 || entries[0].Action != "console.sessions.revoked" || entries[0].Actor != "security@acme.it" {
		t.Fatalf("audit %+v %v", entries, err)
	}
}
