package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"go.temporal.io/sdk/temporal"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/identity"
	"github.com/fduser123-coding/turgon/pkg/mapping"
	"github.com/fduser123-coding/turgon/pkg/notify"
	"github.com/fduser123-coding/turgon/pkg/policy"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Resolver looks up identity cross-references (architecture §7.3).
type Resolver interface {
	Xref(ctx context.Context, entity, system, sourceID string) (string, bool, error)
}

// Activities holds the runtime dependencies activities use. It is safe for
// concurrent use.
type Activities struct {
	Guard    *writeguard.Guard
	Resolver Resolver
	// Audit records automatic identity matches.
	Audit audit.Recorder
	// Notifier tells people when a run needs them; nil sends nothing.
	Notifier notify.Notifier
	// Plugins runs logic plugins on the model events writes cause.
	Plugins PluginRunner
	// Splink scores records for resolve steps with strategy: splink;
	// nil leaves them to a data steward.
	Splink SplinkScorer

	mu      sync.Mutex
	mappers map[string]*mapping.Mapper
}

func nonRetryable(kind string, err error) error {
	return temporal.NewNonRetryableApplicationError(err.Error(), kind, err)
}

// Map applies a mapping to the current document.
func (x *Activities) Map(_ context.Context, in MapInput) (map[string]any, error) {
	m, err := x.mapper(in.Config)
	if err != nil {
		return nil, nonRetryable(ErrTypeMapping, err)
	}
	out, err := m.Apply(in.Doc)
	var fe *mapping.FieldError
	if errors.As(err, &fe) {
		// The evaluation error can quote the record, so it goes in the
		// details, which payload encryption covers; the message names the
		// field only (local activity failures keep their message as is).
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("mapping %s: field %s could not be computed", in.Config.Mapping, fe.Field), ErrTypeMapping, nil, fe.Err.Error())
	}
	if err != nil {
		return nil, nonRetryable(ErrTypeMapping, err)
	}
	return out, nil
}

func (x *Activities) mapper(cfg compiler.MapConfig) (*mapping.Mapper, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.mappers == nil {
		x.mappers = map[string]*mapping.Mapper{}
	}
	// Mapping references are immutable versions, so the reference is a
	// safe cache key.
	if m, ok := x.mappers[cfg.Mapping]; ok {
		return m, nil
	}
	m, err := mapping.Compile(cfg.Fields)
	if err != nil {
		return nil, fmt.Errorf("mapping %s: %w", cfg.Mapping, err)
	}
	x.mappers[cfg.Mapping] = m
	return m, nil
}

// Matcher finds master records a source record may be, and links it with
// its identifying attributes (implemented by pgstore).
type Matcher interface {
	Candidates(ctx context.Context, entity string, attrs identity.Attributes) ([]identity.Candidate, error)
	Link(ctx context.Context, entity, system, sourceID, masterID string, attrs identity.Attributes) error
}

// MatchModels gives the matching model trained on a deployment's own links
// (turgon identity train); without one, the default model scores.
type MatchModels interface {
	MatchModel(ctx context.Context, entity string) (identity.Model, bool, error)
}

// SplinkScorer asks a Splink service which master records a record may
// be (identity.Splink).
type SplinkScorer interface {
	Suggest(ctx context.Context, entity string, a identity.Attributes, limit int) ([]identity.Suggestion, identity.SplinkModel, error)
}

