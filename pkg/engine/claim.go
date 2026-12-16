package engine

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Large payloads do not travel through Temporal (claim check): a payload
// over ClaimThreshold is stored in Turgon's database under its SHA-256 and
// only that reference goes into the workflow's history. A run's input and
// every step's document can then be as large as an enterprise export
// (Temporal refuses messages over 4 MiB and warns above 512 KiB).
//
// The key is the hash of the payload itself, so the same payload encoded
// again (a workflow task replayed or retried) is stored once. With payload
// keys set, the stored bytes are encrypted (Seal) and the reference that
// goes into the history is encrypted too; reading back decrypts and checks
// the hash.

// ClaimThreshold is the largest payload kept inline in Temporal.
const ClaimThreshold = 256 << 10

// MaxClaimBytes is the largest payload stored: room above the largest
// event a connector may produce (64 MiB) for the run input around it and
// the encryption overhead.
const MaxClaimBytes = 128 << 20

const encodingClaim = "binary/turgon-claim"

// PayloadStore keeps large payloads by key.
type PayloadStore interface {
	PutPayload(ctx context.Context, key string, data []byte) error
	GetPayload(ctx context.Context, key string) ([]byte, error)
}

// ClaimCodec moves payloads over ClaimThreshold into a PayloadStore,
// sealing what it stores with Seal (the encryption codec) when set.
type ClaimCodec struct {
	Store   PayloadStore
	Seal    converter.PayloadCodec
	Timeout time.Duration
}

// canonical is a payload's bytes for naming: its metadata in key order,
// then its data, so the name does not depend on how a map was marshalled.
func canonical(p *commonpb.Payload) []byte {
	var h bytes.Buffer
	keys := make([]string, 0, len(p.GetMetadata()))
	for k := range p.GetMetadata() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var n [8]byte
	write := func(b []byte) {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	for _, k := range keys {
		write([]byte(k))
		write(p.GetMetadata()[k])
	}
	write(p.GetData())
	return h.Bytes()
}

// claimKey names a payload. With encryption it is an HMAC under the
// current key, naming that key: an unkeyed hash would let anyone reading
// the database confirm a guessed payload, and after a key rotation a run
// stores its own copy, sealed with the new key, instead of reusing one
// that only a retired key opens.
func (c ClaimCodec) claimKey(p *commonpb.Payload) string {
	if enc, ok := c.Seal.(*Codec); ok {
		return enc.claimMAC(canonical(p))
	}
	sum := sha256.Sum256(canonical(p))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// matches checks a payload read back against the name it was stored under.
func (c ClaimCodec) matches(key string, plain *commonpb.Payload, stored []byte) bool {
	if rest, ok := strings.CutPrefix(key, "hmac:"); ok {
		enc, isCodec := c.Seal.(*Codec)
		id, _, _ := strings.Cut(rest, ":")
		return isCodec && hmac.Equal([]byte(enc.claimMACWith(id, canonical(plain))), []byte(key))
	}
	sum := sha256.Sum256(canonical(plain))
	if "sha256:"+hex.EncodeToString(sum[:]) == key {
		return true
	}
	// Payloads stored by the first release hash the stored bytes.
	sum = sha256.Sum256(stored)
	return "sha256:"+hex.EncodeToString(sum[:]) == key
}

func (c ClaimCodec) ctx() (context.Context, context.CancelFunc) {
	t := c.Timeout
	if t <= 0 {
		t = 30 * time.Second
	}
	return context.WithTimeout(context.Background(), t)
}

// Encode stores each large payload and replaces it with its reference.
func (c ClaimCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		if c.Store == nil || p.Size() <= ClaimThreshold {
			out[i] = p
			continue
		}
		if p.Size() > MaxClaimBytes {
			return nil, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("a payload of %d MiB is over the %d MiB Turgon stores", p.Size()>>20, MaxClaimBytes>>20), "PayloadTooLarge", nil)
		}
		key := c.claimKey(p)
		stored := p
		if c.Seal != nil {
			sealed, err := c.Seal.Encode([]*commonpb.Payload{p})
			if err != nil {
				return nil, err
			}
			stored = sealed[0]
		}
		data, err := stored.Marshal()
		if err != nil {
			return nil, err
		}
		ctx, cancel := c.ctx()
		err = c.Store.PutPayload(ctx, key, data)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("store a large payload: %w", err)
		}
		out[i] = &commonpb.Payload{Metadata: map[string][]byte{metaEncoding: []byte(encodingClaim)}, Data: []byte(key)}
	}
	return out, nil
}

