// Package salesforce is the prototype's native Salesforce connector
// (architecture §13: REST API reads and writes, OAuth with a dedicated
// integration user, API limits declared in the manifest).
//
// Events are read by polling SOQL on SystemModstamp, a sanctioned REST
// read, or received over the Pub/Sub API (change data capture and platform
// events, see Subscription).
// Updates capture the previous values of the fields they change, so the
// restore action can undo them exactly.
package salesforce

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iskorotkov/avro/v2"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Name is the connector name this package implements.
const Name = "salesforce"

// DefaultAPIVersion is the REST API version used unless configured.
const DefaultAPIVersion = "61.0"

// Config is the connection-specific configuration.
type Config struct {
	APIVersion string                `json:"apiVersion,omitempty"`
	Events     map[string]EventQuery `json:"events,omitempty"`
	Operations map[string]Operation  `json:"operations,omitempty"`
	// Subscriptions are events received over the Pub/Sub API, by name.
	Subscriptions map[string]Subscription `json:"subscriptions,omitempty"`
	// PubSubEndpoint defaults to DefaultPubSubEndpoint.
	PubSubEndpoint string `json:"pubsubEndpoint,omitempty"`
	// Exports are record sets read at once with the Bulk API (bulk.go).
	Exports map[string]Export `json:"exports,omitempty"`
}

// EventQuery defines an event as the records matching a SOQL condition,
// ordered by SystemModstamp. Fields may include relationship subqueries.
type EventQuery struct {
	SObject string   `json:"sobject"`
	Where   string   `json:"where,omitempty"`
	Fields  []string `json:"fields"`
}

// Operation binds a manifest operation to an sObject.
type Operation struct {
	SObject string `json:"sobject"`
	// Action is update (set fields on a record), upsert (create or update
	// the record an external ID field identifies), restore (undo an update
	// or an upsert, given its result), or get (read a record by ID).
	Action string `json:"action"`
	// IDField is the payload field holding the record ID (update only).
	IDField string `json:"idField,omitempty"`
	// ExternalIDField is the Salesforce field marked External ID that an
	// upsert matches on, e.g. ERP_Customer_Number__c; KeyField is the
	// payload field holding its value (upsert only). Matching on the ERP's
	// own number makes a retried or repeated write find its record. An
	// upsert's Fields may set a lookup through the related record's
	// external ID, as "Account__r.ERP_Customer_Number__c": Salesforce finds
	// the account itself.
	ExternalIDField string `json:"externalIdField,omitempty"`
	KeyField        string `json:"keyField,omitempty"`
	// Fields maps Salesforce field names to payload fields (update), or to
	// the names a get returns them under.
	Fields map[string]string `json:"fields,omitempty"`
}

// UpdateResult is what an update returns and what restore consumes.
type UpdateResult struct {
	SObject  string         `json:"sobject"`
	ID       string         `json:"id"`
	Previous map[string]any `json:"previous"`
	Applied  map[string]any `json:"applied"`
	// For an upsert: the external ID it matched on, and whether it created
	// the record (restore then deletes it) rather than updating one.
	ExternalIDField string `json:"externalIdField,omitempty"`
	ExternalID      string `json:"externalId,omitempty"`
	Created         bool   `json:"created,omitempty"`
}

var (
	identRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	idRE    = regexp.MustCompile(`^[A-Za-z0-9]{15}([A-Za-z0-9]{3})?$`)
)

