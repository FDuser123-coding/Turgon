// Package compiler turns a verified recipe or stack blueprint into a runtime
// spec: declarative configuration that generic workers interpret
// (architecture §7.5, AD-04). The output is reproducible: the same inputs
// always produce the same bytes and digest, so specs can be stored in Git,
// diffed, signed and rolled back.
package compiler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/catalog"
	"github.com/fduser123-coding/turgon/pkg/plugin"
	"github.com/fduser123-coding/turgon/pkg/verifier"
)

// ErrNotDeployable is returned when verification blocks compilation.
var ErrNotDeployable = errors.New("not deployable")

// KindRuntimeSpec is the kind of compiler output.
const KindRuntimeSpec = "RuntimeSpec"

// RuntimeSpec is what the delivery agent applies and workers execute.
type RuntimeSpec struct {
	APIVersion string      `json:"apiVersion"`
	Kind       string      `json:"kind"`
	Metadata   RuntimeMeta `json:"metadata"`
	Spec       RuntimeBody `json:"spec"`
}

type RuntimeMeta struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Level  string `json:"level"`
	// Digest is the SHA-256 of the canonical JSON encoding of Spec.
	Digest string `json:"digest"`
	// Signatures are made over the name, level and digest (pkg/signing);
	// workers with trusted keys run only specs one of them signed.
	Signatures []Signature `json:"signatures,omitempty"`
}

