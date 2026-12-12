package v1alpha1

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Connection binds a connector to one concrete system in the customer's
// environment: the output of pipeline stage 1, "Connect" (architecture §6).
// Recipes may name a connection instead of a connector.
//
// Generic connectors such as JDBC databases cannot know a customer's tables
// in advance, so a connection may declare the entities, events and
// operations discovered for that system. They are merged into the
// connector's manifest and must still use interfaces the manifest permits:
// a connection can narrow what a connector does, never widen how it does it.
type Connection struct {
	TypeMeta
	Metadata ObjectMeta     `json:"metadata"`
	Spec     ConnectionSpec `json:"spec"`
}

type ConnectionSpec struct {
	// Connector is a connector reference, e.g. "postgres@^1".
	Connector string `json:"connector"`
	// SecretRef overrides the manifest's secret reference for this system.
	SecretRef  string           `json:"secretRef,omitempty"`
	Entities   []string         `json:"entities,omitempty"`
	Events     []ConnectorEvent `json:"events,omitempty"`
	Operations []Operation      `json:"operations,omitempty"`
	// Config is connector-specific configuration, passed to the worker as-is.
	Config json.RawMessage `json:"config,omitempty"`
	// Limits are this system's own rate and concurrency limits. They set a
	// generic connector's (one whose operations come from connections, such
	// as rest or postgres); any other connector's limits can only be lowered.
	Limits *Limits `json:"limits,omitempty"`
	// Form is how the console asks for this connection's settings when a
	// person connects a system like it: the settings to fill in and the
	// parts of the secret. It changes nothing at run time.
	Form *ConnectionForm `json:"form,omitempty"`
}

// ConnectionForm describes the console's form for a connection used as a
// template.
type ConnectionForm struct {
	// Title is the system's name as people know it, e.g. "SAP Business One".
	Title string `json:"title,omitempty"`
	// Group sorts the system in the console's gallery: erp, crm, hr, data
	// (databases and file exchange), legacy, store or other.
	Group string `json:"group,omitempty"`
	// Fields are settings in spec.config, by dotted path. A field whose
	// value is an address carries the settings derived from it along: each
	// other setting that starts with the old address is moved to the new.
	Fields []FormField `json:"fields,omitempty"`
	// Secret is the secret's parts, each by key, kept as a JSON object;
	// none means the secret is one value.
	Secret []FormField `json:"secret,omitempty"`
	// SecretJoin, when set, joins the secret's parts in order into one
	// value instead (":" for "user:password").
	SecretJoin string `json:"secretJoin,omitempty"`
	// SecretLabel names a one-value secret, e.g. "Access token".
	SecretLabel string `json:"secretLabel,omitempty"`
	// Help is a page on preparing the system, e.g. creating its user.
	Help string `json:"help,omitempty"`
	// Grants says what Turgon will do with the access, in a few words each.
	Grants []string `json:"grants,omitempty"`
}

// FormField is one setting or secret part in a ConnectionForm.
type FormField struct {
	// Path is the setting's dotted path in spec.config (fields), or the
	// secret part's key (secret).
	Path  string `json:"path"`
	Label string `json:"label"`
	Hint  string `json:"hint,omitempty"`
	// Hidden masks what is typed (a password).
	Hidden bool `json:"hidden,omitempty"`
}