// Resolve links the document to a master record. The document names the
// source record in <entity>Ref (customerRef) and gains <entity>Id.
//
// A known cross-reference is used as it is. Otherwise the record is scored
// against records already linked: by the built-in model (pkg/identity),
// or with strategy splink by the Splink service. With the probabilistic
// and splink strategies a certain, unambiguous match is linked and
// audited; anything else goes to a data steward with the best suggestions.
func (x *Activities) Resolve(ctx context.Context, in ResolveInput) (map[string]any, error) {
	entity := strings.TrimPrefix(in.Config.Entity, "model.")
	refField, into := in.Config.Fields()
	switch in.Config.Strategy {
	case v1alpha1.StrategyExact, v1alpha1.StrategyProbabilistic, v1alpha1.StrategySplink:
	default:
		return nil, nonRetryable(ErrTypeUnresolved, fmt.Errorf("unknown strategy %q", in.Config.Strategy))
	}
	if x.Resolver == nil {
		return nil, nonRetryable(ErrTypeUnresolved, errors.New("no identity resolver configured"))
	}
	ref, ok := in.Doc[refField].(string)
	if !ok || ref == "" {
		return nil, nonRetryable(ErrTypeUnresolved, fmt.Errorf("document has no %s to resolve", refField))
	}
	id, found, err := x.Resolver.Xref(ctx, entity, in.System, ref)
	if err != nil {
		return nil, err // transient: retry
	}
	if !found && in.Endpoint != "" && in.Endpoint != in.System {
		if id, found, err = x.legacyXref(ctx, entity, in.System, in.Endpoint, ref); err != nil {
			return nil, err
		}
	}
	if !found && in.Config.IfUnknown == v1alpha1.IfUnknownSkip {
		// No master to set: the workflow ends the run.
		out := make(map[string]any, len(in.Doc))
		for k, v := range in.Doc {
			if k != into {
				out[k] = v
			}
		}
		return out, nil
	}
	if !found {
		attrs := identity.Extract(in.Doc, in.Config.Match)
		var suggestions []identity.Suggestion
		m, canMatch := x.Resolver.(Matcher)
		scorer, why := "", ""
		if in.Config.Strategy == v1alpha1.StrategySplink && canMatch && len(attrs) > 0 {
			if x.Splink == nil {
				why = "; no Splink service is configured (TURGON_SPLINK_URL)"
			} else {
				s, model, err := x.Splink.Suggest(ctx, entity, attrs, 3)
				var refused *identity.SplinkError
				switch {
				case errors.Is(err, identity.ErrNoSplinkModel):
					why = "; the Splink service has no model for it until a steward links some"
				case errors.As(err, &refused):
					return nil, nonRetryable(ErrTypeInvalid, err)
				case err != nil:
					return nil, err // transient: retry
				default:
					suggestions, scorer = s, fmt.Sprintf("splink (%d records of %d masters)", model.Records, model.Masters)
				}
			}
		}
		if scorer == "" && canMatch && len(attrs) > 0 {
			candidates, err := m.Candidates(ctx, entity, attrs)
			if err != nil {
				return nil, err // transient: retry
			}
			model := identity.Default
			if mm, ok := x.Resolver.(MatchModels); ok {
				trained, found, err := mm.MatchModel(ctx, entity)
				if err != nil {
					return nil, err // transient: retry
				}
				if found {
					model = trained
				}
			}
			suggestions = model.Suggest(attrs, candidates, 3)
		}
		master, certain := identity.Decide(suggestions, in.Config.AutoMatchAbove)
		auto := in.Config.Strategy == v1alpha1.StrategyProbabilistic ||
			(in.Config.Strategy == v1alpha1.StrategySplink && scorer != "")
		if !certain || !auto {
			// The record's reference stays in the details (encrypted with
			// payload encryption); the message must not quote it.
			msg := fmt.Sprintf("a %s from %s has no master record; it needs a data steward%s", entity, in.System, why)
			return nil, temporal.NewNonRetryableApplicationError(msg, ErrTypeUnresolved, nil,
				Unresolved{Entity: entity, System: in.System, Ref: ref, Attributes: attrs, Suggestions: suggestions})
		}
		if err := m.Link(ctx, entity, in.System, ref, master, attrs); err != nil {
			return nil, err
		}
		if x.Audit != nil {
			detail := map[string]any{
				"entity": entity, "system": in.System, "ref": ref, "master": master,
				"score": suggestions[0].Score, "reasons": suggestions[0].Reasons, "threshold": in.Config.AutoMatchAbove,
			}
			if scorer != "" {
				detail["model"] = scorer
			}
			if _, err := x.Audit.Record("turgon/resolver", "xref.matched", detail); err != nil {
				return nil, err
			}
		}
		id = master
	}
	out := make(map[string]any, len(in.Doc)+1)
	for k, v := range in.Doc {
		out[k] = v
	}
	out[into] = id
	return out, nil
}