// Signature is one signer's signature of a spec.
type Signature struct {
	KeyID     string `json:"keyId"`
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

type RuntimeBody struct {
	Connectors []ConnectorConfig  `json:"connectors"`
	Topics     []Topic            `json:"topics,omitempty"`
	Workflows  []Workflow         `json:"workflows,omitempty"`
	Plugins    []PluginDeployment `json:"plugins,omitempty"`
	Tools      []Tool             `json:"tools,omitempty"`
	Policies   []PolicyRef        `json:"policies,omitempty"`
	Monitors   []Monitor          `json:"monitors,omitempty"`
}

// ConnectorConfig configures one connector worker. Secrets are references.
type ConnectorConfig struct {
	Endpoint   string          `json:"endpoint"`
	Name       string          `json:"name"`
	Version    string          `json:"version"`
	Runtime    string          `json:"runtime"`
	SecretRef  string          `json:"secretRef"`
	Interfaces []string        `json:"interfaces,omitempty"`
	Prohibited []string        `json:"prohibited,omitempty"`
	Limits     v1alpha1.Limits `json:"limits"`
	Metered    bool            `json:"metered,omitempty"`
	// Connection names the Connection this endpoint was bound through.
	Connection string `json:"connection,omitempty"`
	// Config is the connection's connector-specific configuration.
	Config json.RawMessage `json:"config,omitempty"`
}

// Topic is an event-backbone topic (rendered as a Strimzi KafkaTopic).
type Topic struct {
	Name       string `json:"name"`
	Partitions int    `json:"partitions"`
	Entity     string `json:"entity,omitempty"`
}

type Workflow struct {
	Name    string         `json:"name"`
	Trigger WorkflowSource `json:"trigger"`
	Steps   []WorkflowStep `json:"steps"`
	SLO     *v1alpha1.SLO  `json:"slo,omitempty"`
	// Policies names the packs that decide this workflow's writes.
	Policies []string `json:"policies,omitempty"`
}

type WorkflowSource struct {
	Endpoint string `json:"endpoint"`
	// System names the system the events come from in cross-references:
	// the endpoint's Connection, when it is bound to one, so a record
	// resolves the same in a blueprint (endpoint = slot) and on its own
	// (endpoint = connection). Empty means the endpoint (see SystemOf).
	System    string `json:"system,omitempty"`
	Connector string `json:"connector"`
	Event     string `json:"event"`
	Interface string `json:"interface"`
	Topic     string `json:"topic"`
}

type WorkflowStep struct {
	Name    string         `json:"name"`
	Map     *MapConfig     `json:"map,omitempty"`
	Resolve *ResolveConfig `json:"resolve,omitempty"`
	Write   *WriteConfig   `json:"write,omitempty"`
}

type MapConfig struct {
	Mapping string `json:"mapping"`
	From    string `json:"from"`
	To      string `json:"to"`
	// Fields maps target field to JSONata expression.
	Fields map[string]string `json:"fields"`
}

type ResolveConfig struct {
	Entity         string                `json:"entity"`
	Strategy       string                `json:"strategy"`
	AutoMatchAbove float64               `json:"autoMatchAbove"`
	Match          []v1alpha1.MatchField `json:"match,omitempty"`
	// Ref and Into are the document fields read and set (see
	// v1alpha1.ResolveStep); empty means <entity>Ref and <entity>Id.
	Ref  string `json:"ref,omitempty"`
	Into string `json:"into,omitempty"`
	// IfUnknown is skip to end the run when the reference has no
	// cross-reference (see v1alpha1.ResolveStep).
	IfUnknown string `json:"ifUnknown,omitempty"`
}

// Fields returns the document fields the step reads the reference from
// and writes the master ID to.
func (r ResolveConfig) Fields() (ref, into string) {
	field := lowerFirst(strings.TrimPrefix(r.Entity, "model."))
	ref, into = r.Ref, r.Into
	if ref == "" {
		ref = field + "Ref"
	}
	if into == "" {
		into = field + "Id"
	}
	return ref, into
}

type WriteConfig struct {
	Endpoint string `json:"endpoint"`
	// System names the target in cross-references, as WorkflowSource.System.
	System         string `json:"system,omitempty"`
	Connector      string `json:"connector"`
	Operation      string `json:"operation"`
	Interface      string `json:"interface"`
	Risk           string `json:"risk"`
	Entity         string `json:"entity,omitempty"`
	IdempotencyKey string `json:"idempotencyKey"`
	// Simulation is the dry-run mode to use first, or empty for none.
	Simulation   string `json:"simulation,omitempty"`
	Approval     string `json:"approval"`
	Compensation string `json:"compensation"`
	Metered      bool   `json:"metered,omitempty"`
	Output       string `json:"output,omitempty"`
	// Event is the model lifecycle event the write causes, and Plugins the
	// logic plugins subscribed to it, which run after the write commits.
	Event   string   `json:"event,omitempty"`
	Plugins []string `json:"plugins,omitempty"`
	// Amount is the document field with the monetary amount policy reads
	// (see v1alpha1.WriteStep); empty means netValue, amount or totalAmount.
	Amount string `json:"amount,omitempty"`
	// CheckAmount compares it with the dry run's (see v1alpha1.WriteStep).
	CheckAmount *v1alpha1.AmountCheck `json:"checkAmount,omitempty"`
	// Link records the written record as a cross-reference (see
	// v1alpha1.WriteStep).
	Link *v1alpha1.WriteLink `json:"link,omitempty"`
}

// PluginDeployment is a plugin with the capabilities granted to it.
type PluginDeployment struct {
	Name       string                     `json:"name"`
	Version    string                     `json:"version"`
	Publisher  string                     `json:"publisher"`
	Type       string                     `json:"type"`
	Runtime    string                     `json:"runtime"`
	World      string                     `json:"world,omitempty"`
	Slot       string                     `json:"slot,omitempty"`
	Subscribes []string                   `json:"subscribes,omitempty"`
	Grants     v1alpha1.PluginPermissions `json:"grants"`
	Limits     *v1alpha1.PluginLimits     `json:"limits,omitempty"`
	UIPanel    string                     `json:"uiPanel,omitempty"`
	// Module is a logic plugin's Wasm module, embedded so the spec's digest
	// and signature cover the plugin's code.
	Module       []byte `json:"module,omitempty"`
	ModuleSHA256 string `json:"moduleSha256,omitempty"`
	// Reads and Proposals name the operations that serve the plugin's get
	// and propose-change calls, by entity.
	Reads     map[string]EntityOperation `json:"reads,omitempty"`
	Proposals map[string]EntityOperation `json:"proposals,omitempty"`
	// Secrets maps the plugin's secret handles to secret references.
	Secrets map[string]string `json:"secrets,omitempty"`
}

// EntityOperation is an operation serving one entity for plugins. IDField
// is the payload field a proposal's entity ID goes in.
type EntityOperation struct {
	Endpoint  string `json:"endpoint"`
	Operation string `json:"operation"`
	Risk      string `json:"risk"`
	IDField   string `json:"idField,omitempty"`
}

// Tool is an MCP tool descriptor for the agent gateway, named in business
// terms rather than system terms (architecture §7.7).
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Risk        string `json:"risk"`
	Endpoint    string `json:"endpoint"`
	Operation   string `json:"operation"`
	Entity      string `json:"entity,omitempty"`
	// Fields are the business fields a write tool's record carries, known
	// from the mapping that feeds the write; empty when not known.
	Fields []string `json:"fields,omitempty"`
	// Simulate asks the target for a preview before a write is approved.
	Simulate bool `json:"simulate,omitempty"`
	// Amount and CheckAmount are those of the recipe write the tool comes
	// from (see v1alpha1.WriteStep): an agent's request is weighed and
	// checked as the recipe's would be.
	Amount      string                `json:"amount,omitempty"`
	CheckAmount *v1alpha1.AmountCheck `json:"checkAmount,omitempty"`
}

