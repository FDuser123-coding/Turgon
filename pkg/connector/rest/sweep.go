package rest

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
	// {{ids}} renders each ID by Each, joined by Join ('130','131' by
	// default), and {{limit}} their number.
	Path   string            `json:"path"`
	Params map[string]string `json:"params,omitempty"`
	// Method is GET (default) or POST, for a query API that takes the query
	// as a JSON body (NetSuite's SuiteQL); Body's strings render {{ids}}
	// and {{limit}} as Params do. Headers are sent with the sweep's
	// requests, e.g. NetSuite's "Prefer: transient".
	Method  string            `json:"method,omitempty"`
	Body    any               `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// Each renders one ID in {{ids}}, where {{id}} is the ID (default
	// '{{id}}'); Join separates them (default ","). Exact Online's OData
	// takes "OrderID eq guid'{{id}}'" joined by " or ".
	Each string `json:"each,omitempty"`
	Join string `json:"join,omitempty"`
	// Items is the dotted path of the array of records in the answer; ID
	// is the field naming each one's ID (default: the event's id field).
	Items string `json:"items"`
	ID    string `json:"id,omitempty"`
	// Batch is the most IDs asked about at once (default 100). The answer
	// must fit one page: a sweep reads no further, so an answer that says
	// it has more fails the pass rather than take the rest for gone.
	Batch int `json:"batch,omitempty"`
	// IDPattern is a regular expression every ID put in the request must
	// match, for a query that takes them unquoted ("^[0-9]+$" for NetSuite,
	// a GUID for Business Central): one that does not is left out, as an ID
	// holding a quote always is, rather than break its whole batch.
	IDPattern string `json:"idPattern,omitempty"`
	// Unless finds, among the records gone, those that went another way
	// than the event reports: Business Central deletes a sales order once
	// it is posted, as an invoice naming it. Those are reported as skips:
	// the engine counts them as handled and starts nothing.
	Unless *SweepUnless `json:"unless,omitempty"`
	// Missing are the fields of the event made for a record that is gone,
	// beside its ID: dotted field -> value, where {{now}} renders the time
	// it was found gone (RFC 3339, UTC) and {{nowMillis}} the same time in
	// Unix milliseconds ("/Date({{nowMillis}})/" for a Microsoft JSON date).
	Missing map[string]string `json:"missing,omitempty"`
}

// SweepUnless asks, for some records gone, which ones a GET of Path finds
// elsewhere: Params render {{ids}} by Each and Join as Sweep's do, and ID is
// the field of each answered item naming the gone record (orderId).
type SweepUnless struct {
	Path   string            `json:"path"`
	Params map[string]string `json:"params,omitempty"`
	Each   string            `json:"each,omitempty"`
	Join   string            `json:"join,omitempty"`
	Items  string            `json:"items"`
	ID     string            `json:"id"`
}

func (s *Sweep) validate(name string, e Event) error {
	if u := s.Unless; u != nil {
		if !strings.HasPrefix(u.Path, "/") || u.Items == "" || !fieldRE.MatchString(u.ID) {
			return fmt.Errorf("event %s: sweep.unless needs a path starting with /, items and an id field", name)
		}
		if u.Each != "" && !strings.Contains(u.Each, "{{id}}") {
			return fmt.Errorf("event %s: sweep.unless.each must contain {{id}}", name)
		}
	}
	switch s.Method {
	case "", http.MethodGet:
		if s.Body != nil {
			return fmt.Errorf("event %s: a GET sweep has no body", name)
		}
	case http.MethodPost:
	default:
		return fmt.Errorf("event %s: sweep.method must be GET or POST", name)
	}
	if s.Entity == "" || s.Path == "" || !strings.HasPrefix(s.Path, "/") || s.Items == "" {
		return fmt.Errorf("event %s: sweep needs entity, a path starting with / and items", name)
	}
	if d, err := time.ParseDuration(s.Every); err != nil || d < time.Minute {
		return fmt.Errorf("event %s: sweep.every must be a duration of a minute or more, such as 24h, not %q", name, s.Every)
	}
	if s.ID != "" && !fieldRE.MatchString(s.ID) {
		return fmt.Errorf("event %s: sweep: invalid id field %q", name, s.ID)
	}
	if s.Each != "" && !strings.Contains(s.Each, "{{id}}") {
		return fmt.Errorf("event %s: sweep.each must contain {{id}}", name)
	}
	if s.IDPattern != "" {
		if _, err := regexp.Compile(s.IDPattern); err != nil {
			return fmt.Errorf("event %s: sweep.idPattern: %v", name, err)
		}
	}
	if s.Batch < 0 || s.Batch > 1000 {
		return fmt.Errorf("event %s: sweep.batch must be between 1 and 1000 (0 or none: 100)", name)
	}
	if e.versioned() {
		// The made event's ID is the record's: a versioned event's IDs
		// name a change, and the sweep's would start a second run.
		return fmt.Errorf("event %s: sweep needs versioned: false, so a deletion read both ways starts one run", name)
	}
	idField := or(e.ID, "id")
	for k := range s.Missing {
		if !fieldRE.MatchString(k) {
			return fmt.Errorf("event %s: sweep: invalid missing field %q", name, k)
		}
		// The made event's ID field holds the record's ID.
		if k == idField || strings.HasPrefix(idField, k+".") || strings.HasPrefix(k, idField+".") {
			return fmt.Errorf("event %s: sweep: missing field %q would overwrite the event's id field %q", name, k, idField)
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
// that cannot be put in the request (it holds a quote, or does not match
// IDPattern) is left out.
func (c *Conn) Missing(ctx context.Context, event string, ids []string) ([]connector.Event, error) {
	e, ok := c.cfg.Events[event]
	if !ok || e.Sweep == nil {
		return nil, fmt.Errorf("rest: event %q does not sweep", event)
	}
	s := e.Sweep
	idField := or(e.ID, "id")
	var pattern *regexp.Regexp
	if s.IDPattern != "" {
		pattern = regexp.MustCompile(s.IDPattern) // validated
	}
	var asked []string
	for _, id := range ids {
		if id != "" && !strings.ContainsAny(id, `'"\`) && (pattern == nil || pattern.MatchString(id)) {
			asked = append(asked, id)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	present, err := c.findIDs(ctx, findReq{s.Method, s.Path, s.Params, s.Body, s.Headers, s.Each, s.Join, s.Items, or(s.ID, idField)}, asked)
	if err != nil {
		return nil, err
	}
	var gone []string
	for _, id := range asked {
		if !present[strings.ToLower(id)] {
			gone = append(gone, id)
		}
	}
	elsewhere := map[string]bool{}
	if u := s.Unless; u != nil && len(gone) > 0 {
		if elsewhere, err = c.findIDs(ctx, findReq{path: u.Path, params: u.Params, each: u.Each, join: u.Join, items: u.Items, idField: u.ID}, gone); err != nil {
			return nil, err
		}
	}
	now := c.now().UTC()
	var out []connector.Event
	for _, id := range gone {
		if elsewhere[strings.ToLower(id)] {
			// Gone another way (posted): handled, nothing to start.
			out = append(out, connector.Event{ID: id, Position: now.UnixMilli(), Name: event, Skip: true})
			continue
		}
		rec := map[string]any{}
		setDotted(rec, idField, id)
		for k, v := range s.Missing {
			v = strings.ReplaceAll(v, "{{nowMillis}}", strconv.FormatInt(now.UnixMilli(), 10))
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

// findReq is a request findIDs makes: method (GET by default), path,
// params and body render {{ids}} by each (default '{{id}}') joined by join
// (default ","), and {{limit}} their number; idField names each answered
// item's ID.
type findReq struct {
	method  string
	path    string
	params  map[string]string
	body    any
	headers map[string]string
	each    string
	join    string
	items   string
	idField string
}

// findIDs asks which of ids r finds. The IDs found are returned
// lower-cased (GUIDs differ in case).
func (c *Conn) findIDs(ctx context.Context, r findReq, ids []string) (map[string]bool, error) {
	each := or(r.each, "'{{id}}'")
	join := r.join
	if join == "" {
		join = ","
	}
	rendered := make([]string, len(ids))
	for i, id := range ids {
		rendered[i] = strings.ReplaceAll(each, "{{id}}", id)
	}
	fill := func(v string) string {
		return varRE.ReplaceAllStringFunc(v, func(m string) string {
			switch varRE.FindStringSubmatch(m)[1] {
			case "ids":
				return strings.Join(rendered, join)
			case "limit":
				return strconv.Itoa(len(ids))
			}
			return m
		})
	}
	q := url.Values{}
	for k, v := range r.params {
		q.Set(k, fill(v))
	}
	method, body := http.MethodGet, any(nil)
	if r.method == http.MethodPost {
		method, body = http.MethodPost, fillBody(r.body, fill, len(ids))
		if body == nil {
			body = map[string]any{}
		}
	}
	var resp any
	if err := c.do(ctx, method, r.path, q, headerOf(r.headers), body, &resp); err != nil {
		return nil, err
	}
	list, ok := lookup(resp, r.items).([]any)
	if !ok && !emptyList(resp, r.items) {
		return nil, fmt.Errorf("rest: %s: response has no item array at %q", r.path, r.items)
	}
	if morePages(resp) {
		// The records on the next page are there too: taking them for
		// gone would report deletions that never happened.
		return nil, fmt.Errorf("rest: %s: the answer for %d IDs has more pages than the sweep reads; lower sweep.batch", r.path, len(ids))
	}
	found := map[string]bool{}
	for _, it := range list {
		if item, ok := it.(map[string]any); ok {
			found[strings.ToLower(scalar(lookup(item, r.idField)))] = true
		}
	}
	return found, nil
}

// morePages reports whether an answer says it has another page: NetSuite's
// "hasMore", OData v4's "@odata.nextLink" or v2's "d.__next".
func morePages(resp any) bool {
	m, ok := resp.(map[string]any)
	if !ok {
		return false
	}
	if more, _ := m["hasMore"].(bool); more {
		return true
	}
	if next, _ := m["@odata.nextLink"].(string); next != "" {
		return true
	}
	if next, _ := m["odata.nextLink"].(string); next != "" {
		return true
	}
	next, _ := lookup(resp, "d.__next").(string)
	return next != ""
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
