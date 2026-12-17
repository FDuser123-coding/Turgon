// Package pgstore keeps Turgon's operational state in Postgres (architecture
// §7.6, "Metadata Postgres"): the write guard's idempotency records, event
// source cursors and the identity cross-reference that links a master
// record to its IDs in every system.
package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/identity"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// schema is applied idempotently by Migrate into the connection's
// search_path (production sets search_path=turgon). Migrations follow
// expand-then-contract (architecture §11): only additive statements here.
const schema = `
-- Turgon was called Porter while it was prototyped: rename a state
-- database created under the old table names, keeping its contents.
DO $$
DECLARE t text;
BEGIN
	FOREACH t IN ARRAY ARRAY['writes', 'cursors', 'xref', 'audit'] LOOP
		IF to_regclass('porter_' || t) IS NOT NULL AND to_regclass('turgon_' || t) IS NULL THEN
			EXECUTE format('ALTER TABLE %I RENAME TO %I', 'porter_' || t, 'turgon_' || t);
		END IF;
	END LOOP;
END $$;
-- The old audit triggers go with their function; auditSchema adds the new ones.
DROP FUNCTION IF EXISTS porter_audit_append_only() CASCADE;

CREATE TABLE IF NOT EXISTS turgon_writes (
	key        text PRIMARY KEY,
	status     text NOT NULL CHECK (status IN ('inflight', 'done')),
	outcome    jsonb,
	claimed_at timestamptz NOT NULL DEFAULT now(),
	done_at    timestamptz
);

CREATE TABLE IF NOT EXISTS turgon_cursors (
	name       text PRIMARY KEY,
	position   bigint NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS turgon_xref (
	entity    text NOT NULL,
	system    text NOT NULL,
	source_id text NOT NULL,
	master_id text NOT NULL,
	PRIMARY KEY (entity, system, source_id)
);
-- The source record's identifying attributes, which later records are
-- matched against (pkg/identity).
ALTER TABLE turgon_xref ADD COLUMN IF NOT EXISTS attributes jsonb NOT NULL DEFAULT '{}';
CREATE INDEX IF NOT EXISTS turgon_xref_email ON turgon_xref (entity, (attributes->>'email'));
CREATE INDEX IF NOT EXISTS turgon_xref_domain ON turgon_xref (entity, (attributes->>'domain'));
CREATE INDEX IF NOT EXISTS turgon_xref_name ON turgon_xref (entity, left(attributes->>'name', 3));

-- Events delivered by webhook, until the dispatcher starts their runs. One
-- row per source event: a provider's redelivery is dropped here.
CREATE TABLE IF NOT EXISTS turgon_inbox (
	seq         bigserial PRIMARY KEY,
	source      text NOT NULL,
	event_id    text NOT NULL,
	payload     jsonb NOT NULL,
	received_at timestamptz NOT NULL DEFAULT now(),
	UNIQUE (source, event_id)
);
CREATE INDEX IF NOT EXISTS turgon_inbox_received ON turgon_inbox (received_at);

-- Where each subscription resumes: the source system's own opaque position
-- after the last events stored in the inbox, written with them.
CREATE TABLE IF NOT EXISTS turgon_stream_positions (
	source     text PRIMARY KEY,
	resume     bytea NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now()
);

-- Reviews of mapped fields below the confidence threshold. A review holds
-- for one expression of one mapping version: changing either needs a new one.
CREATE TABLE IF NOT EXISTS turgon_mapping_reviews (
	mapping     text NOT NULL,
	target      text NOT NULL,
	expr_sha256 text NOT NULL,
	decision    text NOT NULL CHECK (decision IN ('approved', 'rejected')),
	reviewer    text NOT NULL,
	note        text NOT NULL DEFAULT '',
	reviewed_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (mapping, target, expr_sha256)
);

-- Linked records a sweep found gone, so later sweeps do not ask about
-- them again (pkg/engine Dispatcher, connector.Sweeper). A pending one was
-- found gone once and is started if a later round still finds it gone;
-- the others were started, by the sweep or by their own event.
CREATE TABLE IF NOT EXISTS turgon_swept (
	sweep     text NOT NULL,
	source_id text NOT NULL,
	found_at  timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (sweep, source_id)
);
ALTER TABLE turgon_swept ADD COLUMN IF NOT EXISTS pending boolean NOT NULL DEFAULT false;
-- Skipped records went another way than the event reports (an order
-- posted as an invoice): handled, with no run started.
ALTER TABLE turgon_swept ADD COLUMN IF NOT EXISTS skipped boolean NOT NULL DEFAULT false;

-- Each sweep's progress: when it is next due, and the source ID a round
-- has reached ('' for a new round).
CREATE TABLE IF NOT EXISTS turgon_sweeps (
	sweep  text PRIMARY KEY,
	due_at timestamptz NOT NULL,
	after  text NOT NULL DEFAULT ''
);
-- The last pass's error, and when the last round ended, for the console.
ALTER TABLE turgon_sweeps ADD COLUMN IF NOT EXISTS last_error text NOT NULL DEFAULT '';
ALTER TABLE turgon_sweeps ADD COLUMN IF NOT EXISTS round_done_at timestamptz;

-- What each sweep pass did, for the console's history; kept 14 days.
CREATE TABLE IF NOT EXISTS turgon_sweep_passes (
	sweep   text NOT NULL,
	at      timestamptz NOT NULL DEFAULT now(),
	asked   int NOT NULL,
	found   int NOT NULL,
	started int NOT NULL,
	skipped int NOT NULL,
	error   text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS turgon_sweep_passes_at ON turgon_sweep_passes (sweep, at);

-- Identity matching models trained on the deployment's own links.
CREATE TABLE IF NOT EXISTS turgon_match_models (
	entity     text PRIMARY KEY,
	model      jsonb NOT NULL,
	report     jsonb NOT NULL,
	trained_by text NOT NULL,
	trained_at timestamptz NOT NULL DEFAULT now()
);

-- What each endpoint holds, as its connector discovered it: a snapshot per
-- distinct catalog, so drift is the difference between the last two.
CREATE TABLE IF NOT EXISTS turgon_meta_snapshots (
	id            bigserial PRIMARY KEY,
	endpoint      text NOT NULL,
	connector     text NOT NULL,
	digest        text NOT NULL,
	discovered_at timestamptz NOT NULL,
	checked_at    timestamptz NOT NULL,
	catalog       jsonb NOT NULL
);
CREATE INDEX IF NOT EXISTS turgon_meta_snapshots_endpoint ON turgon_meta_snapshots (endpoint, id DESC);

-- The console's AI agents for legacy code: whether an operator turned one
-- off, and its last check.
CREATE TABLE IF NOT EXISTS turgon_legacy_agents (
	name       text PRIMARY KEY,
	enabled    boolean NOT NULL DEFAULT true,
	changed_by text NOT NULL DEFAULT '',
	changed_at timestamptz,
	reason     text NOT NULL DEFAULT '',
	last_check jsonb
);
`