// PolicyRef is a policy pack compiled into the spec, with its Rego source,
// so the spec's digest covers exactly the policies workers evaluate.
type PolicyRef struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Rego    string `json:"rego"`
}

// Monitor is an objective a workflow is watched against; the chart turns
// monitors into Prometheus alerts.
type Monitor struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Workflow string `json:"workflow"`
	Target   string `json:"target"`
	// TargetSeconds is a latency target in seconds, for alert rules.
	TargetSeconds float64 `json:"targetSeconds,omitempty"`
}

// Compile verifies obj and, if deployable, compiles it. The report is always
// returned so callers can explain a refusal.
func Compile(cat *catalog.Catalog, obj v1alpha1.Object, opts verifier.Options) (*RuntimeSpec, *verifier.Report, error) {
	v := verifier.New(cat, opts)
	switch o := obj.(type) {
	case *v1alpha1.Recipe:
		rep := v.Recipe(o)
		if !rep.Deployable {
			return nil, rep, notDeployable(rep)
		}
		b := newBuilder(cat)
		b.recipe(o, rep)
		spec := b.finish(o.Metadata.Name, "Recipe/"+ref(o.Metadata), rep.Level)
		return spec, rep, b.err
	case *v1alpha1.StackBlueprint:
		rep := v.Blueprint(o)
		if !rep.Deployable {
			return nil, rep, notDeployable(rep)
		}
		b := newBuilder(cat)
		b.blueprint(rep)
		spec := b.finish(o.Metadata.Name, "StackBlueprint/"+ref(o.Metadata), rep.Level)
		return spec, rep, b.err
	default:
		return nil, nil, fmt.Errorf("cannot compile a %s; compile a Recipe or StackBlueprint", obj.GetTypeMeta().Kind)
	}
}

func notDeployable(rep *verifier.Report) error {
	errs := rep.Errors()
	if len(errs) == 0 {
		return fmt.Errorf("%s: %w: %d field(s) awaiting review", rep.Subject, ErrNotDeployable, countReviews(rep))
	}
	return fmt.Errorf("%s: %w: %d error(s), first: %s", rep.Subject, ErrNotDeployable, len(errs), errs[0].Message)
}

func countReviews(rep *verifier.Report) int {
	n := len(rep.ReviewQueue)
	for _, c := range rep.Children {
		n += countReviews(c)
	}
	return n
}

func ref(m v1alpha1.ObjectMeta) string {
	if m.Version == "" {
		return m.Name
	}
	return m.Name + "@" + m.Version
}

type builder struct {
	body       RuntimeBody
	connectors map[string]*ConnectorConfig // by endpoint
	topics     map[string]Topic
	tools      map[string]Tool
	policies   map[string]PolicyRef
	// alias maps a connector name to the slot it fills, so recipes that
	// name a tool directly share the slot's connector deployment.
	alias map[string]string
	cat   *catalog.Catalog
	// entityOps lists the operations each endpoint offers per entity, for
	// plugins.
	entityOps map[string][]entityOp
	// ages are the triggers' ages, by endpoint and event, set on the
	// connections' event configs when the spec is finished.
	ages map[string]map[string]time.Duration
	err  error
}

type entityOp struct {
	endpoint string
	op       v1alpha1.Operation
}

func newBuilder(cat *catalog.Catalog) *builder {
	return &builder{
		cat:        cat,
		entityOps:  map[string][]entityOp{},
		connectors: map[string]*ConnectorConfig{},
		topics:     map[string]Topic{},
		tools:      map[string]Tool{},
		policies:   map[string]PolicyRef{},
		alias:      map[string]string{},
		ages:       map[string]map[string]time.Duration{},
	}
}

func (b *builder) endpoint(name string) string {
	if slot, ok := b.alias[name]; ok {
		return slot
	}
	return name
}

func (b *builder) connector(endpoint string, m *v1alpha1.ConnectorManifest, iface string) {
	endpoint = b.endpoint(endpoint)
	c, ok := b.connectors[endpoint]
	if !ok {
		c = &ConnectorConfig{
			Endpoint:  endpoint,
			Name:      m.Metadata.Name,
			Version:   m.Metadata.Version,
			Runtime:   m.Spec.Runtime,
			SecretRef: m.Spec.Auth.SecretRef,
			Limits:    m.Spec.Limits,
			Metered:   m.Spec.Metering.SAPDigitalAccess,
		}
		for _, p := range m.Spec.Interfaces.Prohibited {
			c.Prohibited = append(c.Prohibited, p.Kind)
		}
		sort.Strings(c.Prohibited)
		b.connectors[endpoint] = c
	}
	if iface != "" && !contains(c.Interfaces, iface) {
		c.Interfaces = append(c.Interfaces, iface)
		sort.Strings(c.Interfaces)
	}
}

