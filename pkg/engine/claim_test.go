package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

type memPayloads struct {
	mu   sync.Mutex
	data map[string][]byte
	puts int
}

func (m *memPayloads) PutPayload(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), data...)
	m.puts++
	return nil
}

func (m *memPayloads) GetPayload(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.data[key]
	if !ok {
		return nil, errors.New("missing")
	}
	return d, nil
}

// Large payloads leave Temporal for the store and come back whole, behind
// encryption; small ones stay inline; a changed stored payload is refused.
func TestClaimCheck(t *testing.T) {
	store := &memPayloads{data: map[string][]byte{}}
	enc, err := NewCodec("k1:" + strings.Repeat("A", 43) + "=")
	if err != nil {
		t.Fatal(err)
	}
	ConfigurePayloads(enc, store)
	defer ConfigurePayloads(nil, nil)
	dc := DataConverter()

	big := map[string]any{"rows": strings.Repeat("x", 1<<20)}
	p, err := dc.ToPayload(big)
	if err != nil {
		t.Fatal(err)
	}
	// What goes into the history is the encrypted reference: small, and
	// naming nothing.
	if p.Size() > 400 || store.puts != 1 || strings.Contains(string(p.Data), "sha256:") {
		t.Fatalf("a 1 MiB payload stayed inline: %d bytes, %d stored", p.Size(), store.puts)
	}
	for _, d := range store.data {
		if strings.Contains(string(d), "xxxx") {
			t.Fatal("the stored payload is not encrypted")
		}
	}
	var back map[string]any
	if err := dc.FromPayload(p, &back); err != nil || back["rows"] != big["rows"] {
		t.Fatalf("round trip: %v", err)
	}
	// Encoded again (a replayed workflow task), the same payload is stored
	// under the same key, encrypted or not.
	if _, err := dc.ToPayload(big); err != nil || len(store.data) != 1 {
		t.Fatalf("stored %d copies", len(store.data))
	}
	plain := ClaimCodec{Store: store}
	raw, _ := converter.GetDefaultDataConverter().ToPayload(big)
	a1, _ := plain.Encode([]*commonpb.Payload{raw})
	a2, _ := plain.Encode([]*commonpb.Payload{raw})
	if !IsClaimed(a1[0]) || string(a1[0].Data) != string(a2[0].Data) {
		t.Fatal("not content-addressed")
	}

	small, _ := dc.ToPayload(map[string]any{"a": 1})
	if store.puts != 4 || small.Size() > 400 {
		t.Fatalf("a small payload left Temporal: %d stores", store.puts)
	}

	// A changed stored payload is refused: encrypted, it no longer decrypts;
	// plain, it no longer matches its hash.
	for k := range store.data {
		store.data[k][len(store.data[k])-1] ^= 1
	}
	if err := dc.FromPayload(p, &back); err == nil {
		t.Fatal("a changed encrypted payload was read")
	}
	plainStore := &memPayloads{data: map[string][]byte{}}
	plain = ClaimCodec{Store: plainStore}
	ref, _ := plain.Encode([]*commonpb.Payload{raw})
	for k := range plainStore.data {
		plainStore.data[k][len(plainStore.data[k])-1] ^= 1
	}
	if _, err := plain.Decode(ref); err == nil || !strings.Contains(err.Error(), "does not match its hash") {
		t.Fatalf("a changed payload was read: %v", err)
	}

	// Without the store a command says what it needs.
	codec := ClaimCodec{}
	if _, err := codec.Decode(ref); err == nil || !strings.Contains(err.Error(), "--database-url") {
		t.Fatalf("%v", err)
	}
	var _ converter.PayloadCodec = codec
}

// Like pgstore.PutPayload: ON CONFLICT (key) DO UPDATE SET used = now(),
// the first stored bytes stay.
type firstWins struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *firstWins) PutPayload(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[key]; !ok {
		m.data[key] = append([]byte(nil), data...)
	}
	return nil
}
func (m *firstWins) GetPayload(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[key], nil
}

func newKey(id string) string {
	b := make([]byte, 32)
	rand.Read(b)
	return id + ":" + base64.StdEncoding.EncodeToString(b)
}

// A run started after a key rotation stores a large payload whose content
// was stored before under the old key: it gets its own copy, so retiring
// the old key (once no run in retention uses it) leaves it readable. The
// stored name is keyed, not a hash anyone could recompute from a guess.
func TestClaimAfterKeyRotationNeedsOnlyTheNewKey(t *testing.T) {
	old, cur := newKey("k1"), newKey("k2")
	store := &firstWins{data: map[string][]byte{}}
	c1, _ := NewCodec(old)
	raw, _ := converter.GetDefaultDataConverter().ToPayload(map[string]any{"rows": strings.Repeat("x", 300<<10)})

	// Before rotation: stored sealed with k1.
	if _, err := (ClaimCodec{Store: store, Seal: c1}).Encode([]*commonpb.Payload{raw}); err != nil {
		t.Fatal(err)
	}
	// After rotation (k2 first, k1 still listed): a new run, same content.
	c21, _ := NewCodec(cur + "," + old)
	ref, err := (ClaimCodec{Store: store, Seal: c21}).Encode([]*commonpb.Payload{raw})
	if err != nil {
		t.Fatal(err)
	}
	// k1 retired: only k2 remains.
	c2, _ := NewCodec(cur)
	if _, err := (ClaimCodec{Store: store, Seal: c2}).Decode(ref); err != nil {
		t.Fatalf("a run started after the rotation needs the retired key: %v", err)
	}
	plainName := (ClaimCodec{}).claimKey(raw)
	for name := range store.data {
		if name == plainName || !strings.HasPrefix(name, "hmac:") {
			t.Fatalf("stored under %q", name)
		}
	}
}
