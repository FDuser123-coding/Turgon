package sqldb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Each database gets its own placeholders, paging and procedure calls.
func TestDialects(t *testing.T) {
	e := Event{Table: "hr.v_hires", Position: "row_ver", ID: "employee_id", Columns: []string{"employee_id", "name"}}
	for d, want := range map[dialect]string{
		SQLServer: "SELECT TOP (@p2) row_ver, employee_id, name FROM hr.v_hires WHERE row_ver > @p1 ORDER BY row_ver",
		Oracle:    "SELECT row_ver, employee_id, name FROM hr.v_hires WHERE row_ver > :1 ORDER BY row_ver FETCH FIRST :2 ROWS ONLY",
		MySQL:     "SELECT row_ver, employee_id, name FROM hr.v_hires WHERE row_ver > ? ORDER BY row_ver LIMIT ?",
		Postgres:  "SELECT row_ver, employee_id, name FROM hr.v_hires WHERE row_ver > $1 ORDER BY row_ver LIMIT $2",
	} {
		if got := d.page(e); got != want {
			t.Errorf("%s page:\n got %s\nwant %s", d, got, want)
		}
	}
	for d, want := range map[dialect]string{
		SQLServer: "EXEC fin.post_journal @p1, @p2",
		Oracle:    "BEGIN fin.post_journal(:1, :2); END;",
		MySQL:     "CALL fin.post_journal(?, ?)",
	} {
		if got := d.call("fin.post_journal", 2); got != want {
			t.Errorf("%s call: %s", d, got)
		}
	}
	if got := dialect(SQLServer).selectByKey("dbo.orders", "doc_no", []string{"doc_no", "total"}); got != "SELECT doc_no, total FROM dbo.orders WHERE CAST(doc_no AS NVARCHAR(4000)) = @p1" {
		t.Error(got)
	}
}

