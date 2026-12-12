package audit

import (
	"bufio"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
)

// An Anchor is a signed record of the log's head at one moment, kept
// outside the database that holds the log (a file on another system, a
// WORM bucket, a SIEM). Whoever can rewrite the database can rebuild a
// consistent chain from the start, but cannot forge the anchor's signature
// without the anchoring key, so a rebuilt chain no longer matches an
// earlier anchor, and a chain cut short no longer reaches it.
type Anchor struct {
	Seq  uint64    `json:"seq"`
	Hash string    `json:"hash"`
	Time time.Time `json:"time"`
	Key  string    `json:"key"`
	Sig  string    `json:"sig"`
}

// ErrAnchor reports an anchor the log does not honour.
var ErrAnchor = errors.New("audit anchor not honoured")

func anchorMessage(a Anchor) []byte {
	return []byte("turgon-audit-anchor-v1\n" + strconv.FormatUint(a.Seq, 10) + "\n" + a.Hash + "\n" +
		a.Time.UTC().Format(time.RFC3339Nano) + "\n" + a.Key)
}

// SignAnchor anchors the entry at (seq, hash). keyID names the key, so a
// rotated key's anchors stay checkable with the bundle of public keys.
func SignAnchor(seq uint64, hash string, now time.Time, keyID string, priv ed25519.PrivateKey) Anchor {
	a := Anchor{Seq: seq, Hash: hash, Time: now.UTC().Truncate(time.Microsecond), Key: keyID}
	a.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, anchorMessage(a)))
	return a
}

// ReadAnchors reads an anchors file: one JSON anchor per line, oldest first.
func ReadAnchors(r io.Reader) ([]Anchor, error) {
	var out []Anchor
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		if len(sc.Bytes()) == 0 {
			continue
		}
		var a Anchor
		if err := json.Unmarshal(sc.Bytes(), &a); err != nil {
			return nil, fmt.Errorf("anchors line %d: %w", line, err)
		}
		out = append(out, a)
	}
	return out, sc.Err()
}

// CheckAnchors checks each anchor's signature against the trusted keys
// (keyed by key ID), that anchors never go backwards, and that the verified
// log still holds each anchored entry unchanged: hashAt returns the hash of
// entry seq, or false when the log has no such entry. head is the verified
// log's last sequence number.
func CheckAnchors(anchors []Anchor, keys map[string]ed25519.PublicKey, head uint64, hashAt func(seq uint64) (string, bool, error)) error {
	var prev uint64
	for i, a := range anchors {
		pub, ok := keys[a.Key]
		if !ok {
			return fmt.Errorf("%w: anchor %d is signed with key %q, which is not trusted", ErrAnchor, i+1, a.Key)
		}
		sig, err := base64.StdEncoding.DecodeString(a.Sig)
		if err != nil || !ed25519.Verify(pub, anchorMessage(a), sig) {
			return fmt.Errorf("%w: anchor %d (entry %d) has a bad signature", ErrAnchor, i+1, a.Seq)
		}
		if a.Seq < prev {
			return fmt.Errorf("%w: anchor %d (entry %d) goes back from entry %d", ErrAnchor, i+1, a.Seq, prev)
		}
		prev = a.Seq
		if a.Seq == 0 {
			continue
		}
		if a.Seq > head {
			return fmt.Errorf("%w: entry %d was anchored on %s but the log ends at entry %d: entries were removed",
				ErrAnchor, a.Seq, a.Time.Format(time.RFC3339), head)
		}
		h, ok, err := hashAt(a.Seq)
		if err != nil {
			return err
		}
		if !ok || h != a.Hash {
			return fmt.Errorf("%w: entry %d differs from the one anchored on %s: the log was rewritten",
				ErrAnchor, a.Seq, a.Time.Format(time.RFC3339))
		}
	}
	return nil
}
