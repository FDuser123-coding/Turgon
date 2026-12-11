// Package sqldb is the generic SQL database connector ("sql"): SQL Server,
// Oracle, MySQL and MariaDB, and PostgreSQL through database/sql. It is how
// large companies' in-house systems are usually reached: their own tables,
// views and stored procedures.
//
// Table, view, procedure and column names come only from the connection's
// configuration and must be plain identifiers (letters, digits, _ $ #,
// optionally schema-qualified); they are checked when the connector starts
// and never quoted from data. Every value travels as a bound parameter.
//
// Writes are idempotent by a key column: an insert whose key is already
// there returns that row instead of writing a second one. Simulate runs the
// write in a transaction and rolls it back, so the database's constraints
// and triggers judge it. Events are read from a table or view by an
// increasing integer position column (an identity, a sequence, SQL
// Server's rowversion cast to bigint, or a view that exposes one).
package sqldb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"  // mysql, mariadb
	_ "github.com/jackc/pgx/v5/stdlib"  // pgx (postgres)
	_ "github.com/microsoft/go-mssqldb" // sqlserver
	_ "github.com/sijms/go-ora/v2"      // oracle

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/connector/postgres"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Name is the connector name this package implements.
const Name = "sql"

// Dialects the connector speaks.
const (
	SQLServer = "sqlserver"
	Oracle    = "oracle"
	MySQL     = "mysql"
	Postgres  = "postgres"
)

// Config is Connection.spec.config.
type Config struct {
	// Dialect is sqlserver, oracle, mysql (also MariaDB) or postgres. The
	// secret is the driver's connection string for it.
	Dialect    string               `json:"dialect"`
	Operations map[string]Operation `json:"operations,omitempty"`
	Events     map[string]Event     `json:"events,omitempty"`
}

// Operation binds a manifest operation to a table or a procedure.
type Operation struct {
	// Action is insert, update, select (a read by key) or call (a stored
	// procedure, whose parameters are Columns in order).
	Action string `json:"action"`
	Table  string `json:"table,omitempty"`
	// Procedure is the stored procedure a call runs. It must be
	// idempotent on the key it is given: a retried call repeats it.
	Procedure string `json:"procedure,omitempty"`
	// Key identifies a row; an insert's key must be unique.
	Key string `json:"key"`
	// Columns are written from the payload, whose fields match in
	// snake_case (netValue fills net_value); for a select, the columns
	// returned.
	Columns []string `json:"columns,omitempty"`
	// Set assigns fixed values on insert or update.
	Set map[string]any `json:"set,omitempty"`
}

// Event reads new rows of a table or view.
type Event struct {
	Table string `json:"table"`
	// Position is an increasing integer column; rows are read past the
	// last position read.
	Position string `json:"position"`
	// ID is the column that identifies the record (default Position).
	ID string `json:"id,omitempty"`
	// Columns are the columns in the event's payload, named as here.
	Columns []string `json:"columns"`
}

var identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$#]{0,127}(\.[A-Za-z_][A-Za-z0-9_$#]{0,127}){0,2}$`)

func checkIdent(what, s string) error {
	if !identRE.MatchString(s) {
		return fmt.Errorf("%s %q is not a plain name (letters, digits, _ $ #, schema.table)", what, s)
	}
	return nil
}

func checkColumns(what string, cols []string) error {
	for _, c := range cols {
		if strings.Contains(c, ".") {
			return fmt.Errorf("%s %q: a column has no schema", what, c)
		}
		if err := checkIdent(what, c); err != nil {
			return err
		}
	}
	return nil
}

func (op Operation) validate() error {
	switch op.Action {
	case "insert", "update", "select":
		if err := checkIdent("table", op.Table); err != nil {
			return err
		}
	case "call":
		if err := checkIdent("procedure", op.Procedure); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown action %q (insert, update, select or call)", op.Action)
	}
	if err := checkColumns("key", []string{op.Key}); err != nil {
		return err
	}
	if err := checkColumns("column", op.Columns); err != nil {
		return err
	}
	for k := range op.Set {
		if err := checkColumns("column", []string{k}); err != nil {
			return err
		}
	}
	if (op.Action == "insert" || op.Action == "call") && len(op.Columns) == 0 {
		return fmt.Errorf("%s needs columns", op.Action)
	}
	if op.Action == "update" && len(op.Columns) == 0 && len(op.Set) == 0 {
		return errors.New("update needs columns or set")
	}
	return nil
}

