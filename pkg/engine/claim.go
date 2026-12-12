package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
)

// Large payloads do not travel through Temporal (claim check): a payload
// over ClaimThreshold is stored in Turgon's database under its SHA-256 and
// only that reference goes into the workflow's history. A run's input and
// every step's document can then be as large as an enterprise export
// (Temporal refuses messages over 4 MiB and warns above 512 KiB). The
// stored bytes are what the encryption codec produced, when payload keys
// are set, and are checked against their hash when read back.

// ClaimThreshold is the largest payload kept inline in Temporal.
const ClaimThreshold = 256 << 10

// MaxClaimBytes is the largest payload stored.
const MaxClaimBytes = 64 << 20

const encodingClaim = "binary/turgon-claim"

// PayloadStore keeps large payloads by key.
type PayloadStore interface {
	PutPayload(ctx context.Context, key string, data []byte) error
	GetPayload(ctx context.Context, key string) ([]byte, error)
}

// ClaimCodec moves payloads over ClaimThreshold into a PayloadStore.
type ClaimCodec struct {
	Store   PayloadStore
	Timeout time.Duration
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
		data, err := p.Marshal()
		if err != nil {
			return nil, err
		}
		if len(data) > MaxClaimBytes {
			return nil, fmt.Errorf("a payload of %d MiB is over the %d MiB Turgon stores", len(data)>>20, MaxClaimBytes>>20)
		}
		sum := sha256.Sum256(data)
		key := "sha256:" + hex.EncodeToString(sum[:])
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
		sum := sha256.Sum256(data)
		if "sha256:"+hex.EncodeToString(sum[:]) != key {
			return nil, fmt.Errorf("the large payload %s does not match its hash: it was changed in the database", key)
		}
		var dec commonpb.Payload
		if err := dec.Unmarshal(data); err != nil {
			return nil, err
		}
		out[i] = &dec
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

// ConfigurePayloads sets how payloads are encoded: encrypted with enc (when
// set), then stored outside Temporal when large (when store is set).
func ConfigurePayloads(enc *Codec, store PayloadStore) {
	var ch chain
	if enc != nil {
		ch = append(ch, enc)
	}
	if store != nil {
		ch = append(ch, ClaimCodec{Store: store})
	}
	if len(ch) == 0 {
		dataConverter = converter.GetDefaultDataConverter()
		failureConverter = temporal.GetDefaultFailureConverter()
		return
	}
	dataConverter = converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), ch)
	failureConverter = temporal.NewDefaultFailureConverter(temporal.DefaultFailureConverterOptions{
		DataConverter: dataConverter, EncodeCommonAttributes: true,
	})
}

// IsClaimed reports whether a payload is a reference to a stored one.
func IsClaimed(p *commonpb.Payload) bool {
	return string(p.GetMetadata()[metaEncoding]) == encodingClaim && strings.HasPrefix(string(p.GetData()), "sha256:")
}