func (c Config) validate() error {
	for name, q := range c.Events {
		if !identRE.MatchString(q.SObject) || len(q.Fields) == 0 {
			return fmt.Errorf("event %s: sobject and fields are required", name)
		}
		for _, part := range append(append([]string{}, q.Fields...), q.Where) {
			if strings.ContainsAny(part, ";") {
				return fmt.Errorf("event %s: SOQL fragments must not contain ';'", name)
			}
		}
	}
	for name, sub := range c.Subscriptions {
		if err := sub.validate(name); err != nil {
			return err
		}
		if _, dup := c.Events[name]; dup {
			return fmt.Errorf("event %s is both a SOQL event and a subscription", name)
		}
	}
	for name, e := range c.Exports {
		if err := e.validate(name); err != nil {
			return err
		}
	}
	for name, op := range c.Operations {
		if !identRE.MatchString(op.SObject) {
			return fmt.Errorf("operation %s: invalid sobject %q", name, op.SObject)
		}
		switch op.Action {
		case "update":
			if op.IDField == "" || len(op.Fields) == 0 {
				return fmt.Errorf("operation %s: update needs idField and fields", name)
			}
			for f := range op.Fields {
				if !identRE.MatchString(f) {
					return fmt.Errorf("operation %s: invalid field %q", name, f)
				}
			}
		case "upsert":
			if !identRE.MatchString(op.ExternalIDField) || op.KeyField == "" || len(op.Fields) == 0 {
				return fmt.Errorf("operation %s: upsert needs externalIdField, keyField and fields", name)
			}
			for f := range op.Fields {
				rel, ext, related := strings.Cut(f, ".")
				var ok bool
				if related { // Account__r.ERP_Customer_Number__c: one level
					ok = identRE.MatchString(rel) && identRE.MatchString(ext)
				} else {
					ok = identRE.MatchString(f) && !strings.EqualFold(f, op.ExternalIDField)
				}
				if !ok {
					return fmt.Errorf("operation %s: invalid field %q (the external ID is set from keyField; a lookup is Relationship.ExternalIdField)", name, f)
				}
			}
		case "restore":
		case "get":
			if len(op.Fields) == 0 {
				return fmt.Errorf("operation %s: get needs fields", name)
			}
			for f, as := range op.Fields {
				if !identRE.MatchString(f) || !identRE.MatchString(as) {
					return fmt.Errorf("operation %s: invalid field mapping %q: %q", name, f, as)
				}
			}
		default:
			return fmt.Errorf("operation %s: unknown action %q", name, op.Action)
		}
	}
	return nil
}

// Factory builds a connector. The secret is Credentials as JSON.
func Factory(ctx context.Context, cfg compiler.ConnectorConfig, secrets connector.SecretResolver) (connector.Instance, error) {
	var c Config
	if len(cfg.Config) > 0 {
		if err := json.Unmarshal(cfg.Config, &c); err != nil {
			return nil, fmt.Errorf("salesforce %s: config: %w", cfg.Endpoint, err)
		}
	}
	secret, err := secrets.Resolve(ctx, cfg.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("salesforce %s: %w", cfg.Endpoint, err)
	}
	conn, err := New(secret, c, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("salesforce %s: %w", cfg.Endpoint, err)
	}
	return conn, nil
}

// Conn is a connector instance.
type Conn struct {
	cfg  Config
	sess *session
	schemaCache
	// PageLimit caps pages read per poll. Default 50.
	PageLimit int
	// BulkPoll is the first wait between checks of a Bulk API job (it
	// doubles up to 10s); BulkPageSize the records per results page.
	// Defaults 1s and 50,000.
	BulkPoll     time.Duration
	BulkPageSize int
}

var (
	_ connector.Instance   = (*Conn)(nil)
	_ connector.Source     = (*Conn)(nil)
	_ writeguard.Confirmer = (*Conn)(nil)
)

// New returns a connector for the given credentials JSON.
func New(secret string, cfg Config, client *http.Client) (*Conn, error) {
	if cfg.APIVersion == "" {
		cfg.APIVersion = DefaultAPIVersion
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	creds, key, err := parseCredentials(secret)
	if err != nil {
		return nil, err
	}
	return &Conn{cfg: cfg, sess: &session{creds: creds, key: key, http: client, now: time.Now}, PageLimit: 50,
		schemaCache: schemaCache{schemas: map[string]avro.Schema{}}}, nil
}

func (c *Conn) Close() { c.closePubSub() }

// APIError is an error response from the Salesforce API.
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("salesforce %d %s: %s", e.Status, e.Code, e.Msg)
}

// permanent reports errors that retrying cannot fix. Limits, lock
// contention and server errors are retryable.
func (e *APIError) permanent() bool {
	switch e.Code {
	case "REQUEST_LIMIT_EXCEEDED", "UNABLE_TO_LOCK_ROW", "SERVER_UNAVAILABLE", "INVALID_SESSION_ID":
		return false
	}
	// 300: an upsert's external ID matches several records, which no
	// retry changes.
	return e.Status == http.StatusBadRequest || e.Status == http.StatusNotFound || e.Status == http.StatusForbidden ||
		e.Status == http.StatusMultipleChoices
}