func (e Event) validate() error {
	if err := checkIdent("table", e.Table); err != nil {
		return err
	}
	if len(e.Columns) == 0 {
		return errors.New("events need columns")
	}
	return checkColumns("column", append([]string{e.Position, e.idCol()}, e.Columns...))
}

func (e Event) idCol() string {
	if e.ID != "" {
		return e.ID
	}
	return e.Position
}

func (c Config) validate() error {
	switch c.Dialect {
	case SQLServer, Oracle, MySQL, Postgres:
	default:
		return fmt.Errorf("dialect must be sqlserver, oracle, mysql or postgres, got %q", c.Dialect)
	}
	for name, op := range c.Operations {
		if err := op.validate(); err != nil {
			return fmt.Errorf("operation %s: %w", name, err)
		}
	}
	for name, ev := range c.Events {
		if err := ev.validate(); err != nil {
			return fmt.Errorf("event %s: %w", name, err)
		}
	}
	return nil
}

func driverOf(dialect string) string {
	switch dialect {
	case Postgres:
		return "pgx"
	default:
		return dialect
	}
}

// Factory builds the connector. The secret is the connection string.
func Factory(ctx context.Context, cfg compiler.ConnectorConfig, secrets connector.SecretResolver) (connector.Instance, error) {
	var c Config
	if len(cfg.Config) > 0 {
		if err := json.Unmarshal(cfg.Config, &c); err != nil {
			return nil, fmt.Errorf("sql %s: config: %w", cfg.Endpoint, err)
		}
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("sql %s: %w", cfg.Endpoint, err)
	}
	dsn, err := secrets.Resolve(ctx, cfg.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("sql %s: %w", cfg.Endpoint, err)
	}
	db, err := sql.Open(driverOf(c.Dialect), dsn)
	if err != nil {
		return nil, fmt.Errorf("sql %s: the connection string in %s is not one the %s driver reads", cfg.Endpoint, cfg.SecretRef, c.Dialect) // never echo it
	}
	if n := cfg.Limits.MaxConcurrentCalls; n > 0 {
		db.SetMaxOpenConns(n)
		db.SetMaxIdleConns(n)
	}
	db.SetConnMaxIdleTime(5 * time.Minute)
	return New(db, c), nil
}

// Conn is a connector instance.
type Conn struct {
	db  *sql.DB
	cfg Config
	d   dialect
}

// New wraps an open database.
func New(db *sql.DB, cfg Config) *Conn {
	return &Conn{db: db, cfg: cfg, d: dialect(cfg.Dialect)}
}

var (
	_ connector.Instance   = (*Conn)(nil)
	_ connector.Source     = (*Conn)(nil)
	_ connector.Checker    = (*Conn)(nil)
	_ writeguard.Confirmer = (*Conn)(nil)
	_ writeguard.Reader    = (*Conn)(nil)
)

func (c *Conn) Close() { _ = c.db.Close() }

// dialect writes the SQL each database expects.
type dialect string

// arg is the n-th (1-based) bind parameter.
func (d dialect) arg(n int) string {
	switch d {
	case Postgres:
		return "$" + strconv.Itoa(n)
	case SQLServer:
		return "@p" + strconv.Itoa(n)
	case Oracle:
		return ":" + strconv.Itoa(n)
	default:
		return "?"
	}
}

func (d dialect) args(from, n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = d.arg(from + i)
	}
	return strings.Join(out, ", ")
}

// selectByKey reads one row by its key, compared as text so a key column of
// any type matches the key a payload carries.
func (d dialect) selectByKey(table, key string, cols []string) string {
	return fmt.Sprintf("SELECT %s FROM %s WHERE %s = %s", strings.Join(cols, ", "), table, d.asText(key), d.arg(1))
}

func (d dialect) asText(col string) string {
	switch d {
	case Postgres:
		return col + "::text"
	case SQLServer:
		return "CAST(" + col + " AS NVARCHAR(4000))"
	case Oracle:
		return "TO_CHAR(" + col + ")"
	default:
		return "CAST(" + col + " AS CHAR)"
	}
}

