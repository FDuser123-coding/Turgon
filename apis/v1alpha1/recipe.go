package v1alpha1

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Recipe is a declarative, versioned description of one integration
// (architecture Appendix B). The compiler turns it into a runtime spec that
// generic workers interpret; no per-customer code is generated.
type Recipe struct {
	TypeMeta
	Metadata ObjectMeta `json:"metadata"`
	Spec     RecipeSpec `json:"spec"`
}

type RecipeSpec struct {
	Trigger Trigger `json:"trigger"`
	// Connectors pins connector versions by name, e.g. {"sap-ecc": "^0.4"}.
	// Endpoints may also name a stack slot ("erp") when deployed in a blueprint.
	Connectors map[string]string `json:"connectors,omitempty"`
	Steps      []Step            `json:"steps"`
	Policies   []string          `json:"policies,omitempty"`
	Capacity   *Capacity         `json:"capacity,omitempty"`
	SLO        *SLO              `json:"slo,omitempty"`
	// Extensions installs logic plugins next to the recipe, e.g.
	// ["credit-check@1.2"]: they react to the entities the recipe writes,
	// within the grants their manifests ask for.
	Extensions []string `json:"extensions,omitempty"`
}

type Trigger struct {
	Source string `json:"source"`
	Event  string `json:"event"`
	// Age starts the recipe only for records at least this old ("10d",
	// or a Go duration such as 240h): for an event such as "orders still
	// open", each record once it is that old. It sets the event's age on
	// the source connection (rest, odoo and sap-odata events take one),
	// and each event's payload carries it in whole days as turgonAgeDays.
	Age string `json:"age,omitempty"`
}

// ParseAge reads an age: whole days ("10d") or a Go duration ("240h").
func ParseAge(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("age %q: want whole days (10d) or a duration (240h)", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("age %q: want whole days (10d) or a duration (240h)", s)
	}
	return d, nil
}

// Step is a tagged union: exactly one field is set.
type Step struct {
	Map     *MapStep     `json:"map,omitempty"`
	Resolve *ResolveStep `json:"resolve,omitempty"`
	Write   *WriteStep   `json:"write,omitempty"`
}

// Kind returns "map", "resolve", "write", or "" if the step is malformed.
func (s Step) Kind() string {
	n, kind := 0, ""
	if s.Map != nil {
		n, kind = n+1, "map"
	}
	if s.Resolve != nil {
		n, kind = n+1, "resolve"
	}
	if s.Write != nil {
		n, kind = n+1, "write"
	}
	if n != 1 {
		return ""
	}
	return kind
}

type MapStep struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Mapping string `json:"mapping"`
}

type ResolveStep struct {
	Entity string `json:"entity"`
	// Strategy is exact (a known cross-reference, else a data steward),
	// probabilistic (the built-in matcher: link automatically when the
	// match is certain enough, else a steward with suggestions), or splink
	// (the same, scored by the Splink service in deploy/splink).
	Strategy       string  `json:"strategy"`
	AutoMatchAbove float64 `json:"autoMatchAbove"`
	// Match names the document fields that identify a record and how to
	// compare them. Required for probabilistic; with exact they only feed
	// the suggestions a steward sees.
	Match []MatchField `json:"match,omitempty"`
	// Ref is the document field holding the source record's reference,
	// and Into the field that receives the master record's ID; by default
	// <entity>Ref and <entity>Id (customerRef, customerId).
	Ref  string `json:"ref,omitempty"`
	Into string `json:"into,omitempty"`
	// IfUnknown is what a reference without a cross-reference does: a data
	// steward links it (default), or skip ends the run without writing,
	// for events about records Turgon never linked (an order made in the
	// ERP by hand). Only with the exact strategy.
	IfUnknown string `json:"ifUnknown,omitempty"`
}

// IfUnknownSkip ends a run whose reference has no cross-reference.
const IfUnknownSkip = "skip"

// MatchField is one identifying field of a record.
type MatchField struct {
	Field string `json:"field"`
	// Kind is email (the same address), domain (the same company email
	// domain, read from an email field; free mail providers say nothing),
	// name (similar names), or exact (equal values, e.g. a VAT ID). Match
	// a company by domain, a person by email and name.
	Kind string `json:"kind"`
}

var fieldNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// linkIDRE is a dotted path into a write's result, whose fields may carry
// hyphens: a mainframe program's reply names them as COBOL does (ORDER-NO).
var linkIDRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*$`)

// Identity-resolution strategies and match kinds.
const (
	StrategyExact         = "exact"
	StrategyProbabilistic = "probabilistic"
	StrategySplink        = "splink"
	MatchEmail            = "email"
	MatchDomain           = "domain"
	MatchName             = "name"
	MatchExact            = "exact"
)

// Approval modes for write steps.
const (
	ApprovalPolicy   = "policy"   // policy decides (default)
	ApprovalRequired = "required" // always ask a person
	ApprovalNone     = "none"     // never ask; only valid for low-risk writes
)

type WriteStep struct {
	Target         string `json:"target"`
	Operation      string `json:"operation"`
	IdempotencyKey string `json:"idempotencyKey"`
	Simulate       bool   `json:"simulate,omitempty"`
	Approval       string `json:"approval,omitempty"`
	Compensation   string `json:"compensation,omitempty"`
	// Output names a document field that receives the write's result, so
	// later steps can use it (for example, a document number to link back).
	Output string `json:"output,omitempty"`
	// Amount is the document field (a dotted path for a nested one, such
	// as totals.net) with the write's monetary amount, which policy
	// compares with approval thresholds; by default the first of netValue,
	// amount and totalAmount.
	Amount string `json:"amount,omitempty"`
	// CheckAmount compares the amount with the one the target's dry run
	// shows (the ERP's own price), and asks a person when they differ.
	// It needs simulate.
	CheckAmount *AmountCheck `json:"checkAmount,omitempty"`
	// Link records the record the write made as a cross-reference to the
	// record the run is about, so a later event from the target (the
	// record deleted there) resolves back to it.
	Link *WriteLink `json:"link,omitempty"`
}

// WriteLink links the record a write made, by an ID in its result, to a
// document field's value: the cross-reference (Entity, the target, ID) ->
// Master.
type WriteLink struct {
	Entity string `json:"entity"`
	// ID is the dotted path of the record's ID in the write's result, such
	// as OrderID.
	ID string `json:"id"`
	// Master is the document field with the ID it links to, such as
	// shopifyId.
	Master string `json:"master"`
}

// AmountCheck names where the target's dry run shows the write's amount.
type AmountCheck struct {
	// Preview is the amount's dotted path in the dry run's preview, such
	// as record.TotalNetAmount for SAP S/4HANA.
	Preview string `json:"preview"`
	// Tolerance is the relative difference allowed: 0.01 is 1%. Amounts
	// within half a cent always agree.
	Tolerance float64 `json:"tolerance,omitempty"`
}

type Capacity struct {
	PeakPerSecond float64 `json:"peakPerSecond"`
}

type SLO struct {
	P95Latency string `json:"p95Latency,omitempty"`
}

func (r *Recipe) GetTypeMeta() TypeMeta { return r.TypeMeta }
func (r *Recipe) GetMeta() ObjectMeta   { return r.Metadata }

// Endpoints returns every connector or slot name the recipe touches, trigger first.
func (r *Recipe) Endpoints() []string {
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	add(r.Spec.Trigger.Source)
	for _, s := range r.Spec.Steps {
		if s.Write != nil {
			add(s.Write.Target)
		}
	}
	return out
}

func (r *Recipe) Validate() FieldErrors {
	var es FieldErrors
	validateTypeMeta(r.TypeMeta, KindRecipe, &es)
	validateMeta(r.Metadata, false, &es)
	if r.Spec.Trigger.Source == "" {
		es.add("spec.trigger.source", "is required")
	}
	if r.Spec.Trigger.Event == "" {
		es.add("spec.trigger.event", "is required")
	}
	if a := r.Spec.Trigger.Age; a != "" {
		if _, err := ParseAge(a); err != nil {
			es.add("spec.trigger.age", "%s", err.Error())
		}
	}
	if len(r.Spec.Steps) == 0 {
		es.add("spec.steps", "at least one step is required")
	}
	for i, x := range r.Spec.Extensions {
		if name, _ := ParseRef(x); !nameRE.MatchString(name) {
			es.add(fmt.Sprintf("spec.extensions[%d]", i), "must be a plugin reference such as credit-check@1.2, got %q", x)
		}
	}
	for i, s := range r.Spec.Steps {
		path := fmt.Sprintf("spec.steps[%d]", i)
		switch s.Kind() {
		case "map":
			if s.Map.From == "" || s.Map.To == "" {
				es.add(path+".map", "from and to are required")
			}
			if s.Map.Mapping == "" {
				es.add(path+".map.mapping", "is required")
			}
		case "resolve":
			if s.Resolve.Entity == "" {
				es.add(path+".resolve.entity", "is required")
			}
			if s.Resolve.AutoMatchAbove <= 0 || s.Resolve.AutoMatchAbove > 1 {
				es.add(path+".resolve.autoMatchAbove", "must be in (0, 1], got %v", s.Resolve.AutoMatchAbove)
			}
			for j, m := range s.Resolve.Match {
				if !fieldNameRE.MatchString(m.Field) {
					es.add(fmt.Sprintf("%s.resolve.match[%d].field", path, j), "must be a document field name, got %q", m.Field)
				}
				if m.Kind != MatchEmail && m.Kind != MatchDomain && m.Kind != MatchName && m.Kind != MatchExact {
					es.add(fmt.Sprintf("%s.resolve.match[%d].kind", path, j), "must be email, domain, name or exact, got %q", m.Kind)
				}
			}
			if s.Resolve.Strategy == StrategyProbabilistic && len(s.Resolve.Match) == 0 {
				es.add(path+".resolve.match", "the probabilistic strategy needs the fields to match on")
			}
			switch s.Resolve.IfUnknown {
			case "":
			case IfUnknownSkip:
				if s.Resolve.Strategy != StrategyExact {
					es.add(path+".resolve.ifUnknown", "skip needs the exact strategy: the others link unknown records by matching")
				}
			default:
				es.add(path+".resolve.ifUnknown", "must be skip, got %q", s.Resolve.IfUnknown)
			}
		case "write":
			w := s.Write
			if w.Target == "" {
				es.add(path+".write.target", "is required")
			}
			if w.Operation == "" {
				es.add(path+".write.operation", "is required")
			}
			if strings.TrimSpace(w.IdempotencyKey) == "" {
				es.add(path+".write.idempotencyKey", "is required so retries never create duplicates")
			}
			if w.Output != "" && !fieldRE.MatchString(w.Output) {
				es.add(path+".write.output", "must be a field name, got %q", w.Output)
			}
			if l := w.Link; l != nil {
				if l.Entity == "" {
					es.add(path+".write.link.entity", "is required")
				}
				if !linkIDRE.MatchString(l.ID) {
					es.add(path+".write.link.id", "must be the result's ID field (a dotted path), got %q", l.ID)
				}
				if !fieldRE.MatchString(l.Master) {
					es.add(path+".write.link.master", "must be the document field to link to, got %q", l.Master)
				}
			}
			if w.Approval != "" && !oneOf(w.Approval, ApprovalPolicy, ApprovalRequired, ApprovalNone) {
				es.add(path+".write.approval", "must be policy, required or none, got %q", w.Approval)
			}
		default:
			es.add(path, "exactly one of map, resolve or write must be set")
		}
	}
	if r.Spec.SLO != nil && r.Spec.SLO.P95Latency != "" {
		// The latency alert is built from it.
		if d, err := time.ParseDuration(r.Spec.SLO.P95Latency); err != nil || d <= 0 {
			es.add("spec.slo.p95Latency", "must be a positive duration such as 2s or 500ms, got %q", r.Spec.SLO.P95Latency)
		}
	}
	if r.Spec.Capacity != nil && r.Spec.Capacity.PeakPerSecond <= 0 {
		es.add("spec.capacity.peakPerSecond", "must be positive")
	}
	return es
}

// ParseRef splits "name@constraint" into its parts. The constraint may be empty.
func ParseRef(ref string) (name, constraint string) {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}
