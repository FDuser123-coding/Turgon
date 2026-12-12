package pgstore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// payloadSchema keeps the payloads too large to travel through Temporal
// (the engine's ClaimCodec), by the SHA-256 of their bytes. used is touched on
// every read, so a run still being replayed keeps what it refers to.
const payloadSchema = `
CREATE TABLE IF NOT EXISTS turgon_payloads (
	key    text PRIMARY KEY,
	data   bytea NOT NULL,
	stored timestamptz NOT NULL DEFAULT now(),
	used   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS turgon_payloads_used ON turgon_payloads (used);
`

// ErrPayloadMissing is returned for a key with no stored payload: pruned,
// or another database.
var ErrPayloadMissing = errors.New("no stored payload by that key (pruned, or another database)")

// PutPayload stores a payload under its key; storing it again only marks
// it used.
func (s *Store) PutPayload(ctx context.Context, key string, data []byte) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_payloads (key, data) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET used = now()`, key, data)
	return err
}

// GetPayload reads a payload and marks it used.
func (s *Store) GetPayload(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := s.pool.QueryRow(ctx, `UPDATE turgon_payloads SET used = now() WHERE key = $1 RETURNING data`, key).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPayloadMissing
	}
	return data, err
}

// PrunePayloads deletes payloads nobody read or stored since before.
func (s *Store) PrunePayloads(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM turgon_payloads WHERE used < $1`, before)
	return tag.RowsAffected(), err
}