// page reads up to limit rows after a position, in position order.
func (d dialect) page(e Event) string {
	cols := uniq(append([]string{e.Position, e.idCol()}, e.Columns...))
	where := fmt.Sprintf("%s > %s", e.Position, d.arg(1))
	switch d {
	case SQLServer:
		return fmt.Sprintf("SELECT TOP (%s) %s FROM %s WHERE %s ORDER BY %s", d.arg(2), strings.Join(cols, ", "), e.Table, where, e.Position)
	case Oracle:
		return fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s FETCH FIRST %s ROWS ONLY", strings.Join(cols, ", "), e.Table, where, e.Position, d.arg(2))
	default:
		return fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s LIMIT %s", strings.Join(cols, ", "), e.Table, where, e.Position, d.arg(2))
	}
}

func (d dialect) call(proc string, n int) string {
	switch d {
	case SQLServer:
		return fmt.Sprintf("EXEC %s %s", proc, d.args(1, n))
	case Oracle:
		return fmt.Sprintf("BEGIN %s(%s); END;", proc, d.args(1, n))
	default:
		return fmt.Sprintf("CALL %s(%s)", proc, d.args(1, n))
	}
}

func (d dialect) ping() string {
	if d == Oracle {
		return "SELECT 1 FROM DUAL"
	}
	return "SELECT 1"
}

func uniq(cols []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range cols {
		k := strings.ToLower(c)
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	return out
}

func (c *Conn) operation(name string) (Operation, error) {
	op, ok := c.cfg.Operations[name]
	if !ok {
		return Operation{}, fmt.Errorf("sql: operation %q is not configured on this connection", name)
	}
	return op, nil
}

// values are the payload's fields by snake_case column name, Set applied
// last. Numbers stay exact (decoded as json.Number, bound as text); objects
// and arrays are bound as JSON text.
func values(op Operation, payload json.RawMessage) (map[string]any, error) {
	var in map[string]any
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("%w: payload must be a JSON object: %v", writeguard.ErrInvalid, err)
	}
	out := make(map[string]any, len(in)+len(op.Set))
	for k, v := range in {
		out[strings.ToLower(postgres.Snake(k))] = v
	}
	for k, v := range op.Set {
		out[strings.ToLower(k)] = v
	}
	for k, v := range out {
		switch t := v.(type) {
		case json.Number:
			out[k] = t.String()
		case map[string]any, []any:
			b, _ := json.Marshal(t)
			out[k] = string(b)
		}
	}
	return out, nil
}

func keyOf(op Operation, vals map[string]any) (string, error) {
	v, ok := vals[strings.ToLower(op.Key)]
	if !ok || v == nil {
		return "", fmt.Errorf("%w: the payload has no %s, the key", writeguard.ErrInvalid, op.Key)
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	default:
		return fmt.Sprint(t), nil
	}
}

type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// readRow reads the row with a key, as JSON with the columns named as
// configured (all of the operation's columns and its key).
func (c *Conn) readRow(ctx context.Context, q querier, op Operation, key string) (json.RawMessage, error) {
	cols := uniq(append([]string{op.Key}, op.Columns...))
	for k := range op.Set {
		cols = uniq(append(cols, k))
	}
	rows, err := q.QueryContext(ctx, c.d.selectByKey(op.Table, op.Key, cols), key)
	if err != nil {
		return nil, fmt.Errorf("sql: read %s: %w", op.Table, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, writeguard.ErrNotFound
	}
	row, err := scan(rows, cols)
	if err != nil {
		return nil, err
	}
	return json.Marshal(row)
}

// scan reads the current row into a map named by cols, in order.
func scan(rows *sql.Rows, cols []string) (map[string]any, error) {
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(cols))
	for i, col := range cols {
		out[col] = jsonValue(vals[i])
	}
	return out, nil
}

// jsonValue turns what a driver returns into a JSON value; decimals the
// drivers return as text or bytes stay text, so no amount is rounded.
func jsonValue(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	case fmt.Stringer:
		return t.String()
	default:
		return t
	}
}

// Read returns the row a select operation names by its key.
func (c *Conn) Read(ctx context.Context, name, id string) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	if op.Action != "select" {
		return nil, fmt.Errorf("sql: operation %q is a %s, not a read", name, op.Action)
	}
	return c.readRow(ctx, c.db, op, id)
}

