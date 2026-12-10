package sap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector"
)

// Sweep checks now and then which linked entities still exist, for an
// event that reports deletions but can miss some: S/4HANA publishes
// SalesOrder.Deleted to Event Mesh, but a message is lost if the queue was
// not subscribed yet, was deleted, or set it aside after its redelivery
// limit. The engine lists the IDs Turgon linked of Entity in this
// connection; the sweep asks the OData API which of them it still has, and
// makes the event for each one gone, its ID the entity's key.
type Sweep struct {
	// Entity is the linked entity whose records are checked (SalesOrder).
	Entity string `json:"entity"`
	// Every is how often, as a Go duration ("6h").
	Every string `json:"every"`
	// Service, EntitySet and Key name the entities asked about: $filter is
	// "Key eq '1' or Key eq '2' ...".
	Service   string `json:"service"`
	EntitySet string `json:"entitySet"`
	Key       string `json:"key"`
	// Batch is the most IDs asked about at once (default 50).
	Batch int `json:"batch,omitempty"`
	// Missing are the fields of the event made for an entity that is gone,
	// beside its key: field -> value, where {{now}} renders the time it was
	// found gone (RFC 3339, UTC).
	Missing map[string]string `json:"missing,omitempty"`
}

var keyValueRE = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,40}$`)

func (c Config) validateSweeps() error {
	for name, s := range c.Sweeps {
		where := "sweep " + name
		_, polled := c.Events[name]
		_, subscribed := c.Subscriptions[name]
		if !polled && !subscribed {
			return fmt.Errorf("%s: no event or subscription of that name", where)
		}
		if polled {
			// A polled event's IDs name a change (VersionID): the sweep's
			// would start a second run for a deletion read both ways.
			return fmt.Errorf("%s: only a subscription with an id field can be swept, not a polled event", where)
		}
		if c.Subscriptions[name].ID == "" {
			return fmt.Errorf("%s: subscription %s needs an id field (the object's key), so a deletion read both ways starts one run", where, name)
		}
		if s.Entity == "" || !serviceRE.MatchString(s.Service) || !identRE.MatchString(s.EntitySet) || !identRE.MatchString(s.Key) {
			return fmt.Errorf("%s: entity, service, entitySet and key are required", where)
		}
		if d, err := time.ParseDuration(s.Every); err != nil || d < time.Minute {
			return fmt.Errorf("%s: every must be a duration of a minute or more, such as 6h, not %q", where, s.Every)
		}
		if s.Batch < 0 || s.Batch > 100 {
			return fmt.Errorf("%s: batch must be between 1 and 100 (0 or none: 50)", where)
		}
		for k := range s.Missing {
			if !identRE.MatchString(k) || k == s.Key {
				return fmt.Errorf("%s: invalid missing field %q", where, k)
			}
		}
	}
	return nil
}

// Sweeps reports how event sweeps: the entity whose links name its
// records, and how often.
func (c *Conn) Sweeps(event string) (entity string, every time.Duration, ok bool) {
	s, found := c.cfg.Sweeps[event]
	if !found {
		return "", 0, false
	}
	d, _ := time.ParseDuration(s.Every) // validated
	return s.Entity, d, true
}

// SweepBatch is the most IDs Missing takes at once.
func (c *Conn) SweepBatch(event string) int {
	if s, ok := c.cfg.Sweeps[event]; ok && s.Batch > 0 {
		return s.Batch
	}
	return 50
}

// Missing returns an event for each of ids the API no longer has. An ID
// that is not a plain key (letters, digits, _ . / -) is left out.
func (c *Conn) Missing(ctx context.Context, event string, ids []string) ([]connector.Event, error) {
	s, ok := c.cfg.Sweeps[event]
	if !ok {
		return nil, fmt.Errorf("sap: event %q does not sweep", event)
	}
	var asked, terms []string
	for _, id := range ids {
		if keyValueRE.MatchString(id) {
			asked = append(asked, id)
			terms = append(terms, s.Key+" eq "+literal(id))
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	q := url.Values{"$filter": {strings.Join(terms, " or ")}, "$select": {s.Key}, "$top": {strconv.Itoa(len(asked))}}
	r, err := c.do(ctx, http.MethodGet, c.url(s.Service, s.EntitySet, q), nil, nil)
	if err != nil {
		return nil, err
	}
	var page struct {
		D struct {
			Next string `json:"__next"`
		} `json:"d"`
	}
	if json.Unmarshal(r.body, &page) == nil && page.D.Next != "" {
		// The rest are there too: taking them for gone would report
		// deletions that never happened.
		return nil, fmt.Errorf("sap: %s: the answer for %d IDs has more pages than the sweep reads; lower its batch", s.EntitySet, len(asked))
	}
	recs, err := collection(r)
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, rec := range recs {
		present[fmt.Sprint(rec[s.Key])] = true
	}
	now := time.Now().UTC()
	var out []connector.Event
	for _, id := range asked {
		if present[id] {
			continue
		}
		rec := map[string]any{s.Key: id}
		for k, v := range s.Missing {
			rec[k] = strings.ReplaceAll(v, "{{now}}", now.Format(time.RFC3339))
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		out = append(out, connector.Event{ID: id, Position: now.UnixMilli(), Name: event, Payload: b})
	}
	return out, nil
}