func (b *builder) recipe(r *v1alpha1.Recipe, rep *verifier.Report) {
	conns := rep.Resolution.Connectors
	src := conns[r.Spec.Trigger.Source]
	ev, _ := src.Event(r.Spec.Trigger.Event)
	topic := topicName(b.endpoint(r.Spec.Trigger.Source), ev.Name)
	b.connector(r.Spec.Trigger.Source, src, ev.Interface)
	b.topics[topic] = Topic{Name: topic, Partitions: 3, Entity: ev.Entity}

	wf := Workflow{
		Name: r.Metadata.Name,
		Trigger: WorkflowSource{
			Endpoint: b.endpoint(r.Spec.Trigger.Source), Connector: src.Metadata.Name,
			Event: ev.Name, Interface: ev.Interface, Topic: topic,
		},
		SLO: r.Spec.SLO,
	}
	// doc tracks the fields of the document as the steps build it, so a
	// write tool can tell agents which fields its record takes. It is nil
	// until a mapping fixes the document's shape.
	var doc map[string]bool
	for i, s := range r.Spec.Steps {
		step := WorkflowStep{Name: fmt.Sprintf("%02d-%s", i+1, s.Kind())}
		switch {
		case s.Map != nil:
			m := rep.Resolution.Mappings[s.Map.Mapping]
			fields := map[string]string{}
			doc = map[string]bool{}
			for _, f := range m.Spec.Fields {
				fields[f.Target] = f.Expression
				doc[f.Target] = true
			}
			step.Map = &MapConfig{Mapping: ref(m.Metadata), From: s.Map.From, To: s.Map.To, Fields: fields}
		case s.Resolve != nil:
			step.Resolve = &ResolveConfig{Entity: s.Resolve.Entity, Strategy: s.Resolve.Strategy, AutoMatchAbove: s.Resolve.AutoMatchAbove, Match: s.Resolve.Match,
				Ref: s.Resolve.Ref, Into: s.Resolve.Into, IfUnknown: s.Resolve.IfUnknown}
			if doc != nil {
				// The resolve activity adds the master ID.
				_, into := step.Resolve.Fields()
				doc[into] = true
			}
		case s.Write != nil:
			w := s.Write
			m := conns[w.Target]
			op, _ := m.Operation(w.Operation)
			iface, _ := m.Permitted(v1alpha1.DirectionWrite, op.Interface)
			comp := w.Compensation
			if comp == "" {
				comp = op.Compensation
			}
			if cop, ok := m.Operation(comp); ok {
				b.connector(w.Target, m, cop.Interface)
			}
			approval := w.Approval
			if approval == "" {
				approval = v1alpha1.ApprovalPolicy
			}
			wc := &WriteConfig{
				Endpoint: b.endpoint(w.Target), Connector: m.Metadata.Name, Operation: op.Name,
				Interface: op.Interface, Risk: op.Risk, Entity: op.Entity, IdempotencyKey: w.IdempotencyKey,
				Approval: approval, Compensation: comp, Metered: m.Spec.Metering.SAPDigitalAccess, Output: w.Output,
				Amount: w.Amount, CheckAmount: w.CheckAmount, Link: w.Link,
			}
			if w.Simulate {
				wc.Simulation = iface.Simulation
			}
			step.Write = wc
			b.connector(w.Target, m, op.Interface)
			b.writeTool(b.endpoint(w.Target), op, fmt.Sprintf("%s via %s", humanize(op.Name), w.Target), doc, w)
			if doc != nil && w.Output != "" {
				doc[w.Output] = true
			}
		}
		wf.Steps = append(wf.Steps, step)
	}
	for ep, m := range conns {
		b.offers(ep, m)
	}
	for _, p := range rep.Resolution.Extensions {
		b.extension(p)
	}
	// Every read operation of an endpoint the recipe uses becomes a
	// read-only agent tool, named in business terms (architecture §7.7).
	for ep, m := range conns {
		for _, op := range m.Spec.Operations {
			if op.Direction != v1alpha1.DirectionRead {
				continue
			}
			b.connector(ep, m, op.Interface)
			desc := fmt.Sprintf("%s from %s by its identifier (read-only)", humanize(op.Name), b.endpoint(ep))
			b.tool(b.endpoint(ep), op.Name, op.Entity, op.Risk, desc)
		}
	}
	for ep, conn := range rep.Resolution.Connections {
		if c := b.connectors[b.endpoint(ep)]; c != nil {
			c.Connection, c.Config = conn.Metadata.Name, conn.Spec.Config
		}
	}
	if a := r.Spec.Trigger.Age; a != "" {
		age, err := v1alpha1.ParseAge(a)
		ep := b.endpoint(r.Spec.Trigger.Source)
		switch prev, set := b.ages[ep][ev.Name]; {
		case err != nil:
			b.fail(fmt.Errorf("recipe %s: %w", r.Metadata.Name, err))
		case set && prev != age:
			b.fail(fmt.Errorf("recipe %s: %s %s is started at two ages (%s and %s)", r.Metadata.Name, ep, ev.Name, prev, age))
		default:
			if b.ages[ep] == nil {
				b.ages[ep] = map[string]time.Duration{}
			}
			b.ages[ep][ev.Name] = age
		}
	}
	for _, p := range rep.Resolution.Policies {
		wf.Policies = append(wf.Policies, p.Metadata.Name)
	}
	sort.Strings(wf.Policies)
	b.body.Workflows = append(b.body.Workflows, wf)
	if r.Spec.SLO != nil && r.Spec.SLO.P95Latency != "" {
		m := Monitor{Name: r.Metadata.Name + "-p95", Kind: "latency-p95", Workflow: wf.Name, Target: r.Spec.SLO.P95Latency}
		if d, err := time.ParseDuration(r.Spec.SLO.P95Latency); err == nil {
			m.TargetSeconds = d.Seconds()
		}
		b.body.Monitors = append(b.body.Monitors, m)
	}
	for _, p := range rep.Resolution.Policies {
		b.policies[p.Metadata.Name] = PolicyRef{Name: p.Metadata.Name, Version: p.Metadata.Version, Rego: p.Spec.Rego}
	}
}

