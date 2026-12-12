package pgstore

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fduser123-coding/turgon/internal/pgtest"
)

// With the audit table owned by another role, as docs/security/threat-model.md
// recommends, Turgon's role still migrates and appends, but can no longer
// switch off the append-only triggers.
func TestAuditTableWithSeparateOwner(t *testing.T) {
	admin, schema := pgtest.Pool(t)
	ctx := context.Background()
	var super bool
	if err := admin.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil || !super {
		t.Skip("needs a superuser to create roles")
	}
	app, owner := "turgon_app_"+schema, "turgon_audit_owner_"+schema
	for _, q := range []string{
		fmt.Sprintf(`CREATE ROLE %s NOLOGIN`, app),
		fmt.Sprintf(`CREATE ROLE %s NOLOGIN`, owner),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, schema, app),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, owner),
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, r := range []string{app, owner} {
			admin.Exec(context.Background(), fmt.Sprintf(`DROP OWNED BY %s CASCADE`, r))
			admin.Exec(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, r))
		}
	})
	cfg, err := pgxpool.ParseConfig(os.Getenv("TURGON_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.ConnConfig.RuntimeParams["role"] = app
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first migration as %s: %v", app, err)
	}
	pool.Reset()
	for _, q := range []string{
		fmt.Sprintf(`ALTER TABLE turgon_audit OWNER TO %s`, owner),
		fmt.Sprintf(`ALTER FUNCTION turgon_audit_append_only() OWNER TO %s`, owner),
		fmt.Sprintf(`GRANT SELECT, INSERT ON turgon_audit TO %s`, app),
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migration with another owner: %v", err)
	}
	log := NewAuditLog(pool)
	for i := 0; i < 2; i++ {
		if _, err := log.Record("ops@acme.it", "write.committed", nil); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if _, err := log.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`ALTER TABLE turgon_audit DISABLE TRIGGER USER`, `DELETE FROM turgon_audit`, `DROP TABLE turgon_audit`} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("%s: allowed for Turgon's role", q)
		} else if !strings.Contains(err.Error(), "owner") && !strings.Contains(err.Error(), "append-only") && !strings.Contains(err.Error(), "permission") {
			t.Fatalf("%s: %v", q, err)
		}
	}
}
