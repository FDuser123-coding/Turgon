package pgstore

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPayloads(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.PutPayload(ctx, "sha256:aa", []byte("big")); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPayload(ctx, "sha256:aa", []byte("big")); err != nil {
		t.Fatal(err)
	}
	if d, err := s.GetPayload(ctx, "sha256:aa"); err != nil || string(d) != "big" {
		t.Fatalf("%q %v", d, err)
	}
	if _, err := s.GetPayload(ctx, "sha256:none"); !errors.Is(err, ErrPayloadMissing) {
		t.Fatal(err)
	}
	if n, err := s.PrunePayloads(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("pruned a payload in use: %d %v", n, err)
	}
	if n, err := s.PrunePayloads(ctx, time.Now().Add(time.Hour)); err != nil || n < 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
}