func (b *builder) blueprint(rep *verifier.Report) {
	slots := make([]string, 0, len(rep.Resolution.Slots))
	for s := range rep.Resolution.Slots {
		slots = append(slots, s)
	}
	sort.Strings(slots)
	for _, slot := range slots {
		m := rep.Resolution.Connectors[slot]
		b.alias[m.Metadata.Name] = slot
		// Every slot's connector is deployed, even if no recipe uses it yet:
		// agents and extensions reach it through the slot.
		b.connector(slot, m, "")
		b.offers(slot, m)
		if conn := rep.Resolution.Connections[slot]; conn != nil {
			c := b.connectors[b.endpoint(slot)]
			c.Connection, c.Config = conn.Metadata.Name, conn.Spec.Config
		}
	}
	for _, slot := range slots {
		p := rep.Resolution.Slots[slot]
		b.body.Plugins = append(b.body.Plugins, b.deployment(p, slot))
		// Agent tools are generated from slot contracts, so they keep their
		// names and meaning when the tool behind a slot is swapped.
		for _, a := range rep.Resolution.Contracts[slot].Spec.Actions {
			b.tool(slot, a.Name, a.Entity, a.Risk, fmt.Sprintf("%s in the %s system", humanize(a.Name), strings.ToUpper(slot)))
		}
	}
	for _, p := range rep.Resolution.Extensions {
		b.extension(p)
	}
	for _, child := range rep.Children {
		if r := child.Resolution.Recipe; r != nil {
			b.recipe(r, child)
		}
	}
	for _, p := range rep.Resolution.Policies {
		b.policies[p.Metadata.Name] = PolicyRef{Name: p.Metadata.Name, Version: p.Metadata.Version, Rego: p.Spec.Rego}
	}
}

// offers records the operations an endpoint offers per entity.
func (b *builder) offers(endpoint string, m *v1alpha1.ConnectorManifest) {
	endpoint = b.endpoint(endpoint)
	for _, op := range m.Spec.Operations {
		if op.Entity == "" {
			continue
		}
		dup := false
		for _, o := range b.entityOps[op.Entity] {
			dup = dup || (o.endpoint == endpoint && o.op.Name == op.Name)
		}
		if !dup {
			b.entityOps[op.Entity] = append(b.entityOps[op.Entity], entityOp{endpoint, op})
		}
	}
}

// extension deploys an extension plugin once, however many recipes of a
// stack install it.
func (b *builder) extension(p *v1alpha1.Plugin) {
	for _, d := range b.body.Plugins {
		if d.Name == p.Metadata.Name && d.Slot == "" {
			return
		}
	}
	b.body.Plugins = append(b.body.Plugins, b.deployment(p, ""))
}

