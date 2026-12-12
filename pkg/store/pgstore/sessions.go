package pgstore

import (
	"context"
	"strings"
	"time"
)

const sessionSchema = `
CREATE TABLE IF NOT EXISTS turgon_console_revocations (
    kind  text NOT NULL,          -- 'session' or 'user'
    key   text NOT NULL,          -- the session ID, or the lower-cased user
    at    timestamptz NOT NULL,   -- when; for a user, sessions issued before it are revoked
    until timestamptz NOT NULL,   -- kept until then, then pruned
    PRIMARY KEY (kind, key)
);
`

// RevokeSession revokes one console session until it would have expired.
func (s *Store) RevokeSession(ctx context.Context, id string, until time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_console_revocations (kind, key, at, until)
		VALUES ('session', $1, now(), $2) ON CONFLICT (kind, key) DO NOTHING`, id, until)
	return err
}

// RevokeUserSessions revokes every console session of user issued until
// now, by the database's clock, e.g. when someone leaves or their laptop is
// lost. It returns that moment. A user's revocation is kept for good (one
// row per user), so it holds however long sessions last.
func (s *Store) RevokeUserSessions(ctx context.Context, user string) (time.Time, error) {
	var at time.Time
	err := s.pool.QueryRow(ctx, `INSERT INTO turgon_console_revocations (kind, key, at, until)
		VALUES ('user', $1, now(), 'infinity')
		ON CONFLICT (kind, key) DO UPDATE SET at = GREATEST(turgon_console_revocations.at, EXCLUDED.at), until = 'infinity'
		RETURNING at`, strings.ToLower(user)).Scan(&at)
	return at, err
}

// SessionRevoked reports whether a console session was revoked.
func (s *Store) SessionRevoked(ctx context.Context, id, user string, issued time.Time) (bool, error) {
	var revoked bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM turgon_console_revocations
		WHERE (kind = 'session' AND key = $1) OR (kind = 'user' AND key = $2 AND at >= $3))`,
		id, strings.ToLower(user), issued).Scan(&revoked)
	return revoked, err
}

// PruneRevocations drops revocations of single sessions that have expired
// anyway; users' revocations stay.
func (s *Store) PruneRevocations(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM turgon_console_revocations WHERE until < $1`, now)
	return tag.RowsAffected(), err
}