// do sends an API request with a JSON body and decodes a JSON response,
// logging in or refreshing the token as needed.
func (c *Conn) do(ctx context.Context, method, path string, body any, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	_, data, err := c.send(ctx, method, path, payload, "application/json")
	if err != nil {
		return err
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// send sends a request (a JSON payload, if any) and returns the response
// in the representation accept asks for.
func (c *Conn) send(ctx context.Context, method, path string, payload []byte, accept string) (http.Header, []byte, error) {
	for attempt := 0; ; attempt++ {
		token, instance, err := c.sess.current(ctx)
		if err != nil {
			return nil, nil, err
		}
		target := path
		if !strings.HasPrefix(path, "http") {
			target = instance + path
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", accept)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.sess.http.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("salesforce %s %s: %w", method, redactQuery(path), err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.sess.invalidate(token)
			continue
		}
		if resp.StatusCode >= 300 {
			apiErr := &APIError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(data))}
			var errs []struct {
				Message   string `json:"message"`
				ErrorCode string `json:"errorCode"`
			}
			if json.Unmarshal(data, &errs) == nil && len(errs) > 0 {
				apiErr.Code, apiErr.Msg = errs[0].ErrorCode, errs[0].Message
			}
			if apiErr.permanent() {
				return nil, nil, fmt.Errorf("%w: %w", writeguard.ErrInvalid, apiErr)
			}
			return nil, nil, apiErr
		}
		return resp.Header, data, nil
	}
}

// redactQuery drops a URL's query, which can quote record values (SOQL).
func redactQuery(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i]
	}
	return path
}

func (c *Conn) base() string { return "/services/data/v" + c.cfg.APIVersion }

// Poll returns records matching the event query modified after the
// position (Unix milliseconds of SystemModstamp). A poll never ends in the
// middle of a group of records sharing one timestamp, so a strict
// "greater than" cursor cannot skip records.
func (c *Conn) Poll(ctx context.Context, event string, after int64, limit int) ([]connector.Event, error) {
	q, ok := c.cfg.Events[event]
	if !ok && c.Streams(event) {
		return nil, fmt.Errorf("salesforce: event %q arrives over the Pub/Sub API, not by polling", event)
	}
	if !ok {
		return nil, fmt.Errorf("salesforce: event %q is not configured on this connection", event)
	}
	fields := append([]string{}, q.Fields...)
	if !containsFold(fields, "Id") {
		fields = append(fields, "Id")
	}
	if !containsFold(fields, "SystemModstamp") {
		fields = append(fields, "SystemModstamp")
	}
	where := "SystemModstamp > " + time.UnixMilli(after).UTC().Format("2006-01-02T15:04:05.000Z")
	if q.Where != "" {
		where = "(" + q.Where + ") AND " + where
	}
	soql := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY SystemModstamp, Id", strings.Join(fields, ", "), q.SObject, where)

	var events []connector.Event
	next := c.base() + "/query?q=" + url.QueryEscape(soql)
	for pages := 1; next != ""; pages++ {
		var res struct {
			Done           bool             `json:"done"`
			NextRecordsURL string           `json:"nextRecordsUrl"`
			Records        []map[string]any `json:"records"`
		}
		if err := c.do(ctx, http.MethodGet, next, nil, &res); err != nil {
			return nil, err
		}
		for _, rec := range res.Records {
			ev, err := toEvent(event, rec)
			if err != nil {
				return nil, err
			}
			events = append(events, ev)
		}
		next = ""
		if !res.Done {
			next = res.NextRecordsURL
		}
		if next != "" && (len(events) >= limit || pages >= c.PageLimit) {
			// The batch is full: end it at a timestamp boundary, leaving the
			// trailing group for the next poll. If every record shares one
			// timestamp, keep reading until it changes.
			if cut := boundary(events); cut > 0 {
				return events[:cut], nil
			}
			if pages >= 10*c.PageLimit {
				return nil, fmt.Errorf("salesforce: more than %d pages of %s share one SystemModstamp", pages, q.SObject)
			}
		}
	}
	return events, nil
}