func (b *builder) deployment(p *v1alpha1.Plugin, slot string) PluginDeployment {
	d := deployment(p, slot)
	if p.Spec.Type == v1alpha1.PluginLogic && p.Spec.Runtime == v1alpha1.PluginRuntimeWasm {
		mod, err := b.cat.PluginModule(p)
		if err != nil && b.err == nil {
			b.err = err
		}
		sum := sha256.Sum256(mod)
		d.Module, d.ModuleSHA256 = mod, hex.EncodeToString(sum[:])
		for _, h := range p.Spec.Permissions.Secrets {
			if d.Secrets == nil {
				d.Secrets = map[string]string{}
			}
			d.Secrets[h] = plugin.SecretRef(p.Metadata.Name, h)
		}
	}
	return d
}

func deployment(p *v1alpha1.Plugin, slot string) PluginDeployment {
	d := PluginDeployment{
		Name: p.Metadata.Name, Version: p.Metadata.Version, Publisher: p.Metadata.Publisher,
		Type: p.Spec.Type, Runtime: p.Spec.Runtime, World: p.Spec.World, Slot: slot,
		Subscribes: p.Spec.Subscribes, Grants: p.Spec.Permissions, Limits: p.Spec.Limits,
	}
	if p.Spec.UI != nil {
		d.UIPanel = p.Spec.UI.Panel
	}
	return d
}

// tool registers an agent tool. Names are assigned in finish.
func (b *builder) tool(endpoint, op, entity, risk, desc string) {
	b.tools[endpoint+"/"+op] = Tool{Description: desc, Risk: risk, Endpoint: endpoint, Operation: op, Entity: entity}
}

// writeTool registers a write tool with the record fields a recipe passes
// it. When several recipes write through the same operation, the tool
// takes the union of their fields.
func (b *builder) writeTool(endpoint string, op v1alpha1.Operation, desc string, doc map[string]bool, w *v1alpha1.WriteStep) {
	key := endpoint + "/" + op.Name
	prev, seen := b.tools[key]
	b.tool(endpoint, op.Name, op.Entity, op.Risk, desc)
	t := b.tools[key]
	fields := map[string]bool{}
	for f := range doc {
		fields[f] = true
	}
	simulate, amount, check := w.Simulate, w.Amount, w.CheckAmount
	if seen {
		for _, f := range prev.Fields {
			fields[f] = true
		}
		// Several recipes writing through the same tool: an agent's
		// request is held to the strictest of them.
		simulate = simulate || prev.Simulate
		if prev.Amount != "" {
			amount = prev.Amount
		}
		if prev.CheckAmount != nil {
			check = prev.CheckAmount
		}
	}
	for f := range fields {
		t.Fields = append(t.Fields, f)
	}
	sort.Strings(t.Fields)
	t.Simulate, t.Amount, t.CheckAmount = simulate, amount, check
	b.tools[key] = t
}

func lowerFirst(s string) string {
	for i, r := range s {
		return string(unicode.ToLower(r)) + s[i+len(string(r)):]
	}
	return s
}

// setAges sets each trigger's age on its connection's event config
// (events.<event>.age), replacing the connection's own.
func (b *builder) setAges() {
	for ep, events := range b.ages {
		c := b.connectors[ep]
		if c == nil {
			continue
		}
		cfg := map[string]any{}
		if len(c.Config) > 0 {
			// UseNumber: the connection's other numbers must come out as
			// written, not rounded through float64.
			dec := json.NewDecoder(bytes.NewReader(c.Config))
			dec.UseNumber()
			if err := dec.Decode(&cfg); err != nil {
				b.fail(fmt.Errorf("endpoint %s: config: %w", ep, err))
				continue
			}
		}
		if cfg == nil { // config: null
			cfg = map[string]any{}
		}
		evs, _ := cfg["events"].(map[string]any)
		if evs == nil {
			evs = map[string]any{}
			cfg["events"] = evs
		}
		for name, age := range events {
			e, _ := evs[name].(map[string]any)
			if e == nil {
				e = map[string]any{}
				evs[name] = e
			}
			e["age"] = age.String()
		}
		out, err := json.Marshal(cfg)
		if err != nil {
			b.fail(err)
			continue
		}
		c.Config = out
	}
}