// Decode reads each stored payload back, checking its hash.
func (c ClaimCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		if string(p.GetMetadata()[metaEncoding]) != encodingClaim {
			out[i] = p
			continue
		}
		key := string(p.GetData())
		if c.Store == nil {
			return nil, fmt.Errorf("payload %s is kept in Turgon's database: give this command --database-url (or TURGON_DATABASE_URL)", key)
		}
		ctx, cancel := c.ctx()
		data, err := c.Store.GetPayload(ctx, key)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("read the large payload %s: %w", key, err)
		}
		var dec commonpb.Payload
		if err := dec.Unmarshal(data); err != nil {
			return nil, err
		}
		plain := &dec
		if c.Seal != nil {
			opened, err := c.Seal.Decode([]*commonpb.Payload{plain})
			if err != nil {
				return nil, fmt.Errorf("decrypt the large payload %s: %w", key, err)
			}
			plain = opened[0]
		}
		if !c.matches(key, plain, data) {
			return nil, fmt.Errorf("the large payload %s does not match its hash: it was changed in the database", key)
		}
		out[i] = plain
	}
	return out, nil
}

// chain applies codecs in order on Encode and in reverse on Decode.
type chain []converter.PayloadCodec

func (ch chain) Encode(ps []*commonpb.Payload) ([]*commonpb.Payload, error) {
	var err error
	for _, c := range ch {
		if ps, err = c.Encode(ps); err != nil {
			return nil, err
		}
	}
	return ps, nil
}

func (ch chain) Decode(ps []*commonpb.Payload) ([]*commonpb.Payload, error) {
	var err error
	for i := len(ch) - 1; i >= 0; i-- {
		if ps, err = ch[i].Decode(ps); err != nil {
			return nil, err
		}
	}
	return ps, nil
}

// ConfigurePayloads sets how payloads are encoded: stored outside Temporal
// when large (when store is set, sealed with enc), then encrypted with enc
// (when set).
func ConfigurePayloads(enc *Codec, store PayloadStore) {
	var ch chain
	if store != nil {
		claim := ClaimCodec{Store: store}
		if enc != nil {
			claim.Seal = enc
		}
		ch = append(ch, claim)
	}
	if enc != nil {
		ch = append(ch, enc)
	}
	if len(ch) == 0 {
		dataConverter = converter.GetDefaultDataConverter()
		failureConverter = temporal.GetDefaultFailureConverter()
		return
	}
	dataConverter = converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), ch)
	if store != nil {
		// Storing and reading large payloads calls the database from
		// workflow code; a slow call must not count as a deadlock.
		dataConverter = workflow.DataConverterWithoutDeadlockDetection(dataConverter)
	}
	failureConverter = temporal.NewDefaultFailureConverter(temporal.DefaultFailureConverterOptions{
		DataConverter: dataConverter, EncodeCommonAttributes: true,
	})
}

// IsClaimed reports whether a payload is a reference to a stored one.
func IsClaimed(p *commonpb.Payload) bool {
	d := string(p.GetData())
	return string(p.GetMetadata()[metaEncoding]) == encodingClaim && (strings.HasPrefix(d, "sha256:") || strings.HasPrefix(d, "hmac:"))
}
