// Package connector defines what the runtime needs from a connector
// implementation: a write target for the write guard and, optionally, an
// event source. Connectors are built from the compiled runtime spec by
// factories registered per connector name (architecture §7.1, AD-04: generic
// workers configured by data, no per-customer code).
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/meta"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Event is one business event read from a source system.
type Event struct {
	// ID is unique within the source and stable across re-reads. The
	// engine starts one run per ID, so an event that reports a record's
	// change names that version (see VersionID): each change starts its
	// own run, and the same change read twice starts one.
	ID string `json:"id"`
	// Position orders events within a source; cursors store it.
	Position int64           `json:"position"`
	Name     string          `json:"name"`
	Payload  json.RawMessage `json:"payload"`
	// Skip marks a position the source read past without an event to
	// start: items its filter left out. The engine moves the cursor to it
	// and starts nothing, so a long run of left-out items is not read again
	// on every poll. A source returns at most one, last.
	Skip bool `json:"skip,omitempty"`
}

// Instance is a connector bound to one system.
type Instance interface {
	writeguard.Target
	Close()
}

// Source is implemented by instances that emit events.
type Source interface {
	// Poll returns up to limit events named event with Position > after,
	// in Position order.
	Poll(ctx context.Context, event string, after int64, limit int) ([]Event, error)
}

// WebhookSource is implemented by sources that can also receive events
// pushed to them. Webhooks cut the delay to seconds; polling stays as the
// safety net that reconciles deliveries the system never made.
type WebhookSource interface {
	Source
	// Webhook returns how event arrives by webhook: ErrNoWebhook when it
	// is not configured, another error when it is but cannot be used (its
	// signing secret is missing).
	Webhook(event string) (Webhook, error)
}

// Sweeper is implemented by sources that can check which linked records
// still exist, for events that report deletions but cannot always (a
// change feed that keeps 30 days, or answers 1000 changes at most). The
// engine lists the IDs Turgon linked; the source makes the event for each
// record it no longer has, with the record's ID, as the event would.
type Sweeper interface {
	// Sweeps reports how event sweeps: the entity whose links name its
	// records, and how often. ok is false when it does not sweep.
	Sweeps(event string) (entity string, every time.Duration, ok bool)
	// SweepBatch is the most IDs Missing takes at once.
	SweepBatch(event string) int
	// Missing returns an event for each of ids the system no longer has;
	// one marked Skip went another way than the event reports (an order
	// posted as an invoice), and is counted as handled without a run.
	Missing(ctx context.Context, event string, ids []string) ([]Event, error)
}

// Starter is implemented by sources whose events may start reading from
// the time they are first polled rather than from the beginning: an event
// such as "orders closed", whose whole history would otherwise start a run
// per order ever closed. StartPosition reports the position to begin
// after, given the time of the first poll, and ok false to read from the
// beginning.
type Starter interface {
	StartPosition(event string, now time.Time) (pos int64, ok bool)
}

// SweepStatus is how a sweep stands, for the console and `turgon sweeps`.
type SweepStatus struct {
	// Sweep names it: workflow@endpoint/event#sweep.
	Sweep string `json:"sweep"`
	// Due is when the next pass works on it; InRound, whether a round is
	// under way (it stopped after a pass's batches, or after an error).
	Due     time.Time `json:"due"`
	InRound bool      `json:"inRound"`
	// LastRound is when the last round ended, if one did.
	LastRound *time.Time `json:"lastRound,omitempty"`
	// Error is the last pass's error, if it failed.
	Error string `json:"error,omitempty"`
	// Pending are the records found gone once, to start if the next round
	// still finds them gone; Started, those started, by the sweep or by
	// their own event; Skipped, those gone another way than the event
	// reports (an order posted as an invoice), with no run.
	Pending int `json:"pending"`
	Started int `json:"started"`
	Skipped int `json:"skipped"`
	// History is what the sweep's passes did, day by day (UTC), oldest
	// first, over the last SweepHistoryDays days; days without a pass are
	// left out.
	History []SweepDay `json:"history"`
}

// SweepHistoryDays is how many days of a sweep's passes are kept.
const SweepHistoryDays = 14