// PrepareWrite builds the write request and runs the guard's first phase.
func (x *Activities) PrepareWrite(ctx context.Context, in PrepareInput) (PrepareOutput, error) {
	req, err := buildRequest(in)
	if err != nil {
		return PrepareOutput{}, nonRetryable(ErrTypeInvalid, err)
	}
	p, err := x.Guard.Prepare(ctx, req)
	if err != nil {
		return PrepareOutput{}, classify(err)
	}
	if p.AmountMismatch != "" {
		// The commit, which does not dry-run again, must insist on the
		// approval the mismatch asked for.
		req.RequireApproval = true
	}
	return PrepareOutput{Request: req, Prepared: p}, nil
}

// OpenApproval records the run's request for a write's approval, or
// returns the run whose request for it is open. Without a ledger every run
// asks, as before.
func (x *Activities) OpenApproval(_ context.Context, in LedgerInput) (string, error) {
	l := x.Guard.Ledger()
	if l == nil {
		return "", nil
	}
	return l.OpenApproval(in.Key, in.Run, in.Until)
}

// CloseApproval ends the run's request and returns the runs to wake.
func (x *Activities) CloseApproval(_ context.Context, in LedgerInput) ([]string, error) {
	l := x.Guard.Ledger()
	if l == nil {
		return nil, nil
	}
	return l.CloseApproval(in.Key, in.Run)
}

// XrefMover moves a cross-reference to another system name (pgstore.Store).
type XrefMover interface {
	MoveXref(ctx context.Context, entity, from, to, sourceID string) error
}

// legacyXref reads a cross-reference kept under the endpoint's name, as
// they were before systems were named by connection, and moves it, with
// the attributes kept for matching, to the connection's name, so the next
// read finds it there.
func (x *Activities) legacyXref(ctx context.Context, entity, system, endpoint, ref string) (string, bool, error) {
	id, found, err := x.Resolver.Xref(ctx, entity, endpoint, ref)
	if err != nil || !found {
		return id, found, err
	}
	if m, ok := x.Resolver.(XrefMover); ok {
		if err := m.MoveXref(ctx, entity, endpoint, system, ref); err != nil {
			return "", false, err
		}
		// Moved, or the connection's name already had a link: read it there.
		return x.Resolver.Xref(ctx, entity, system, ref)
	}
	return id, true, nil
}

// Linker records cross-references (pgstore.Store).
type Linker interface {
	PutXref(ctx context.Context, entity, system, sourceID, masterID string) error
}

// LinkWrite records the record a write made as a cross-reference to the
// document's master field, so the target's later events about it (its
// deletion) resolve back. Linking again is harmless.
func (x *Activities) LinkWrite(ctx context.Context, in LinkInput) error {
	l, ok := x.Resolver.(Linker)
	if !ok {
		return nonRetryable(ErrTypeInvalid, errors.New("write link: no cross-reference store configured"))
	}
	entity, sid, mid, err := linkIDs(in)
	if err != nil {
		return err
	}
	return l.PutXref(ctx, entity, in.System, sid, mid)
}

// Unlinker removes cross-references (pgstore.Store).
type Unlinker interface {
	DeleteXref(ctx context.Context, entity, system, sourceID, masterID string) error
}

// UnlinkWrite removes the link a write made once the write is undone, so
// the target's later event about the record (the undo deleting or
// cancelling it) finds no link and ends its run without writing.
func (x *Activities) UnlinkWrite(ctx context.Context, in LinkInput) error {
	u, ok := x.Resolver.(Unlinker)
	if !ok {
		return nil
	}
	entity, sid, mid, err := linkIDs(in)
	if err != nil {
		return err
	}
	return u.DeleteXref(ctx, entity, in.System, sid, mid)
}

