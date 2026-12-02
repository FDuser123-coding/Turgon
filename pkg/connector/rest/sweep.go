package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fduser123-coding/turgon/pkg/connector"
)

// Sweep checks now and then which linked records still exist, for an
// event that reports deletions but cannot always: QuickBooks' change data
// capture shows a deletion only while fewer than 1000 changes follow it,
// and only for 30 days. The engine lists the IDs that Turgon linked of the
// sweep's entity in this connection; the connector asks the API which of
// them it still has, and makes the event for each one it no longer has,
// as the event would report it. Its ID is the record's, so a deletion read
// both ways starts one run.
type Sweep struct {
	// Entity is the linked entity whose records are checked (SalesOrder).
	Entity string `json:"entity"`
	// Every is how often, as a Go duration ("24h").
	Every string `json:"every"`
	// Path and Params ask for the records that still exist among some IDs:
	// {{ids}} renders them quoted and comma-separated ('130','131'), and
	// {{limit}} their number. Only GET.
	Path   string            `json:"path"`
	Params map[string]string `json:"params,omitempty"`
	// Items is the dotted path of the array of records in the answer; each
	// names its ID at the event's id field.
	Items string `json:"items"`
	// Batch is the most IDs asked about at once (default 100).
	Batch int `json:"batch,omitempty"`
	// Missing are the fields of the event made for a record that is gone,
	// beside its ID: dotted field -> value, where {{now}} renders the time
	// it was found gone (RFC 3339, UTC).
	Missing map[string]string `json:"missing,omitempty"`
}

func (s *Sweep) validate(name string, e Event) error {
	if s.Entity == "" || s.Path == "" || !strings.HasPrefix(s.Path, "/") || s.Items == "" {
		return fmt.Errorf("event %s: sweep needs entity, a path starting with / and items", name)
	}
	if d, err := time.ParseDuration(s.Every); err != nil || d < time.Minute {
		return fmt.Errorf("event %s: sweep.every must be a duration of a minute or more, such as 24h, not %q", name, s.Every)
	}
	if s.Batch < 0 || s.Batch > 1000 {
		return fmt.Errorf("event %s: sweep.batch must be between 1 and 1000", name)
	}
	if e.versioned() {
		// The made event's ID is the record's: a versioned event's IDs
		// name a change, and the sweep's would start a second run.
		return fmt.Errorf("event %s: sweep needs versioned: false, so a deletion read both ways starts one run", name)
	}
	for k := range s.Missing {
		if !fieldRE.MatchString(k) {
			return fmt.Errorf("event %s: sweep: invalid missing field %q", name, k)
		}
	}
	return nil
}

// Sweeps reports how event sweeps: the entity whose links name its
// records, and how often.
func (c *Conn) Sweeps(event string) (entity string, every time.Duration, ok bool) {
	e, found := c.cfg.Events[event]
	if !found || e.Sweep == nil {
		return "", 0, false
	}
	d, _ := time.ParseDuration(e.Sweep.Every) // validated
	return e.Sweep.Entity, d, true
}

// SweepBatch is the most IDs Missing takes at once.
func (c *Conn) SweepBatch(event string) int {
	if e, ok := c.cfg.Events[event]; ok && e.Sweep != nil && e.Sweep.Batch > 0 {
		return e.Sweep.Batch
	}
	return 100
}

// Missing returns an event for each of ids the API no longer has. An ID
// that cannot be put in the request (it holds a quote) is left out.
func (c *Conn) Missing(ctx context.Context, event string, ids []string) ([]connector.Event, error) {
	e, ok := c.cfg.Events[event]
	if !ok || e.Sweep == nil {
		return nil, fmt.Errorf("rest: event %q does not sweep", event)
	}
	s := e.Sweep
	idField := or(e.ID, "id")
	var asked []string
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || strings.ContainsAny(id, `'"\`) {
			continue
		}
		asked = append(asked, id)
		quoted = append(quoted, "'"+id+"'")
	}
	if len(asked) == 0 {
		return nil, nil
	}
	fill := func(v string) string {
		return varRE.ReplaceAllStringFunc(v, func(m string) string {
			switch varRE.FindStringSubmatch(m)[1] {
			case "ids":
				return strings.Join(quoted, ",")
			case "limit":
				return strconv.Itoa(len(asked))
			}
			return m
		})
	}
	q := url.Values{}
	for k, v := range s.Params {
		q.Set(k, fill(v))
	}
	var resp any
	if err := c.do(ctx, http.MethodGet, s.Path, q, nil, nil, &resp); err != nil {
		return nil, err
	}
	list, ok := lookup(resp, s.Items).([]any)
	if !ok && !emptyList(resp, s.Items) {
		return nil, fmt.Errorf("rest: %s: response has no item array at %q", s.Path, s.Items)
	}
	present := map[string]bool{}
	for _, it := range list {
		if item, ok := it.(map[string]any); ok {
			present[scalar(lookup(item, idField))] = true
		}
	}
	now := c.now().UTC()
	var out []connector.Event
	for _, id := range asked {
		if present[id] {
			continue
		}
		rec := map[string]any{}
		setDotted(rec, idField, id)
		for k, v := range s.Missing {
			setDotted(rec, k, strings.ReplaceAll(v, "{{now}}", now.Format(time.RFC3339)))
		}
		payload, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		out = append(out, connector.Event{ID: id, Position: now.UnixMilli(), Name: event, Payload: payload})
	}
	return out, nil
}

// setDotted sets a dotted field in a record, making the objects on its way.
func setDotted(rec map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := rec[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			rec[p] = next
		}
		rec = next
	}
	rec[parts[len(parts)-1]] = v
}