var formPathRE = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$-]*(\.[A-Za-z_$][A-Za-z0-9_$-]*)*$`)

// FormGroups are the gallery's groups.
var FormGroups = []string{"erp", "crm", "hr", "data", "legacy", "store", "other"}

func (f *ConnectionForm) validate(config json.RawMessage, es *FieldErrors) {
	if f.Group != "" && !oneOf(f.Group, FormGroups...) {
		es.add("spec.form.group", "must be one of %s, got %q", strings.Join(FormGroups, ", "), f.Group)
	}
	var cfg map[string]any
	_ = json.Unmarshal(config, &cfg)
	seen := map[string]bool{}
	for i, fl := range f.Fields {
		path := fmt.Sprintf("spec.form.fields[%d]", i)
		if !formPathRE.MatchString(fl.Path) {
			es.add(path+".path", "must be a dotted path into spec.config, got %q", fl.Path)
			continue
		}
		if seen[fl.Path] {
			es.add(path+".path", "%q is asked twice", fl.Path)
		}
		seen[fl.Path] = true
		if _, ok := ConfigString(cfg, fl.Path); !ok {
			es.add(path+".path", "spec.config has no text setting %q", fl.Path)
		}
		if strings.TrimSpace(fl.Label) == "" {
			es.add(path+".label", "is required")
		}
	}
	keys := map[string]bool{}
	for i, fl := range f.Secret {
		path := fmt.Sprintf("spec.form.secret[%d]", i)
		if fl.Path == "" || keys[fl.Path] {
			es.add(path+".path", "must be a key, once")
		}
		keys[fl.Path] = true
		if strings.TrimSpace(fl.Label) == "" {
			es.add(path+".label", "is required")
		}
	}
	if f.SecretJoin != "" && len(f.Secret) < 2 {
		es.add("spec.form.secretJoin", "joins two or more secret parts")
	}
	if len(f.Secret) > 0 && f.SecretLabel != "" {
		es.add("spec.form.secretLabel", "is for a one-value secret; this one has parts")
	}
}

// ConfigString is the text setting at a dotted path of a connection's
// config.
func ConfigString(cfg map[string]any, path string) (string, bool) {
	var cur any = cfg
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		if cur, ok = m[part]; !ok {
			return "", false
		}
	}
	s, ok := cur.(string)
	return s, ok
}

func (c *Connection) GetTypeMeta() TypeMeta { return c.TypeMeta }
func (c *Connection) GetMeta() ObjectMeta   { return c.Metadata }

func (c *Connection) Validate() FieldErrors {
	var es FieldErrors
	validateTypeMeta(c.TypeMeta, KindConnection, &es)
	validateMeta(c.Metadata, false, &es)
	if name, _ := ParseRef(c.Spec.Connector); !nameRE.MatchString(name) {
		es.add("spec.connector", "must reference a connector by name, got %q", c.Spec.Connector)
	}
	if c.Spec.SecretRef != "" && !secretRefRE.MatchString(c.Spec.SecretRef) {
		es.add("spec.secretRef", "must be a secret-store reference such as openbao://path, got %q", c.Spec.SecretRef)
	}
	if len(c.Spec.Config) > 0 {
		var obj map[string]any
		if err := json.Unmarshal(c.Spec.Config, &obj); err != nil {
			es.add("spec.config", "must be an object")
		}
	}
	if c.Spec.Form != nil {
		c.Spec.Form.validate(c.Spec.Config, &es)
	}
	if l := c.Spec.Limits; l != nil {
		if l.MaxConcurrentCalls <= 0 {
			es.add("spec.limits.maxConcurrentCalls", "must be positive")
		}
		if l.RequestsPerSecond <= 0 {
			es.add("spec.limits.requestsPerSecond", "must be positive")
		}
	}
	return es
}

// Effective returns the manifest as this connection sees it: the connector's
// own declarations plus the connection's, with the connection's secret
// reference. The result must be validated; Validate on it reports any
// connection operation that uses an interface the connector does not permit.
func (c *Connection) Effective(m *ConnectorManifest) *ConnectorManifest {
	e := *m
	e.Spec.Entities = append(append([]string{}, m.Spec.Entities...), c.Spec.Entities...)
	e.Spec.Events = append(append([]ConnectorEvent{}, m.Spec.Events...), c.Spec.Events...)
	e.Spec.Operations = append(append([]Operation{}, m.Spec.Operations...), c.Spec.Operations...)
	if c.Spec.SecretRef != "" {
		e.Spec.Auth.SecretRef = c.Spec.SecretRef
	}
	if c.Spec.Limits != nil {
		e.Spec.Limits = *c.Spec.Limits
	}
	return &e
}

// ValidateEffective validates the merged manifest and prefixes paths so
// errors point at the connection.
func (c *Connection) ValidateEffective(m *ConnectorManifest) FieldErrors {
	var es FieldErrors
	for _, e := range c.Effective(m).Validate() {
		es = append(es, FieldError{Path: fmt.Sprintf("connection %s: %s", c.Metadata.Name, e.Path), Message: e.Message})
	}
	// A connector that declares its own operations knows its system's
	// limits; a connection may only tighten them.
	if l := c.Spec.Limits; l != nil && len(m.Spec.Operations) > 0 &&
		(l.RequestsPerSecond > m.Spec.Limits.RequestsPerSecond || l.MaxConcurrentCalls > m.Spec.Limits.MaxConcurrentCalls) {
		es = append(es, FieldError{Path: fmt.Sprintf("connection %s: spec.limits", c.Metadata.Name),
			Message: fmt.Sprintf("can only lower %s's limits (%g requests/s, %d concurrent calls)", m.Metadata.Name, m.Spec.Limits.RequestsPerSecond, m.Spec.Limits.MaxConcurrentCalls)})
	}
	return es
}