// linkIDs reads a link's entity, the record's ID in the result and the
// master ID in the document.
func linkIDs(in LinkInput) (entity, sourceID, masterID string, err error) {
	var result map[string]any
	if err := json.Unmarshal(in.Result, &result); err != nil {
		return "", "", "", nonRetryable(ErrTypeInvalid, fmt.Errorf("write link: the result is not an object: %v", err))
	}
	// An ID is a string or a number: an object at the path is a wrong
	// path, not an ID to link by.
	id, _ := lookup(result, in.Link.ID)
	master, _ := lookup(in.Doc, in.Link.Master)
	sid, _ := scalarText(id)
	mid, _ := scalarText(master)
	if _, isBool := id.(bool); sid == "" || mid == "" || isBool {
		return "", "", "", nonRetryable(ErrTypeInvalid, fmt.Errorf("write link: the result has no ID at %s or the document none at %s (a string or a number)", in.Link.ID, in.Link.Master))
	}
	return strings.TrimPrefix(in.Link.Entity, "model."), sid, mid, nil
}

// CommitWrite runs the guard's second phase.
func (x *Activities) CommitWrite(ctx context.Context, in CommitInput) (writeguard.Outcome, error) {
	out, err := x.Guard.CommitFor(ctx, in.Request, in.Approval, in.Run)
	if err != nil && !(errors.Is(err, writeguard.ErrUnconfirmed) && out.Status == writeguard.StatusCommitted) {
		return out, classify(err)
	}
	return out, err
}

// Compensate undoes a committed write.
func (x *Activities) Compensate(ctx context.Context, in CompensateInput) error {
	return x.Guard.Compensate(ctx, in.Request, in.Result)
}

func classify(err error) error {
	switch {
	case errors.Is(err, writeguard.ErrDenied):
		return nonRetryable(ErrTypeDenied, err)
	case errors.Is(err, writeguard.ErrRejected):
		return nonRetryable(ErrTypeRejected, err)
	case errors.Is(err, writeguard.ErrInvalid):
		return nonRetryable(ErrTypeInvalid, err)
	default:
		return err
	}
}

// buildRequest turns a compiled write step into a guard request. Recipe
// writes act as the recipe's own service identity.
func buildRequest(in PrepareInput) (writeguard.Request, error) {
	c := in.Config
	key, err := Render(c.IdempotencyKey, in.Source, in.Doc)
	if err != nil {
		return writeguard.Request{}, err
	}
	payload, err := json.Marshal(in.Doc)
	if err != nil {
		return writeguard.Request{}, err
	}
	amount := AmountOf(in.Doc)
	if c.Amount != "" {
		amount = AmountAt(in.Doc, c.Amount)
	}
	var check *writeguard.AmountCheck
	if c.CheckAmount != nil {
		check = &writeguard.AmountCheck{Preview: c.CheckAmount.Preview, Tolerance: c.CheckAmount.Tolerance}
	}
	return writeguard.Request{
		Recipe:          in.Workflow,
		Target:          c.Endpoint,
		Operation:       c.Operation,
		Tool:            strings.ReplaceAll(c.Operation, "-", "_"),
		Risk:            c.Risk,
		Subject:         policy.Subject{ID: "turgon/recipe/" + in.Workflow, Roles: []string{policy.RoleOperator}},
		IdempotencyKey:  key,
		Payload:         payload,
		Entity:          c.Entity,
		Amount:          amount,
		Simulate:        c.Simulation != "",
		Compensation:    c.Compensation,
		RequireApproval: c.Approval == "required",
		CheckAmount:     check,
		Reason:          fmt.Sprintf("recipe %s step %s", in.Workflow, in.Step),
	}, nil
}

// amountFields name a document's monetary amount, in order of preference;
// policy compares it with approval thresholds.
var amountFields = []string{"netValue", "amount", "totalAmount"}

// AmountOf returns a document's monetary amount, or 0 if it has none.
func AmountOf(doc map[string]any) float64 {
	for _, f := range amountFields {
		switch v := doc[f].(type) {
		case float64:
			return v
		case json.Number:
			n, _ := v.Float64()
			return n
		}
	}
	return 0
}

// AmountAt returns the number at a dotted path of a document (totals.net),
// or 0 if there is none (see writeguard.AmountAt).
func AmountAt(doc map[string]any, path string) float64 {
	n, _ := writeguard.AmountAt(doc, path)
	return n
}

func lowerFirst(s string) string {
	for i, r := range s {
		return string(unicode.ToLower(r)) + s[i+len(string(r)):]
	}
	return s
}