// boundary returns the length of events without its trailing group of
// records sharing the last position.
func boundary(events []connector.Event) int {
	cut := len(events)
	for cut > 0 && events[cut-1].Position == events[len(events)-1].Position {
		cut--
	}
	return cut
}

func toEvent(name string, rec map[string]any) (connector.Event, error) {
	id, _ := rec["Id"].(string)
	stamp, _ := rec["SystemModstamp"].(string)
	t, err := time.Parse("2006-01-02T15:04:05.000-0700", stamp)
	if err != nil {
		return connector.Event{}, fmt.Errorf("salesforce: record %s has invalid SystemModstamp %q", id, stamp)
	}
	stripAttributes(rec)
	payload, err := json.Marshal(rec)
	if err != nil {
		return connector.Event{}, err
	}
	return connector.Event{ID: connector.VersionID(id, t.UnixMilli()), Position: t.UnixMilli(), Name: name, Payload: payload}, nil
}

// stripAttributes removes the API's per-record metadata, recursively.
func stripAttributes(v any) {
	switch x := v.(type) {
	case map[string]any:
		delete(x, "attributes")
		for _, child := range x {
			stripAttributes(child)
		}
	case []any:
		for _, child := range x {
			stripAttributes(child)
		}
	}
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), s) {
			return true
		}
	}
	return false
}

func (c *Conn) operation(name string) (Operation, error) {
	op, ok := c.cfg.Operations[name]
	if !ok {
		return Operation{}, fmt.Errorf("salesforce: operation %q is not configured on this connection", name)
	}
	return op, nil
}

// externalKey renders an external ID value: a string, or a whole number
// (ERP customer numbers often arrive as numbers).
func externalKey(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
	case json.Number:
		return x.String()
	}
	return ""
}

// byExternal reads a record's fields through its external ID, or reports
// that none has it.
func (c *Conn) byExternal(ctx context.Context, plan UpdateResult) (id string, current map[string]any, err error) {
	names := make([]string, 0, len(plan.Applied)+1)
	for f := range plan.Applied {
		if rel, _, related := strings.Cut(f, "."); related {
			// A lookup set through a related external ID: what restore
			// puts back is the lookup field itself (the account's ID).
			names = append(names, lookupField(rel))
			continue
		}
		names = append(names, f)
	}
	sort.Strings(names)
	var rec map[string]any
	path := fmt.Sprintf("%s/sobjects/%s/%s/%s?fields=%s", c.base(), plan.SObject, plan.ExternalIDField,
		url.PathEscape(plan.ExternalID), url.QueryEscape(strings.Join(append([]string{"Id"}, names...), ",")))
	err = c.do(ctx, http.MethodGet, path, nil, &rec)
	var api *APIError
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	current = make(map[string]any, len(names))
	for _, f := range names {
		current[f] = rec[f]
	}
	id, _ = rec["Id"].(string)
	return id, current, nil
}

// lookupField is the ID field behind a relationship: Account__r is
// Account__c; a standard one such as Account is AccountId.
func lookupField(rel string) string {
	if base, ok := strings.CutSuffix(rel, "__r"); ok {
		return base + "__c"
	}
	return rel + "Id"
}

// fieldsOf are the Salesforce fields a write sets: those the record has. A
// field the mapping leaves out (an ERP without due dates) keeps its value
// in Salesforce; one the mapping sets to null is cleared.
func fieldsOf(op Operation, doc map[string]any) map[string]any {
	applied := map[string]any{}
	for sf, field := range op.Fields {
		if v, ok := doc[field]; ok {
			applied[sf] = v
		}
	}
	return applied
}