func (b *builder) finish(name, source, level string) *RuntimeSpec {
	b.setAges()
	b.wirePlugins()
	b.systems()
	for _, c := range b.connectors {
		b.body.Connectors = append(b.body.Connectors, *c)
	}
	sort.Slice(b.body.Connectors, func(i, j int) bool { return b.body.Connectors[i].Endpoint < b.body.Connectors[j].Endpoint })
	for _, t := range b.topics {
		b.body.Topics = append(b.body.Topics, t)
	}
	sort.Slice(b.body.Topics, func(i, j int) bool { return b.body.Topics[i].Name < b.body.Topics[j].Name })
	// Tools are named after the operation; when two endpoints offer the same
	// operation, every such tool is prefixed with its endpoint.
	byOp := map[string]int{}
	for _, t := range b.tools {
		byOp[t.Operation]++
	}
	for _, t := range b.tools {
		t.Name = strings.ReplaceAll(t.Operation, "-", "_")
		if byOp[t.Operation] > 1 {
			t.Name = strings.ReplaceAll(t.Endpoint, "-", "_") + "_" + t.Name
		}
		b.body.Tools = append(b.body.Tools, t)
	}
	sort.Slice(b.body.Tools, func(i, j int) bool { return b.body.Tools[i].Name < b.body.Tools[j].Name })
	for _, p := range b.policies {
		b.body.Policies = append(b.body.Policies, p)
	}
	sort.Slice(b.body.Policies, func(i, j int) bool { return b.body.Policies[i].Name < b.body.Policies[j].Name })
	sort.Slice(b.body.Workflows, func(i, j int) bool { return b.body.Workflows[i].Name < b.body.Workflows[j].Name })
	sort.Slice(b.body.Monitors, func(i, j int) bool { return b.body.Monitors[i].Name < b.body.Monitors[j].Name })

	return &RuntimeSpec{
		APIVersion: v1alpha1.APIVersion,
		Kind:       KindRuntimeSpec,
		Metadata:   RuntimeMeta{Name: name, Source: source, Level: level, Digest: Digest(b.body)},
		Spec:       b.body,
	}
}

// systems names each trigger's and write's system after the Connection
// its endpoint is bound to. Connections are known only once every recipe
// is built, so this runs last.
func (b *builder) systems() {
	system := func(endpoint string) string {
		if c := b.connectors[endpoint]; c != nil && c.Connection != endpoint {
			return c.Connection
		}
		return ""
	}
	for i := range b.body.Workflows {
		wf := &b.body.Workflows[i]
		wf.Trigger.System = system(wf.Trigger.Endpoint)
		for _, st := range wf.Steps {
			if st.Write != nil {
				st.Write.System = system(st.Write.Endpoint)
			}
		}
	}
}

// SystemOf names a system in cross-references: its Connection, or the
// endpoint when it has none (and in specs compiled before systems were).
func SystemOf(system, endpoint string) string {
	if system != "" {
		return system
	}
	return endpoint
}

