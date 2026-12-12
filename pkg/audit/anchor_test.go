package audit

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestAnchors(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	keys := map[string]ed25519.PublicKey{"k1": pub}
	hashes := map[uint64]string{1: "h1", 2: "h2", 3: "h3"}
	lookup := func(h map[uint64]string) func(uint64) (string, bool, error) {
		return func(seq uint64) (string, bool, error) { v, ok := h[seq]; return v, ok, nil }
	}
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	a1 := SignAnchor(1, "h1", now, "k1", priv)
	a3 := SignAnchor(3, "h3", now.Add(time.Hour), "k1", priv)

	// Round trip through the file format.
	var buf bytes.Buffer
	for _, a := range []Anchor{a1, a3} {
		line, _ := json.Marshal(a)
		buf.Write(append(line, '\n'))
	}
	got, err := ReadAnchors(&buf)
	if err != nil || len(got) != 2 {
		t.Fatalf("read: %v %v", got, err)
	}
	if err := CheckAnchors(got, keys, 3, lookup(hashes)); err != nil {
		t.Fatalf("honest log: %v", err)
	}

	cases := map[string]struct {
		anchors []Anchor
		head    uint64
		hashes  map[uint64]string
		keys    map[string]ed25519.PublicKey
	}{
		"truncated": {[]Anchor{a1, a3}, 2, hashes, keys},
		"rewritten": {[]Anchor{a1, a3}, 3, map[uint64]string{1: "h1", 2: "h2", 3: "forged"}, keys},
		"untrusted": {[]Anchor{a1}, 3, hashes, map[string]ed25519.PublicKey{}},
		"backwards": {[]Anchor{a3, a1}, 3, hashes, keys},
		"edited anchor": {[]Anchor{func() Anchor { a := a3; a.Hash = "forged"; return a }()}, 3,
			map[uint64]string{3: "forged"}, keys},
	}
	for name, c := range cases {
		if err := CheckAnchors(c.anchors, c.keys, c.head, lookup(c.hashes)); !errors.Is(err, ErrAnchor) {
			t.Errorf("%s: want ErrAnchor, got %v", name, err)
		}
	}
}