// plan works out the record and field values a write will set.
func (c *Conn) plan(op Operation, payload json.RawMessage) (UpdateResult, error) {
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil {
		return UpdateResult{}, fmt.Errorf("%w: payload must be a JSON object", writeguard.ErrInvalid)
	}
	switch op.Action {
	case "update":
		id, _ := doc[op.IDField].(string)
		if !idRE.MatchString(id) {
			return UpdateResult{}, fmt.Errorf("%w: %s is not a Salesforce ID: %q", writeguard.ErrInvalid, op.IDField, id)
		}
		applied := fieldsOf(op, doc)
		return UpdateResult{SObject: op.SObject, ID: id, Applied: applied}, nil
	case "upsert":
		key := externalKey(doc[op.KeyField])
		if key == "" || strings.ContainsAny(key, "/?#%") || len(key) > 255 {
			return UpdateResult{}, fmt.Errorf("%w: %s must be a plain external ID, got %v", writeguard.ErrInvalid, op.KeyField, doc[op.KeyField])
		}
		applied := fieldsOf(op, doc)
		return UpdateResult{SObject: op.SObject, Applied: applied, ExternalIDField: op.ExternalIDField, ExternalID: key}, nil
	case "restore":
		var prior UpdateResult
		if err := json.Unmarshal(payload, &prior); err != nil || !idRE.MatchString(prior.ID) || (prior.Previous == nil && !prior.Created) {
			return UpdateResult{}, fmt.Errorf("%w: restore needs the result of an update or an upsert", writeguard.ErrInvalid)
		}
		if prior.SObject != op.SObject {
			return UpdateResult{}, fmt.Errorf("%w: cannot restore a %s with a %s operation", writeguard.ErrInvalid, prior.SObject, op.SObject)
		}
		return UpdateResult{SObject: op.SObject, ID: prior.ID, Applied: prior.Previous}, nil
	}
	return UpdateResult{}, fmt.Errorf("salesforce: unknown action %q", op.Action)
}

func (c *Conn) record(ctx context.Context, sobject, id string, fields map[string]any) (map[string]any, error) {
	names := make([]string, 0, len(fields))
	for f := range fields {
		names = append(names, f)
	}
	sort.Strings(names)
	var rec map[string]any
	path := fmt.Sprintf("%s/sobjects/%s/%s?fields=%s", c.base(), sobject, id, url.QueryEscape(strings.Join(names, ",")))
	if err := c.do(ctx, http.MethodGet, path, nil, &rec); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(names))
	for _, f := range names {
		out[f] = rec[f]
	}
	return out, nil
}

// Simulate previews an update: the record's current values next to the
// ones the write would set. Salesforce has no server-side dry run for REST
// writes, so validation rules run only at commit.
func (c *Conn) Simulate(ctx context.Context, name string, payload json.RawMessage) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	plan, err := c.plan(op, payload)
	if err != nil {
		return nil, err
	}
	if op.Action == "upsert" {
		id, current, err := c.byExternal(ctx, plan)
		if err != nil {
			return nil, err
		}
		action := "update"
		if id == "" {
			action = "create"
		}
		return json.Marshal(map[string]any{"mode": "preview", "sobject": plan.SObject, "action": action, "id": id,
			plan.ExternalIDField: plan.ExternalID, "current": current, "proposed": plan.Applied})
	}
	current, err := c.record(ctx, plan.SObject, plan.ID, plan.Applied)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"mode": "preview", "sobject": plan.SObject, "id": plan.ID, "current": current, "proposed": plan.Applied})
}

// Commit applies the update, returning the values it replaced.
func (c *Conn) Commit(ctx context.Context, name, _ string, payload json.RawMessage) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	plan, err := c.plan(op, payload)
	if err != nil {
		return nil, err
	}
	if op.Action == "upsert" {
		return c.upsert(ctx, plan)
	}
	var prior UpdateResult
	if op.Action == "restore" && json.Unmarshal(payload, &prior) == nil && prior.Created {
		// Undo an upsert that created the record: delete it.
		err := c.do(ctx, http.MethodDelete, fmt.Sprintf("%s/sobjects/%s/%s", c.base(), prior.SObject, prior.ID), nil, nil)
		var api *APIError
		if errors.As(err, &api) && api.Status == http.StatusNotFound {
			err = nil // already gone
		}
		if err != nil {
			return nil, err
		}
		return json.Marshal(UpdateResult{SObject: prior.SObject, ID: prior.ID})
	}
	if len(plan.Applied) == 0 {
		// Nothing of the run's to put back (an upsert that found the
		// record made by someone else just before).
		return json.Marshal(UpdateResult{SObject: plan.SObject, ID: plan.ID})
	}
	plan.Previous, err = c.record(ctx, plan.SObject, plan.ID, plan.Applied)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("%s/sobjects/%s/%s", c.base(), plan.SObject, plan.ID)
	if err := c.do(ctx, http.MethodPatch, path, plan.Applied, nil); err != nil {
		return nil, err
	}
	return json.Marshal(plan)
}