// Digest returns "sha256:<hex>" over the canonical JSON of a runtime body.
// encoding/json emits struct fields in declaration order and map keys
// sorted, and the builder sorts every slice, so the encoding is canonical.
func Digest(body RuntimeBody) string {
	data, err := json.Marshal(body)
	if err != nil {
		panic(fmt.Sprintf("compiler: runtime body is not serializable: %v", err))
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func topicName(connector, event string) string {
	return "turgon." + connector + "." + strings.ToLower(strings.ReplaceAll(event, ".", "-"))
}

func humanize(op string) string {
	s := strings.ReplaceAll(op, "-", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ParseSpec reads a runtime spec strictly: a field the spec's schema does
// not have is an error, so no content can ride along under the digest and
// signatures that this worker ignores but another version would act on.
// It checks the kind and that the digest matches the body.
func ParseSpec(data []byte) (*RuntimeSpec, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var s RuntimeSpec
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("not a valid runtime spec: %w", err)
	}
	if dec.More() {
		return nil, errors.New("not a valid runtime spec: data after the spec")
	}
	if s.Kind != KindRuntimeSpec {
		return nil, fmt.Errorf("a %q, not a RuntimeSpec; run turgon compile first", s.Kind)
	}
	if got := Digest(s.Spec); got != s.Metadata.Digest {
		return nil, fmt.Errorf("digest mismatch (spec says %s, body hashes to %s); refusing a modified spec", s.Metadata.Digest, got)
	}
	return &s, nil
}

// ConnectionConfig configures a connection's connector outside any recipe,
// for tools that use the connection directly (loading cross-references
// with `turgon xref load`).
func ConnectionConfig(cat *catalog.Catalog, name string) (ConnectorConfig, error) {
	conn, err := cat.Connection(name)
	if err != nil {
		return ConnectorConfig{}, err
	}
	ref, constraint := v1alpha1.ParseRef(conn.Spec.Connector)
	m, err := cat.Connector(ref, constraint)
	if err != nil {
		return ConnectorConfig{}, fmt.Errorf("connection %s: %w", name, err)
	}
	if errs := conn.ValidateEffective(m); len(errs) > 0 {
		return ConnectorConfig{}, fmt.Errorf("connection %s: %s: %s", name, errs[0].Path, errs[0].Message)
	}
	b := newBuilder(cat)
	b.connector(name, conn.Effective(m), "")
	c := b.connectors[name]
	c.Connection, c.Config = conn.Metadata.Name, conn.Spec.Config
	return *c, nil
}

// wirePlugins gives each logic plugin the operations its grants need, and
// each write step the plugins subscribed to the event it causes. Where
// several endpoints serve an entity (a stack whose CRM, ERP and billing
// all hold customers), a plugin reads from and proposes to the endpoints
// that write the entities whose events it subscribes to: credit-check,
// subscribed to model.SalesOrder.created, reads customers from the ERP the
// orders are created in. Otherwise the first endpoint by name serves.
func (b *builder) wirePlugins() {
	pick := func(entity, opName, dir string, preferred map[string]bool) (EntityOperation, bool) {
		ops := slices.Clone(b.entityOps[entity])
		sort.Slice(ops, func(i, j int) bool {
			if pi, pj := preferred[ops[i].endpoint], preferred[ops[j].endpoint]; pi != pj {
				return pi
			}
			return ops[i].endpoint < ops[j].endpoint
		})
		for _, o := range ops {
			if o.op.Name != opName || o.op.Direction != dir {
				continue
			}
			eo := EntityOperation{Endpoint: o.endpoint, Operation: o.op.Name, Risk: o.op.Risk}
			if c := b.connectors[o.endpoint]; c != nil {
				eo.IDField = keyField(c.Config, o.op.Name)
			}
			return eo, true
		}
		return EntityOperation{}, false
	}
	entity := func(ref string) string { e, _, _ := strings.Cut(ref, "."); return e }
	for i := range b.body.Plugins {
		d := &b.body.Plugins[i]
		if d.Type != v1alpha1.PluginLogic || d.Grants.Entities == nil {
			continue
		}
		preferred := map[string]bool{} // the endpoints whose writes cause the plugin's events
		for _, wf := range b.body.Workflows {
			for _, st := range wf.Steps {
				if w := st.Write; w != nil && w.Entity != "" && contains(d.Subscribes, plugin.ModelEvent(w.Entity, w.Operation)) {
					preferred[w.Endpoint] = true
				}
			}
		}
		for _, ref := range d.Grants.Entities.Read {
			if eo, ok := pick(entity(ref), plugin.ReadOperation(entity(ref)), v1alpha1.DirectionRead, preferred); ok {
				if d.Reads == nil {
					d.Reads = map[string]EntityOperation{}
				}
				d.Reads[entity(ref)] = eo
			}
		}
		for _, ref := range d.Grants.Entities.Propose {
			if eo, ok := pick(entity(ref), plugin.ProposeOperation(entity(ref)), v1alpha1.DirectionWrite, preferred); ok {
				if d.Proposals == nil {
					d.Proposals = map[string]EntityOperation{}
				}
				d.Proposals[entity(ref)] = eo
			}
		}
	}
	for wi := range b.body.Workflows {
		for si := range b.body.Workflows[wi].Steps {
			w := b.body.Workflows[wi].Steps[si].Write
			if w == nil || w.Entity == "" {
				continue
			}
			ev := plugin.ModelEvent(w.Entity, w.Operation)
			for _, d := range b.body.Plugins {
				if d.Type == v1alpha1.PluginLogic && contains(d.Subscribes, ev) && !contains(w.Plugins, d.Name) {
					w.Plugins = append(w.Plugins, d.Name)
				}
			}
			if len(w.Plugins) > 0 {
				sort.Strings(w.Plugins)
				w.Event = ev
			}
		}
	}
}

// keyField reads the payload field an operation keys on from a connection's
// configuration (operations.<op>.key, in snake_case as columns are), or
// returns "id".
func keyField(config json.RawMessage, op string) string {
	var c struct {
		Operations map[string]struct {
			Key string `json:"key"`
		} `json:"operations"`
	}
	if json.Unmarshal(config, &c) == nil && c.Operations[op].Key != "" {
		return plugin.Camel(c.Operations[op].Key)
	}
	return "id"
}

// fail records the first error building the spec.
func (b *builder) fail(err error) {
	if b.err == nil {
		b.err = err
	}
}