// Migrate creates or upgrades Turgon's schema.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	// Serialize concurrent migrations from replicas starting together.
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7070)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, schema); err != nil {
			return err
		}
		// The audit table may belong to another role than the one Turgon
		// connects as, so that role cannot drop its triggers and rewrite
		// it (docs/security/threat-model.md): then it is left as is.
		var owner string
		err := tx.QueryRow(ctx, `SELECT tableowner FROM pg_tables WHERE tablename = 'turgon_audit' AND schemaname = current_schema()`).Scan(&owner)
		var me string
		if err2 := tx.QueryRow(ctx, `SELECT current_user`).Scan(&me); err2 != nil {
			return err2
		}
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner == me) {
			if _, err := tx.Exec(ctx, auditSchema); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, payloadSchema); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sessionSchema); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, tokenSchema); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, undoSchema); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, approvalSchema)
		return err
	})
}

// Store implements writeguard.Store, cursors and the cross-reference.
type Store struct {
	pool *pgxpool.Pool
	// Lease is how long an in-flight claim blocks other callers before it is
	// considered abandoned (a worker crashed mid-write). Default 5 minutes.
	Lease time.Duration
	// Timeout bounds each store call. Default 10 seconds.
	Timeout time.Duration
}

// New returns a store over pool. Call Migrate first.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, Lease: 5 * time.Minute, Timeout: 10 * time.Second}
}

