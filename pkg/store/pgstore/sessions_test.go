package pgstore

import (
	"context"
	"testing"
	"time"
)

func TestConsoleSessionRevocation(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	t0 := time.Now().Truncate(time.Second)
	check := func(id, user string, issued time.Time, want bool) {
		t.Helper()
		got, err := s.SessionRevoked(ctx, id, user, issued)
		if err != nil || got != want {
			t.Fatalf("SessionRevoked(%s, %s, %v) = %v %v, want %v", id, user, issued, got, err, want)
		}
	}
	check("s1", "ivan@acme.it", t0, false)
	if err := s.RevokeSession(ctx, "s1", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check("s1", "ivan@acme.it", t0, true)
	check("s2", "olga@acme.it", t0, false)

	// Revoking a user's sessions catches those issued before, whatever the
	// case of the address, and leaves later sign-ins alone.
	if err := s.RevokeUserSessions(ctx, "Olga@Acme.it", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	check("s2", "olga@acme.it", t0, true)
	check("s3", "olga@acme.it", t0.Add(2*time.Minute), false)
	check("s4", "ivan@acme.it", t0, false)
	// A later revocation never moves the moment back.
	if err := s.RevokeUserSessions(ctx, "olga@acme.it", t0); err != nil {
		t.Fatal(err)
	}
	check("s2b", "olga@acme.it", t0.Add(30*time.Second), true)

	if n, err := s.PruneRevocations(ctx, t0.Add(2*time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	check("s1", "ivan@acme.it", t0, false) // expired anyway, so forgotten
	check("s2", "olga@acme.it", t0, true)  // the user's revocation stays
}