// exec performs a write in q and returns the row as written.
func (c *Conn) exec(ctx context.Context, q querier, op Operation, payload json.RawMessage) (json.RawMessage, error) {
	vals, err := values(op, payload)
	if err != nil {
		return nil, err
	}
	key, err := keyOf(op, vals)
	if err != nil {
		return nil, err
	}
	switch op.Action {
	case "insert":
		// A retried insert finds the row its first try wrote.
		if row, err := c.readRow(ctx, q, op, key); err == nil {
			return row, nil
		} else if !errors.Is(err, writeguard.ErrNotFound) {
			return nil, err
		}
		cols := []string{}
		args := []any{}
		for _, col := range uniq(append(append([]string{}, op.Columns...), sortedKeys(op.Set)...)) {
			if v, ok := vals[strings.ToLower(col)]; ok {
				cols = append(cols, col)
				args = append(args, v)
			}
		}
		if !contains(cols, op.Key) {
			cols, args = append(cols, op.Key), append(args, key)
		}
		stmt := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", op.Table, strings.Join(cols, ", "), c.d.args(1, len(cols)))
		if _, err := q.ExecContext(ctx, stmt, args...); err != nil {
			return nil, c.classify(fmt.Errorf("sql: insert %s: %w", op.Table, err))
		}
		return c.readRow(ctx, q, op, key)
	case "update":
		var sets []string
		var args []any
		for _, col := range uniq(append(append([]string{}, op.Columns...), sortedKeys(op.Set)...)) {
			if v, ok := vals[strings.ToLower(col)]; ok {
				args = append(args, v)
				sets = append(sets, fmt.Sprintf("%s = %s", col, c.d.arg(len(args))))
			}
		}
		if len(sets) == 0 {
			return nil, fmt.Errorf("%w: the payload sets none of %s", writeguard.ErrInvalid, strings.Join(op.Columns, ", "))
		}
		args = append(args, key)
		stmt := fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s", op.Table, strings.Join(sets, ", "), c.d.asText(op.Key), c.d.arg(len(args)))
		res, err := q.ExecContext(ctx, stmt, args...)
		if err != nil {
			return nil, c.classify(fmt.Errorf("sql: update %s: %w", op.Table, err))
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return nil, fmt.Errorf("%w: %s has no row with %s = %s", writeguard.ErrInvalid, op.Table, op.Key, key)
		}
		return c.readRow(ctx, q, op, key)
	case "call":
		args := make([]any, len(op.Columns))
		for i, col := range op.Columns {
			args[i] = vals[strings.ToLower(col)]
		}
		if _, err := q.ExecContext(ctx, c.d.call(op.Procedure, len(args)), args...); err != nil {
			return nil, c.classify(fmt.Errorf("sql: call %s: %w", op.Procedure, err))
		}
		return json.Marshal(map[string]any{"called": op.Procedure, op.Key: key})
	default:
		return nil, fmt.Errorf("sql: %s is a read, not a write", op.Action)
	}
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// classify marks errors that retrying cannot fix (bad data, a constraint)
// as invalid writes, by the SQLSTATE or the vendor's error number.
func (c *Conn) classify(err error) error {
	msg := err.Error()
	for _, code := range permanentCodes[c.d] {
		if strings.Contains(msg, code) {
			return fmt.Errorf("%w: %v", writeguard.ErrInvalid, err)
		}
	}
	return err
}

// permanentCodes are vendor error texts for data and constraint errors.
var permanentCodes = map[dialect][]string{
	Postgres:  {"SQLSTATE 22", "SQLSTATE 23"},
	SQLServer: {"mssql: Violation", "mssql: Cannot insert", "mssql: Conversion failed", "mssql: Arithmetic overflow", "mssql: String or binary data would be truncated", "The INSERT statement conflicted", "The UPDATE statement conflicted"},
	Oracle:    {"ORA-00001", "ORA-01400", "ORA-01722", "ORA-12899", "ORA-02291", "ORA-01438", "ORA-01840"},
	MySQL:     {"Error 1062", "Error 1048", "Error 1364", "Error 1366", "Error 1406", "Error 1452", "Error 1264", "Error 1292"},
}

// Simulate runs the write and rolls it back.
func (c *Conn) Simulate(ctx context.Context, name string, payload json.RawMessage) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := c.exec(ctx, tx, op, payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"mode": "rollback", "row": row})
}

