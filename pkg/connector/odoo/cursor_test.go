package odoo

import (
	"testing"
	"time"
)

// A cursor an earlier version stored (Unix milliseconds of a second it had
// read) resumes after that second, not from 1970.
func TestOldMillisecondCursorsResume(t *testing.T) {
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	got, id := cursor(at.UnixMilli())
	if !got.Equal(at) || id != 1<<idBits-1 {
		t.Fatalf("a millisecond cursor read as %v id %d", got, id)
	}
	pos := position(at, 42)
	if got, id := cursor(pos); !got.Equal(at) || id != 42 {
		t.Fatalf("a position read as %v id %d", got, id)
	}
}