var _ writeguard.Store = (*Store)(nil)

func (s *Store) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.Timeout)
}

// Begin claims key, taking over a claim whose lease has expired.
func (s *Store) Begin(key string) (*writeguard.Outcome, error) {
	ctx, cancel := s.ctx()
	defer cancel()
	var claimed bool
	err := s.pool.QueryRow(ctx, `
		INSERT INTO turgon_writes (key, status, claimed_at) VALUES ($1, 'inflight', now())
		ON CONFLICT (key) DO UPDATE SET claimed_at = now()
			WHERE turgon_writes.status = 'inflight'
			  AND turgon_writes.claimed_at < now() - make_interval(secs => $2)
		RETURNING true`, key, s.Lease.Seconds()).Scan(&claimed)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("pgstore: claim %s: %w", key, err)
	}
	out, err := s.lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, writeguard.ErrInFlight
	}
	return out, nil
}

// Lookup returns the outcome of a completed write, or nil.
func (s *Store) Lookup(key string) (*writeguard.Outcome, error) {
	ctx, cancel := s.ctx()
	defer cancel()
	return s.lookup(ctx, key)
}

func (s *Store) lookup(ctx context.Context, key string) (*writeguard.Outcome, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT outcome FROM turgon_writes WHERE key = $1 AND status = 'done'`, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pgstore: lookup %s: %w", key, err)
	}
	var out writeguard.Outcome
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("pgstore: decode %s: %w", key, err)
	}
	return &out, nil
}

// Complete records the outcome.
func (s *Store) Complete(key string, out writeguard.Outcome) error {
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	ctx, cancel := s.ctx()
	defer cancel()
	_, err = s.pool.Exec(ctx, `
		INSERT INTO turgon_writes (key, status, outcome, done_at) VALUES ($1, 'done', $2, now())
		ON CONFLICT (key) DO UPDATE SET status = 'done', outcome = $2, done_at = now()`, key, raw)
	return err
}

// Abort releases an in-flight claim.
func (s *Store) Abort(key string) error {
	ctx, cancel := s.ctx()
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM turgon_writes WHERE key = $1 AND status = 'inflight'`, key)
	return err
}

// Cursor returns a named source position, or 0 if none is stored.
func (s *Store) Cursor(ctx context.Context, name string) (int64, error) {
	var pos int64
	err := s.pool.QueryRow(ctx, `SELECT position FROM turgon_cursors WHERE name = $1`, name).Scan(&pos)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return pos, err
}

// SetCursor stores a source position. Positions only move forward.
func (s *Store) SetCursor(ctx context.Context, name string, pos int64) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO turgon_cursors (name, position) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET position = GREATEST(turgon_cursors.position, $2), updated_at = now()`, name, pos)
	return err
}

// Deliver stores webhook events for a source ("endpoint/event") and
// returns how many were new. Deliveries to one source are serialized, so
// sequence numbers commit in order and a reader never passes one that is
// still being written.
func (s *Store) Deliver(ctx context.Context, source string, events []connector.Event) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7071, hashtext($1))`, source); err != nil {
			return err
		}
		for _, ev := range events {
			tag, err := tx.Exec(ctx, `
				INSERT INTO turgon_inbox (source, event_id, payload) VALUES ($1, $2, $3)
				ON CONFLICT (source, event_id) DO NOTHING`, source, ev.ID, []byte(ev.Payload))
			if err != nil {
				return err
			}
			n += int(tag.RowsAffected())
		}
		return nil
	})
	return n, err
}