// Commit performs the write in a transaction.
func (c *Conn) Commit(ctx context.Context, name, _ string, payload json.RawMessage) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := c.exec(ctx, tx, op, payload)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return row, nil
}

// Confirm reads a written row back.
func (c *Conn) Confirm(ctx context.Context, name string, result json.RawMessage) error {
	op, err := c.operation(name)
	if err != nil || op.Action == "call" {
		return err
	}
	var row map[string]any
	dec := json.NewDecoder(strings.NewReader(string(result)))
	dec.UseNumber()
	if err := dec.Decode(&row); err != nil {
		return err
	}
	key, err := keyOf(Operation{Key: op.Key}, lowerKeys(row))
	if err != nil {
		return err
	}
	_, err = c.readRow(ctx, c.db, op, key)
	if errors.Is(err, writeguard.ErrNotFound) {
		return fmt.Errorf("row %s = %s not found", op.Key, key)
	}
	return err
}

func lowerKeys(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if n, ok := v.(json.Number); ok {
			v = n.String()
		}
		out[strings.ToLower(k)] = v
	}
	return out
}

// Poll reads rows past a position.
func (c *Conn) Poll(ctx context.Context, event string, after int64, limit int) ([]connector.Event, error) {
	e, ok := c.cfg.Events[event]
	if !ok {
		return nil, fmt.Errorf("sql: event %s is not configured on this connection", event)
	}
	cols := uniq(append([]string{e.Position, e.idCol()}, e.Columns...))
	rows, err := c.db.QueryContext(ctx, c.d.page(e), after, limit)
	if err != nil {
		return nil, fmt.Errorf("sql: poll %s: %w", e.Table, err)
	}
	defer rows.Close()
	var out []connector.Event
	for rows.Next() {
		row, err := scan(rows, cols)
		if err != nil {
			return nil, err
		}
		pos, err := toInt(row[e.Position])
		if err != nil {
			return nil, fmt.Errorf("sql: %s.%s must be an integer: %w", e.Table, e.Position, err)
		}
		payload := map[string]any{}
		for _, col := range e.Columns {
			payload[col] = row[col]
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		out = append(out, connector.Event{ID: fmt.Sprint(row[e.idCol()]), Position: pos, Name: event, Payload: body})
	}
	return out, rows.Err()
}

func toInt(v any) (int64, error) {
	switch t := v.(type) {
	case int64:
		return t, nil
	case int32:
		return int64(t), nil
	case int:
		return int64(t), nil
	case float64:
		return int64(t), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(t), 10, 64)
	default:
		return 0, fmt.Errorf("got %T", v)
	}
}

// Check reaches the database and reads each configured table, view and
// event: it writes nothing.
func (c *Conn) Check(ctx context.Context) []connector.CheckResult {
	var out []connector.CheckResult
	if _, err := c.db.ExecContext(ctx, c.d.ping()); err != nil {
		return append(out, connector.Fail("reach", err.Error(), "check the connection string: host, port, database, user and password"))
	}
	out = append(out, connector.Pass("reach", c.cfg.Dialect+" answered"))
	names := sortedKeys(anyMap(c.cfg.Operations))
	for _, name := range names {
		op := c.cfg.Operations[name]
		if op.Action == "call" {
			continue // a procedure cannot be called to test it
		}
		cols := uniq(append([]string{op.Key}, op.Columns...))
		q := fmt.Sprintf("SELECT %s FROM %s WHERE 1 = 0", strings.Join(cols, ", "), op.Table)
		if rows, err := c.db.QueryContext(ctx, q); err != nil {
			out = append(out, connector.Fail("operation "+name, err.Error(), "the user needs access to "+op.Table+" and its columns "+strings.Join(cols, ", ")))
		} else {
			rows.Close()
			out = append(out, connector.Pass("operation "+name, op.Table+" and its columns are there"))
		}
	}
	for _, name := range sortedKeys(anyMap(c.cfg.Events)) {
		e := c.cfg.Events[name]
		if _, err := c.Poll(ctx, name, -1<<62, 1); err != nil {
			out = append(out, connector.Fail("event "+name, err.Error(), "the user needs read access to "+e.Table))
		} else {
			out = append(out, connector.Pass("event "+name, "rows of "+e.Table+" can be read"))
		}
	}
	return out
}

func anyMap[V any](m map[string]V) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