// upsert creates or updates the record with the external ID, keeping the
// values it replaced so restore can put them back.
func (c *Conn) upsert(ctx context.Context, plan UpdateResult) (json.RawMessage, error) {
	id, previous, err := c.byExternal(ctx, plan)
	if err != nil {
		return nil, err
	}
	var resp struct {
		ID      string `json:"id"`
		Created *bool  `json:"created"`
	}
	path := fmt.Sprintf("%s/sobjects/%s/%s/%s", c.base(), plan.SObject, plan.ExternalIDField, url.PathEscape(plan.ExternalID))
	body := map[string]any{}
	for f, v := range plan.Applied {
		if rel, ext, ok := strings.Cut(f, "."); ok {
			body[rel] = map[string]any{ext: v}
			continue
		}
		body[f] = v
	}
	if err := c.do(ctx, http.MethodPatch, path, body, &resp); err != nil {
		return nil, err
	}
	plan.ID = id
	if resp.ID != "" {
		plan.ID = resp.ID
	}
	if !idRE.MatchString(plan.ID) {
		return nil, fmt.Errorf("salesforce: upsert of %s %s returned no record ID", plan.SObject, plan.ExternalID)
	}
	// Salesforce says whether this call created the record: two runs
	// upserting the same external ID at once both read nothing first, but
	// only one creates it, and only its undo may delete it. (Older APIs
	// answer an update with 204 and no body: nothing was created.)
	plan.Created = resp.Created != nil && *resp.Created
	if resp.Created == nil && resp.ID != "" && id == "" {
		plan.Created = true
	}
	if !plan.Created {
		plan.Previous = previous
		if plan.Previous == nil {
			// Created between the read and the write by someone else:
			// restore has nothing of ours to put back.
			plan.Previous = map[string]any{}
		}
	}
	return json.Marshal(plan)
}

// Confirm reads the record back and checks the applied values.
func (c *Conn) Confirm(ctx context.Context, _ string, result json.RawMessage) error {
	var r UpdateResult
	if err := json.Unmarshal(result, &r); err != nil {
		return err
	}
	if len(r.Applied) == 0 {
		return nil // a restore that deleted the record an upsert created
	}
	plain := map[string]any{}
	for f, v := range r.Applied {
		if !strings.Contains(f, ".") {
			plain[f] = v
		}
	}
	r.Applied = plain
	now, err := c.record(ctx, r.SObject, r.ID, r.Applied)
	if err != nil {
		return err
	}
	for f, want := range r.Applied {
		if fmt.Sprint(now[f]) != fmt.Sprint(want) {
			return fmt.Errorf("%s %s.%s reads back %v, want %v", r.SObject, r.ID, f, now[f], want)
		}
	}
	return nil
}

var _ writeguard.Reader = (*Conn)(nil)

// Read returns the configured fields of a record, under their business names.
func (c *Conn) Read(ctx context.Context, name, id string) (json.RawMessage, error) {
	op, err := c.operation(name)
	if err != nil {
		return nil, err
	}
	if op.Action != "get" {
		return nil, fmt.Errorf("salesforce: operation %q is a %s, not a read", name, op.Action)
	}
	if !idRE.MatchString(id) {
		return nil, writeguard.ErrNotFound // not an ID, so no such record
	}
	fields := make(map[string]any, len(op.Fields))
	for f := range op.Fields {
		fields[f] = nil
	}
	rec, err := c.record(ctx, op.SObject, id, fields)
	var api *APIError
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return nil, writeguard.ErrNotFound
	}
	if err != nil {
		if strings.Contains(err.Error(), "NOT_FOUND") {
			return nil, writeguard.ErrNotFound
		}
		return nil, err
	}
	out := map[string]any{"id": id}
	for f, as := range op.Fields {
		out[as] = rec[f]
	}
	return json.Marshal(out)
}