// Inbox returns up to limit delivered events for a source after a
// sequence number, in order; their positions are sequence numbers.
func (s *Store) Inbox(ctx context.Context, source, name string, after int64, limit int) ([]connector.Event, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT seq, event_id, payload FROM turgon_inbox
		WHERE source = $1 AND seq > $2 ORDER BY seq LIMIT $3`, source, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []connector.Event
	for rows.Next() {
		ev := connector.Event{Name: name}
		var payload []byte
		if err := rows.Scan(&ev.Position, &ev.ID, &payload); err != nil {
			return nil, err
		}
		ev.Payload = payload
		out = append(out, ev)
	}
	return out, rows.Err()
}

// PruneInbox deletes deliveries received before a time. Their runs have
// long started; keeping them for a while drops late redeliveries.
//
// readers names, by inbox source, the cursors that read it: a delivery is
// deleted only once every one of them has passed it (an event whose run
// keeps failing to start holds its source's deliveries), and sources not
// named are left alone (another spec's worker reads them).
func (s *Store) PruneInbox(ctx context.Context, before time.Time, readers map[string][]string) (int64, error) {
	var total int64
	for source, cursors := range readers {
		if len(cursors) == 0 {
			continue
		}
		tag, err := s.pool.Exec(ctx, `
			DELETE FROM turgon_inbox
			WHERE source = $1 AND received_at < $2
			  AND seq <= (SELECT CASE WHEN count(*) = $4 THEN min(position) ELSE 0 END
			              FROM turgon_cursors WHERE name = ANY($3))`,
			source, before, cursors, len(cursors))
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
	}
	return total, nil
}

// Xref looks up the master ID for a record in a source system.
func (s *Store) Xref(ctx context.Context, entity, system, sourceID string) (string, bool, error) {
	var master string
	err := s.pool.QueryRow(ctx, `SELECT master_id FROM turgon_xref WHERE entity = $1 AND system = $2 AND source_id = $3`,
		entity, system, sourceID).Scan(&master)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return master, err == nil, err
}

// PutXref links a source record to a master ID.
func (s *Store) PutXref(ctx context.Context, entity, system, sourceID, masterID string) error {
	return s.Link(ctx, entity, system, sourceID, masterID, nil)
}

// DeleteXref removes a source record's link if it still leads to masterID
// (a link another write made since is kept).
func (s *Store) DeleteXref(ctx context.Context, entity, system, sourceID, masterID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM turgon_xref WHERE entity = $1 AND system = $2 AND source_id = $3 AND master_id = $4`,
		entity, system, sourceID, masterID)
	return err
}

// SweepLinks lists, in order after the source ID after, up to limit IDs
// of the records linked under (entity, system) that the sweep has not
// started yet (pending ones included).
func (s *Store) SweepLinks(ctx context.Context, sweep, entity, system, after string, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT x.source_id FROM turgon_xref x
		WHERE x.entity = $1 AND x.system = $2 AND x.source_id > $3
		  AND NOT EXISTS (SELECT 1 FROM turgon_swept w WHERE w.sweep = $4 AND w.source_id = x.source_id AND NOT w.pending)
		ORDER BY x.source_id LIMIT $5`, entity, system, after, sweep, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// MarkSwept records records the sweep found gone: pending, to start if a
// later round still finds them gone (a started record stays started), or
// started.
func (s *Store) MarkSwept(ctx context.Context, sweep string, ids []string, pending bool) error {
	if len(ids) == 0 {
		return nil
	}
	q := `INSERT INTO turgon_swept (sweep, source_id, pending) SELECT $1, unnest($2::text[]), false
		ON CONFLICT (sweep, source_id) DO UPDATE SET pending = false`
	if pending {
		q = `INSERT INTO turgon_swept (sweep, source_id, pending) SELECT $1, unnest($2::text[]), true
			ON CONFLICT DO NOTHING`
	}
	_, err := s.pool.Exec(ctx, q, sweep, ids)
	return err
}

// MarkHandled records that the records' own event started their runs, for
// those of ids linked under (entity, system): only those are swept.
func (s *Store) MarkHandled(ctx context.Context, sweep, entity, system string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_swept (sweep, source_id, pending)
		SELECT $1, x.source_id, false FROM turgon_xref x
		WHERE x.entity = $2 AND x.system = $3 AND x.source_id = ANY($4)
		ON CONFLICT (sweep, source_id) DO UPDATE SET pending = false`, sweep, entity, system, ids)
	return err
}

