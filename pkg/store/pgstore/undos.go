package pgstore

import (
	"context"
	"time"
)

const undoSchema = `
CREATE TABLE IF NOT EXISTS turgon_undo_fixes (
    workflow_id text NOT NULL,        -- the run's workflow ID
    run_id      text NOT NULL,        -- its Temporal run ID
    key         text NOT NULL,        -- the write's idempotency key
    by          text NOT NULL,        -- the operator who fixed it by hand
    note        text NOT NULL,        -- what they did
    at          timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workflow_id, run_id, key)
);
`

// UndoFix is a write a run could not undo that an operator fixed by hand
// in the system.
type UndoFix struct {
	WorkflowID string
	RunID      string
	Key        string
	By         string
	Note       string
	At         time.Time
}

// FixUndo records that an operator fixed a write by hand. The first record
// stands: marking it fixed again changes nothing.
func (s *Store) FixUndo(ctx context.Context, f UndoFix) (UndoFix, error) {
	_, err := s.pool.Exec(ctx, `INSERT INTO turgon_undo_fixes (workflow_id, run_id, key, by, note)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, f.WorkflowID, f.RunID, f.Key, f.By, f.Note)
	if err != nil {
		return UndoFix{}, err
	}
	err = s.pool.QueryRow(ctx, `SELECT by, note, at FROM turgon_undo_fixes WHERE workflow_id = $1 AND run_id = $2 AND key = $3`,
		f.WorkflowID, f.RunID, f.Key).Scan(&f.By, &f.Note, &f.At)
	return f, err
}

// UndoFixes are the writes of one run fixed by hand.
func (s *Store) UndoFixes(ctx context.Context, workflowID, runID string) ([]UndoFix, error) {
	rows, err := s.pool.Query(ctx, `SELECT key, by, note, at FROM turgon_undo_fixes WHERE workflow_id = $1 AND run_id = $2`, workflowID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UndoFix
	for rows.Next() {
		f := UndoFix{WorkflowID: workflowID, RunID: runID}
		if err := rows.Scan(&f.Key, &f.By, &f.Note, &f.At); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
