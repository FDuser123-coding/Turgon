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
	at, err := s.RevokeUserSessions(ctx, "Olga@Acme.it")
	if err != nil || at.Before(t0.Add(-time.Minute)) {
		t.Fatalf("revoked at %v: %v", at, err)
	}
	check("s2", "olga@acme.it", t0, true)
	check("s3", "olga@acme.it", at.Add(2*time.Second), false)
	check("s4", "ivan@acme.it", t0, false)
	// A second revocation never moves the moment back.
	again, _ := s.RevokeUserSessions(ctx, "olga@acme.it")
	if again.Before(at) {
		t.Fatalf("moved back: %v before %v", again, at)
	}

	// Pruned long after: the session's row goes, the user's stays.
	if n, err := s.PruneRevocations(ctx, t0.Add(365*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	check("s1", "ivan@acme.it", t0, false) // expired anyway, so forgotten
	check("s2", "olga@acme.it", t0, true)  // the user's revocation stays
}