// MarkSkipped records records the sweep found gone another way than the
// event reports: handled, with no run started.
func (s *Store) MarkSkipped(ctx context.Context, sweep string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_swept (sweep, source_id, pending, skipped) SELECT $1, unnest($2::text[]), false, true
		ON CONFLICT (sweep, source_id) DO UPDATE SET pending = false, skipped = true`, sweep, ids)
	return err
}

// SweepPending reports which of ids the sweep found gone in an earlier
// round and has not started.
func (s *Store) SweepPending(ctx context.Context, sweep string, ids []string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT source_id FROM turgon_swept WHERE sweep = $1 AND pending AND source_id = ANY($2)`, sweep, ids)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := make(map[string]bool, len(found))
	for _, id := range found {
		out[id] = true
	}
	return out, err
}

// SweepLastRound is when the sweep's last round ended, if one did.
func (s *Store) SweepLastRound(ctx context.Context, sweep string) (time.Time, bool, error) {
	var at *time.Time
	err := s.pool.QueryRow(ctx, `SELECT round_done_at FROM turgon_sweeps WHERE sweep = $1`, sweep).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && at == nil) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return *at, true, nil
}

// SweepPendingCount counts the records the sweep found gone once.
func (s *Store) SweepPendingCount(ctx context.Context, sweep string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM turgon_swept WHERE sweep = $1 AND pending`, sweep).Scan(&n)
	return n, err
}

// ClearPending forgets pending records the sweep found there again.
func (s *Store) ClearPending(ctx context.Context, sweep string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM turgon_swept WHERE sweep = $1 AND pending AND source_id = ANY($2)`, sweep, ids)
	return err
}

// SweepState is when a sweep is next due and where its round stopped;
// found is false for a sweep that never ran.
func (s *Store) SweepState(ctx context.Context, sweep string) (due time.Time, after string, found bool, err error) {
	err = s.pool.QueryRow(ctx, `SELECT due_at, after FROM turgon_sweeps WHERE sweep = $1`, sweep).Scan(&due, &after)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, "", false, nil
	}
	return due, after, err == nil, err
}

// SetSweepState records when a sweep is next due, where its round
// stopped (” when it ended), the pass's error (” when it worked), and
// whether the pass ended a round.
func (s *Store) SetSweepState(ctx context.Context, sweep string, due time.Time, after, lastErr string, roundDone bool) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_sweeps (sweep, due_at, after, last_error, round_done_at)
		VALUES ($1, $2, $3, $4, CASE WHEN $5 THEN now() END)
		ON CONFLICT (sweep) DO UPDATE SET due_at = $2, after = $3, last_error = $4,
			round_done_at = CASE WHEN $5 THEN now() ELSE turgon_sweeps.round_done_at END`, sweep, due, after, lastErr, roundDone)
	return err
}

// RecordSweepPass logs what a pass of a sweep did, and forgets the passes
// older than connector.SweepHistoryDays.
func (s *Store) RecordSweepPass(ctx context.Context, sweep string, p connector.SweepPass) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_sweep_passes (sweep, asked, found, started, skipped, error)
		VALUES ($1, $2, $3, $4, $5, $6)`, sweep, p.Asked, p.Found, p.Started, p.Skipped, p.Error)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM turgon_sweep_passes WHERE sweep = $1 AND at < now() - make_interval(days => $2)`,
		sweep, connector.SweepHistoryDays)
	return err
}

// sweepHistory sums each sweep's passes by UTC day, over the days kept.
func (s *Store) sweepHistory(ctx context.Context) (map[string][]connector.SweepDay, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT sweep, to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day, count(*),
			sum(asked), sum(found), sum(started), sum(skipped), count(*) FILTER (WHERE error <> '')
		FROM turgon_sweep_passes
		WHERE at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' - make_interval(days => $1 - 1)
		GROUP BY sweep, day ORDER BY sweep, day`, connector.SweepHistoryDays)
	if err != nil {
		return nil, err
	}
	out := map[string][]connector.SweepDay{}
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		var sweep string
		var d connector.SweepDay
		err := row.Scan(&sweep, &d.Day, &d.Passes, &d.Asked, &d.Found, &d.Started, &d.Skipped, &d.Errors)
		out[sweep] = append(out[sweep], d)
		return struct{}{}, err
	})
	return out, err
}