// SweepPass is what one pass of a sweep did: the linked records it asked
// about, those it found gone for the first time (pending), those it started
// or skipped (gone another way), and its error, if it failed. Asked counts
// every linked record the pass read, those whose ID the connector would not
// put in a request (rest's sweep.idPattern) included: they are taken as
// present, never as gone.
type SweepPass struct {
	Asked   int
	Found   int
	Started int
	Skipped int
	Error   string
}

// SweepDay sums a day's passes of a sweep.
type SweepDay struct {
	// Day is the UTC date, 2026-12-09.
	Day     string `json:"day"`
	Passes  int    `json:"passes"`
	Asked   int    `json:"asked"`
	Found   int    `json:"found"`
	Started int    `json:"started"`
	Skipped int    `json:"skipped"`
	// Errors counts the passes that failed.
	Errors int `json:"errors"`
}

// Streamer is implemented by sources that push some events over a
// subscription the source system keeps open (Salesforce's Pub/Sub API),
// resuming from an opaque position of the system's own rather than an
// ordered number. The runtime stores what arrives in its inbox, in the
// same transaction as the position to resume after it, so an event is
// never lost to a crash and never read twice.
type Streamer interface {
	// Streams reports whether event arrives by Stream instead of Poll.
	Streams(event string) bool
	// Stream subscribes to event from resume (nil: from now) and calls
	// deliver for each batch, with the position to resume after it, until
	// ctx ends or the subscription fails. A batch may carry no events and
	// only a newer position. deliver must return before more is read; if it
	// fails, Stream returns its error.
	Stream(ctx context.Context, event string, resume []byte, deliver func(events []Event, resume []byte) error) error
}

// Discoverer is implemented by connectors that can read what their system
// holds: the objects their configuration uses, and those named in objects
// (table, sObject or entity set names). It feeds the metadata graph.
type Discoverer interface {
	Discover(ctx context.Context, objects []string) (meta.Catalog, error)
}

// RefusalLearner is implemented by discoverers whose systems declare no
// schema for some records (a REST API without an OpenAPI description):
// from writes the system refused, it marks the fields the refusals name
// as missing and required in the catalog, with meta.Learn.
type RefusalLearner interface {
	LearnRefusals(cat *meta.Catalog, refusals []meta.Refusal)
}

// Exporter is implemented by sources that read a large set of records at
// once (Salesforce's Bulk API), for loads such as linking every record to
// its master record at go-live.
type Exporter interface {
	// Export reads the named export and calls each for every record
	// (field name to value, "" when empty), until each fails; it returns
	// how many records it passed on.
	Export(ctx context.Context, name string, each func(record map[string]string) error) (int, error)
}

// Webhook verifies and parses deliveries of one event.
type Webhook interface {
	// Receive checks a delivery's signature and returns the events it
	// carries, without positions (the inbox assigns them). A delivery that
	// is authentic but not for this event returns no events.
	Receive(header http.Header, body []byte, now time.Time) ([]Event, error)
}

var (
	// ErrNoWebhook: the event is not configured to arrive by webhook.
	ErrNoWebhook = errors.New("event is not configured for webhooks")
	// ErrUnauthenticated: a delivery's signature is missing, wrong or expired.
	ErrUnauthenticated = errors.New("webhook signature is missing, invalid or expired")
)