// Names come only from configuration, and only plain names pass: no
// configuration can smuggle SQL into a statement.
func TestNamesMustBePlain(t *testing.T) {
	good := Config{Dialect: SQLServer, Operations: map[string]Operation{
		"create": {Action: "insert", Table: "dbo.Orders", Key: "DocNo", Columns: []string{"DocNo", "Total$"}},
		"post":   {Action: "call", Procedure: "fin.post_journal", Key: "batch", Columns: []string{"batch", "amount"}},
	}, Events: map[string]Event{"Hired": {Table: "hr.v_hires", Position: "rv", Columns: []string{"id"}}}}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]Config{
		"table":     {Dialect: MySQL, Operations: map[string]Operation{"x": {Action: "insert", Table: "t; DROP TABLE t", Key: "k", Columns: []string{"k"}}}},
		"column":    {Dialect: MySQL, Operations: map[string]Operation{"x": {Action: "insert", Table: "t", Key: "k", Columns: []string{"a) VALUES (1); --"}}}},
		"key":       {Dialect: MySQL, Operations: map[string]Operation{"x": {Action: "select", Table: "t", Key: "k OR 1=1"}}},
		"set":       {Dialect: MySQL, Operations: map[string]Operation{"x": {Action: "update", Table: "t", Key: "k", Set: map[string]any{"a=1,b": 2}}}},
		"procedure": {Dialect: Oracle, Operations: map[string]Operation{"x": {Action: "call", Procedure: "p(1); x", Key: "k", Columns: []string{"k"}}}},
		"event":     {Dialect: Postgres, Events: map[string]Event{"E": {Table: "t", Position: "id) OR (1=1", Columns: []string{"a"}}}},
		"dialect":   {Dialect: "db2"},
		"quoted":    {Dialect: Postgres, Operations: map[string]Operation{"x": {Action: "select", Table: `"t"`, Key: "k"}}},
	} {
		if err := c.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Amounts keep every digit, and nested values travel as JSON text.
func TestValuesKeepNumbersExact(t *testing.T) {
	v, err := values(Operation{Key: "docNo", Set: map[string]any{"status": "new"}},
		json.RawMessage(`{"docNo":"SO-1","netValue":12345678901234567.89,"lines":[{"qty":2}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if v["net_value"] != "12345678901234567.89" || v["lines"] != `[{"qty":2}]` || v["status"] != "new" || v["doc_no"] != "SO-1" {
		t.Fatalf("%v", v)
	}
	if _, err := values(Operation{Key: "k"}, json.RawMessage(`[1]`)); !errors.Is(err, writeguard.ErrInvalid) {
		t.Fatal(err)
	}
}

// The connector against a real database: each one the environment names.
func TestAgainstDatabases(t *testing.T) {
	dbs := map[string]struct{ env, ddl string }{
		Postgres: {"TURGON_TEST_DATABASE_URL", `
			DROP TABLE IF EXISTS sqlconn_orders; DROP TABLE IF EXISTS sqlconn_hires;
			CREATE TABLE sqlconn_orders (doc_no varchar(20) PRIMARY KEY, customer varchar(20) NOT NULL, net_value numeric(18,2), status varchar(10) DEFAULT 'open');
			CREATE TABLE sqlconn_hires (seq bigserial PRIMARY KEY, employee_id varchar(10), name varchar(50));
			INSERT INTO sqlconn_hires (employee_id, name) VALUES ('E1','Ada'),('E2','Grace'),('E3','Linus');`},
		MySQL: {"TURGON_TEST_MYSQL_DSN", `
			DROP TABLE IF EXISTS sqlconn_orders; DROP TABLE IF EXISTS sqlconn_hires;
			CREATE TABLE sqlconn_orders (doc_no varchar(20) PRIMARY KEY, customer varchar(20) NOT NULL, net_value decimal(18,2), status varchar(10) DEFAULT 'open');
			CREATE TABLE sqlconn_hires (seq bigint AUTO_INCREMENT PRIMARY KEY, employee_id varchar(10), name varchar(50));
			INSERT INTO sqlconn_hires (employee_id, name) VALUES ('E1','Ada'),('E2','Grace'),('E3','Linus');`},
	}
	for d, db := range dbs {
		t.Run(d, func(t *testing.T) {
			dsn := os.Getenv(db.env)
			if dsn == "" {
				t.Skip(db.env + " is not set")
			}
			raw, err := sql.Open(driverOf(d), dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			for _, stmt := range strings.Split(db.ddl, ";") {
				if strings.TrimSpace(stmt) == "" {
					continue
				}
				if _, err := raw.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			cfg := Config{Dialect: d, Operations: map[string]Operation{
				"create-order": {Action: "insert", Table: "sqlconn_orders", Key: "doc_no", Columns: []string{"doc_no", "customer", "net_value"}},
				"close-order":  {Action: "update", Table: "sqlconn_orders", Key: "doc_no", Set: map[string]any{"status": "closed"}},
				"get-order":    {Action: "select", Table: "sqlconn_orders", Key: "doc_no", Columns: []string{"customer", "net_value", "status"}},
			}, Events: map[string]Event{"Hired": {Table: "sqlconn_hires", Position: "seq", ID: "employee_id", Columns: []string{"employee_id", "name"}}}}
			if err := cfg.validate(); err != nil {
				t.Fatal(err)
			}
			c := New(raw, cfg)
			ctx := context.Background()
			order := json.RawMessage(`{"docNo":"SO-1","customer":"C-100","netValue":1234567890123.45}`)

			// A dry run writes nothing; a constraint violation is invalid input.
			if _, err := c.Simulate(ctx, "create-order", order); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Read(ctx, "get-order", "SO-1"); !errors.Is(err, writeguard.ErrNotFound) {
				t.Fatalf("the dry run wrote: %v", err)
			}
			if _, err := c.Commit(ctx, "create-order", "k", json.RawMessage(`{"docNo":"SO-9"}`)); !errors.Is(err, writeguard.ErrInvalid) {
				t.Fatalf("a missing NOT NULL customer: %v", err)
			}
			res, err := c.Commit(ctx, "create-order", "k", order)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(res), `"1234567890123.45"`) {
				t.Fatalf("the amount was rounded: %s", res)
			}
			// A retried insert returns the row its first try wrote.
			again, err := c.Commit(ctx, "create-order", "k", order)
			if err != nil || string(again) != string(res) {
				t.Fatalf("retry: %s %v", again, err)
			}
			var n int
			_ = raw.QueryRow("SELECT COUNT(*) FROM sqlconn_orders").Scan(&n)
			if n != 1 {
				t.Fatalf("%d rows", n)
			}
			if err := c.Confirm(ctx, "create-order", res); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Commit(ctx, "close-order", "k", json.RawMessage(`{"docNo":"SO-1"}`)); err != nil {
				t.Fatal(err)
			}
			got, err := c.Read(ctx, "get-order", "SO-1")
			if err != nil || !strings.Contains(string(got), `"status":"closed"`) {
				t.Fatalf("read: %s %v", got, err)
			}
			if _, err := c.Commit(ctx, "close-order", "k", json.RawMessage(`{"docNo":"SO-404"}`)); !errors.Is(err, writeguard.ErrInvalid) {
				t.Fatalf("closing a missing order: %v", err)
			}

			evs, err := c.Poll(ctx, "Hired", 0, 2)
			if err != nil || len(evs) != 2 || evs[0].ID != "E1" || !strings.Contains(string(evs[1].Payload), `"name":"Grace"`) {
				t.Fatalf("poll: %+v %v", evs, err)
			}
			rest, err := c.Poll(ctx, "Hired", evs[1].Position, 10)
			if err != nil || len(rest) != 1 || rest[0].ID != "E3" {
				t.Fatalf("poll after: %+v %v", rest, err)
			}
			for _, r := range c.Check(ctx) {
				if !r.OK {
					t.Errorf("check %s: %s", r.Name, r.Detail)
				}
			}
			bad := New(raw, Config{Dialect: d, Operations: map[string]Operation{"x": {Action: "select", Table: "sqlconn_missing", Key: "k"}}})
			if rs := bad.Check(ctx); len(rs) != 2 || rs[1].OK {
				t.Fatalf("a missing table passed: %+v", rs)
			}
		})
	}
}