// SweepStatuses lists every sweep that ran, with its records found gone
// and the history of its passes.
func (s *Store) SweepStatuses(ctx context.Context) ([]connector.SweepStatus, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.sweep, s.due_at, s.after <> '', s.round_done_at, s.last_error,
			count(w.source_id) FILTER (WHERE w.pending), count(w.source_id) FILTER (WHERE NOT w.pending AND NOT w.skipped),
			count(w.source_id) FILTER (WHERE w.skipped)
		FROM turgon_sweeps s LEFT JOIN turgon_swept w ON w.sweep = s.sweep
		GROUP BY s.sweep ORDER BY s.sweep`)
	if err != nil {
		return nil, err
	}
	sts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (connector.SweepStatus, error) {
		var st connector.SweepStatus
		err := row.Scan(&st.Sweep, &st.Due, &st.InRound, &st.LastRound, &st.Error, &st.Pending, &st.Started, &st.Skipped)
		return st, err
	})
	if err != nil {
		return nil, err
	}
	history, err := s.sweepHistory(ctx)
	if err != nil {
		return nil, err
	}
	for i := range sts {
		sts[i].History = history[sts[i].Sweep]
		if sts[i].History == nil {
			sts[i].History = []connector.SweepDay{}
		}
	}
	return sts, nil
}

// MoveXref moves a source record's link, with its attributes, from one
// system name to another. A link the other name already has is kept, and
// gains the attributes it lacks, so matching keeps what was known.
func (s *Store) MoveXref(ctx context.Context, entity, from, to, sourceID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	if _, err := tx.Exec(ctx, `
		INSERT INTO turgon_xref (entity, system, source_id, master_id, attributes)
		SELECT entity, $3, source_id, master_id, attributes FROM turgon_xref
		WHERE entity = $1 AND system = $2 AND source_id = $4
		ON CONFLICT (entity, system, source_id) DO UPDATE SET attributes = excluded.attributes || turgon_xref.attributes`, entity, from, to, sourceID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM turgon_xref WHERE entity = $1 AND system = $2 AND source_id = $3`, entity, from, sourceID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Link links a source record to a master ID and keeps its identifying
// attributes for matching later records. Attributes already known for the
// record are kept unless new ones are given.
func (s *Store) Link(ctx context.Context, entity, system, sourceID, masterID string, attrs identity.Attributes) error {
	if attrs == nil {
		attrs = identity.Attributes{}
	}
	b, err := json.Marshal(attrs)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO turgon_xref (entity, system, source_id, master_id, attributes) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (entity, system, source_id) DO UPDATE SET master_id = $4,
			attributes = CASE WHEN $5::jsonb = '{}'::jsonb THEN turgon_xref.attributes ELSE $5::jsonb END`,
		entity, system, sourceID, masterID, b)
	return err
}

// Candidates returns linked records of an entity that share an email,
// domain, name prefix or exact identifier with attrs (blocking, so a match
// never scans every record).
func (s *Store) Candidates(ctx context.Context, entity string, attrs identity.Attributes) ([]identity.Candidate, error) {
	var exact []string
	for k, v := range attrs {
		if strings.HasPrefix(k, "exact:") {
			exact = append(exact, k+"="+v)
		}
	}
	name := attrs["name"]
	if len([]rune(name)) > 3 {
		name = string([]rune(name)[:3])
	}
	rows, err := s.pool.Query(ctx, `
		SELECT master_id, attributes FROM turgon_xref
		WHERE entity = $1 AND (
			($2 <> '' AND attributes->>'email' = $2) OR
			($3 <> '' AND attributes->>'domain' = $3) OR
			($4 <> '' AND left(attributes->>'name', 3) = $4) OR
			EXISTS (SELECT 1 FROM jsonb_each_text(attributes) a WHERE a.key || '=' || a.value = ANY($5)))
		LIMIT 500`, entity, attrs["email"], attrs["domain"], name, exact)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []identity.Candidate
	for rows.Next() {
		var c identity.Candidate
		var raw []byte
		if err := rows.Scan(&c.Master, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &c.Attributes); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Audit returns the audit log kept in the store's database.
func (s *Store) Audit() *AuditLog { return NewAuditLog(s.pool) }
