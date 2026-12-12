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

// userRevocationKeep is how long a user's revocation is kept: longer than
// any console session lasts.
const userRevocationKeep = 30 * 24 * time.Hour

// RevokeSession revokes one console session until it would have expired.
func (s *Store) RevokeSession(ctx context.Context, id string, until time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_console_revocations (kind, key, at, until)
		VALUES ('session', $1, now(), $2) ON CONFLICT (kind, key) DO NOTHING`, id, until)
	return err
}

// RevokeUserSessions revokes every console session of user issued before
// the given moment, e.g. when someone leaves or their laptop is lost.
func (s *Store) RevokeUserSessions(ctx context.Context, user string, before time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_console_revocations (kind, key, at, until)
		VALUES ('user', $1, $2, $3)
		ON CONFLICT (kind, key) DO UPDATE SET at = GREATEST(turgon_console_revocations.at, EXCLUDED.at), until = EXCLUDED.until`,
		strings.ToLower(user), before, before.Add(userRevocationKeep))
	return err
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

// PruneRevocations drops revocations of sessions that have expired anyway.
func (s *Store) PruneRevocations(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM turgon_console_revocations WHERE until < $1`, now)
	return tag.RowsAffected(), err
}