// ConfigSecretRefs returns the secret references inside a connector's
// configuration: the values of its "secretRef" fields at any depth, such
// as a webhook's signing secret. Sorted, without duplicates.
func ConfigSecretRefs(cfg json.RawMessage) []string {
	var doc any
	if json.Unmarshal(cfg, &doc) != nil {
		return nil
	}
	seen := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if ref, ok := child.(string); ok && k == "secretRef" && ref != "" {
					seen[ref] = true
				}
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(doc)
	out := make([]string, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// SecretResolver turns a secret reference into its value at runtime.
// Values are never written to specs, logs or audit records.
type SecretResolver interface {
	Resolve(ctx context.Context, ref string) (string, error)
}

// Factory builds an instance from its compiled configuration.
type Factory func(ctx context.Context, cfg compiler.ConnectorConfig, secrets SecretResolver) (Instance, error)

// Registry maps connector names to factories.
type Registry map[string]Factory

// EnvSecrets resolves references from environment variables, for
// development and CI: "openbao://shop-db/dsn" reads TURGON_SECRET_SHOP_DB_DSN.
// Production resolves references against OpenBao or a cloud secret manager.
type EnvSecrets struct{}

// EnvName returns the variable EnvSecrets reads for ref.
func EnvName(ref string) string {
	if i := strings.Index(ref, "://"); i >= 0 {
		ref = ref[i+3:]
	}
	var b strings.Builder
	b.WriteString("TURGON_SECRET_")
	for _, r := range ref {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToUpper(r))
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (EnvSecrets) Resolve(_ context.Context, ref string) (string, error) {
	name := EnvName(ref)
	if v, ok := os.LookupEnv(name); ok {
		return v, nil
	}
	return "", fmt.Errorf("secret %s: set %s", ref, name)
}

// StaticSecrets resolves references from a map; for tests.
type StaticSecrets map[string]string

func (s StaticSecrets) Resolve(_ context.Context, ref string) (string, error) {
	if v, ok := s[ref]; ok {
		return v, nil
	}
	return "", fmt.Errorf("secret %s: not found", ref)
}

// CheckResult is one connectivity or configuration check, with a
// plain-language fix when it fails (pipeline stage 1, "Connect").
type CheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

// Checker is implemented by connectors that can verify their connection
// and configuration against the live system.
type Checker interface {
	Check(ctx context.Context) []CheckResult
}

// Pass and Fail build check results.
func Pass(name, detail string) CheckResult { return CheckResult{Name: name, OK: true, Detail: detail} }
func Fail(name, detail, fix string) CheckResult {
	return CheckResult{Name: name, Detail: detail, Fix: fix}
}

// NetworkFix explains common network errors in plain language.
func NetworkFix(err error, target string) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "refused"):
		return fmt.Sprintf("Nothing is listening at %s. Check the host and port, and that the service is running.", target)
	case strings.Contains(msg, "no such host"):
		return fmt.Sprintf("The host in %s does not resolve. Check the name and the cluster's DNS.", target)
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return fmt.Sprintf("%s did not answer in time. A firewall or network policy is probably blocking the connection from this node.", target)
	case strings.Contains(msg, "certificate") || strings.Contains(msg, "x509") || strings.Contains(msg, "tls"):
		return fmt.Sprintf("TLS to %s failed. Install the issuing CA in the trust store, or check the certificate's host name.", target)
	case strings.Contains(msg, "password authentication failed") || strings.Contains(msg, "authentication"):
		return "The credentials were rejected. Check the user and password in the secret."
	}
	return ""
}

// VersionID names one version of a record: its ID and the change's
// position (a modification time), as in 42@1762369200. A change feed's
// events use it, so a record changed again after its first run succeeded
// starts a new run instead of being taken for the same event. Writes stay
// idempotent by their own keys, so a run for a change that writes nothing
// new finds the earlier write.
func VersionID(id string, version int64) string {
	return id + "@" + strconv.FormatInt(version, 10)
}

// RecordID is the record a VersionID names: id@version gives id. Other
// IDs are returned as they are.
func RecordID(eventID string) string {
	if i := strings.LastIndexByte(eventID, '@'); i > 0 {
		if _, err := strconv.ParseInt(eventID[i+1:], 10, 64); err == nil {
			return eventID[:i]
		}
	}
	return eventID
}

// AgeDaysField is the payload field an event with an age carries it in, in
// whole days, so a recipe can say how old its records are ("still open
// after 10 days").
const AgeDaysField = "turgonAgeDays"

// StampAge sets AgeDaysField on each event's payload (a JSON object),
// skip markers aside.
func StampAge(events []Event, age time.Duration) ([]Event, error) {
	days := int(age / (24 * time.Hour))
	for i, ev := range events {
		if ev.Skip {
			continue // a position read past: no record
		}
		var rec map[string]any
		dec := json.NewDecoder(strings.NewReader(string(ev.Payload)))
		dec.UseNumber() // keeps large IDs exact
		if err := dec.Decode(&rec); err != nil || rec == nil {
			return nil, fmt.Errorf("event %s: payload is not a JSON object", ev.ID)
		}
		rec[AgeDaysField] = days
		p, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		events[i].Payload = p
	}
	return events, nil
}
