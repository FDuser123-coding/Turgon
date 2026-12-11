package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
	"github.com/fduser123-coding/turgon/pkg/metrics"
	"github.com/fduser123-coding/turgon/pkg/policy"
	"github.com/fduser123-coding/turgon/pkg/policy/opa"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Options assemble a runtime.
type Options struct {
	Registry connector.Registry
	Secrets  connector.SecretResolver
	Store    writeguard.Store
	Resolver Resolver
	Audit    audit.Recorder
	// Policy defaults to policy.WritebackDefault until OPA bundles are wired in.
	Policy policy.Decider
	// Webhooks makes the runtime receive trigger events that are configured
	// to arrive by webhook; their signing secrets must then be available.
	Webhooks bool
}

// Runtime is a compiled spec bound to live connectors.
type Runtime struct {
	Spec       *compiler.RuntimeSpec
	Activities *Activities
	Sources    map[string]connector.Source
	// Webhooks are the trigger events this runtime receives by webhook, by
	// endpoint and event (only with Options.Webhooks).
	Webhooks map[string]map[string]connector.Webhook
	// Streams are the trigger events that arrive over a subscription (see
	// Streams), by endpoint and event.
	Streams   map[string]map[string]bool
	instances map[string]connector.Instance
}

// New connects every endpoint the spec's workflows use, and the endpoints
// of agent write tools this worker has a connector for. Other endpoints
// (for example slots reached only by read tools) are skipped.
func New(ctx context.Context, spec *compiler.RuntimeSpec, opts Options) (*Runtime, error) {
	if opts.Policy == nil {
		opts.Policy = policy.WritebackDefault{}
	}
	used := map[string]bool{}
	for _, wf := range spec.Spec.Workflows {
		used[wf.Trigger.Endpoint] = true
		for _, s := range wf.Steps {
			if s.Write != nil {
				used[s.Write.Endpoint] = true
			}
		}
	}
	agentOnly := map[string]bool{}
	for _, t := range spec.Spec.Tools {
		if t.Risk != v1alpha1.RiskRead && !used[t.Endpoint] {
			agentOnly[t.Endpoint] = true
		}
	}
	rt := &Runtime{Spec: spec, Sources: map[string]connector.Source{}, Webhooks: map[string]map[string]connector.Webhook{},
		Streams: map[string]map[string]bool{}, instances: map[string]connector.Instance{}}
	targets := map[string]writeguard.TargetConfig{}
	for _, c := range spec.Spec.Connectors {
		if !used[c.Endpoint] && !agentOnly[c.Endpoint] {
			continue
		}
		factory, ok := opts.Registry[c.Name]
		if !ok && agentOnly[c.Endpoint] {
			continue
		}
		if !ok {
			rt.Close()
			if c.Runtime != v1alpha1.RuntimeNative {
				return nil, fmt.Errorf("endpoint %s: connector %s (runtime %s) runs in a sidecar: set TURGON_CONNECTORS=%s=unix:///var/run/turgon/connectors/%s.sock", c.Endpoint, c.Name, c.Runtime, c.Name, c.Name)
			}
			return nil, fmt.Errorf("endpoint %s: no runtime for connector %s (runtime %s) in this worker", c.Endpoint, c.Name, c.Runtime)
		}
		inst, err := factory(ctx, c, opts.Secrets)
		if err != nil {
			rt.Close()
			return nil, err
		}
		rt.instances[c.Endpoint] = inst
		targets[c.Endpoint] = writeguard.TargetConfig{Target: inst, Limits: c.Limits, Metered: c.Metered}
		if src, ok := inst.(connector.Source); ok {
			rt.Sources[c.Endpoint] = src
		}
	}
	for _, wf := range spec.Spec.Workflows {
		src, ok := rt.Sources[wf.Trigger.Endpoint]
		if !ok {
			rt.Close()
			return nil, fmt.Errorf("workflow %s: endpoint %s cannot emit events", wf.Name, wf.Trigger.Endpoint)
		}
		if st, ok := src.(connector.Streamer); ok && st.Streams(wf.Trigger.Event) {
			if rt.Streams[wf.Trigger.Endpoint] == nil {
				rt.Streams[wf.Trigger.Endpoint] = map[string]bool{}
			}
			rt.Streams[wf.Trigger.Endpoint][wf.Trigger.Event] = true
			continue
		}
		ws, ok := src.(connector.WebhookSource)
		if !opts.Webhooks || !ok {
			continue
		}
		hook, err := ws.Webhook(wf.Trigger.Event)
		if errors.Is(err, connector.ErrNoWebhook) {
			continue
		}
		if err != nil {
			rt.Close()
			return nil, fmt.Errorf("workflow %s: %w", wf.Name, err)
		}
		if rt.Webhooks[wf.Trigger.Endpoint] == nil {
			rt.Webhooks[wf.Trigger.Endpoint] = map[string]connector.Webhook{}
		}
		rt.Webhooks[wf.Trigger.Endpoint][wf.Trigger.Event] = hook
	}
	decider, err := recipeDeciders(ctx, spec, opts.Policy)
	if err != nil {
		rt.Close()
		return nil, err
	}
	guard, err := writeguard.New(writeguard.Config{
		Targets: targets, Policy: decider, Audit: opts.Audit, Store: opts.Store,
	})
	if err != nil {
		rt.Close()
		return nil, err
	}
	rt.Activities = &Activities{Guard: guard, Resolver: opts.Resolver, Audit: opts.Audit}
	return rt, nil
}

// Verify runs the live checks of the named endpoints' connectors (every
// endpoint if none is named) and returns their results, by endpoint. A
// worker verifies a runtime built with rotated secrets before using it.
func (rt *Runtime) Verify(ctx context.Context, endpoints ...string) map[string][]connector.CheckResult {
	want := map[string]bool{}
	for _, ep := range endpoints {
		want[ep] = true
	}
	out := map[string][]connector.CheckResult{}
	for ep, inst := range rt.instances {
		if len(want) > 0 && !want[ep] {
			continue
		}
		if chk, ok := inst.(connector.Checker); ok {
			out[ep] = chk.Check(ctx)
		}
	}
	return out
}

// Close releases connector resources.
func (rt *Runtime) Close() {
	for _, inst := range rt.instances {
		inst.Close()
	}
}

// Starter starts a workflow run exactly once per ID; starting an ID that
// already exists must succeed without starting a second run.
type Starter interface {
	Start(ctx context.Context, id string, in RunInput) error
}

// CursorStore persists source positions.
type CursorStore interface {
	Cursor(ctx context.Context, name string) (int64, error)
	SetCursor(ctx context.Context, name string, pos int64) error
}

// Inbox holds events delivered by webhook until their runs start.
type Inbox interface {
	// Deliver stores events for a source and returns how many were new.
	Deliver(ctx context.Context, source string, events []connector.Event) (int, error)
	// Inbox returns delivered events after a position, in order.
	Inbox(ctx context.Context, source, name string, after int64, limit int) ([]connector.Event, error)
}

// InboxSource names an event's inbox.
func InboxSource(endpoint, event string) string { return endpoint + "/" + event }

// DefaultReconcile is how often an event that arrives by webhook is also
// polled, to start runs for deliveries the provider never made.
const DefaultReconcile = 5 * time.Minute

// Dispatcher reads events from sources and starts one run per event.
// Run IDs derive from the workflow and event, so re-reading an event after
// a crash, or reading it both from a webhook and a poll, never starts a
// second run.
type Dispatcher struct {
	Runtime *Runtime
	Cursors CursorStore
	Starter Starter
	// Batch is the maximum number of events read per source per poll. Default 100.
	Batch int
	// ApprovalTimeout is passed to each run; zero uses the default.
	ApprovalTimeout time.Duration
	// Inbox holds webhook deliveries for the runtime's webhook events.
	// Those events are read from it on every pass and polled from their
	// source only every Reconcile (default DefaultReconcile).
	Inbox     Inbox
	Reconcile time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Links lists linked records for sources that sweep (connector.Sweeper);
	// without it, nothing sweeps.
	Links SweepStore

	lastPolled map[string]time.Time
}

// SweepStore keeps what sweeps need: the records Turgon linked, those
// found gone, and each sweep's progress (pgstore.Store).
type SweepStore interface {
	// SweepLinks lists up to limit IDs after after, in order, of records
	// linked under (entity, system) that the sweep has not started.
	SweepLinks(ctx context.Context, sweep, entity, system, after string, limit int) ([]string, error)
	// MarkSwept records records found gone: pending, or started.
	MarkSwept(ctx context.Context, sweep string, ids []string, pending bool) error
	// MarkHandled records records started by their own event, for those
	// linked under (entity, system); MarkSkipped, records found gone
	// another way than the event reports, with no run.
	MarkHandled(ctx context.Context, sweep, entity, system string, ids []string) error
	MarkSkipped(ctx context.Context, sweep string, ids []string) error
	// RecordSweepPass logs what a pass did, for the console's history.
	RecordSweepPass(ctx context.Context, sweep string, p connector.SweepPass) error
	// SweepPendingCount counts the records the sweep found gone once;
	// SweepLastRound is when its last round ended, if one did.
	SweepPendingCount(ctx context.Context, sweep string) (int, error)
	SweepLastRound(ctx context.Context, sweep string) (time.Time, bool, error)
	// SweepPending reports which of ids an earlier round found gone.
	SweepPending(ctx context.Context, sweep string, ids []string) (map[string]bool, error)
	// ClearPending forgets pending records found there again.
	ClearPending(ctx context.Context, sweep string, ids []string) error
	// SweepState and SetSweepState keep when a sweep is next due and where
	// its round stopped.
	SweepState(ctx context.Context, sweep string) (due time.Time, after string, found bool, err error)
	SetSweepState(ctx context.Context, sweep string, due time.Time, after, lastErr string, roundDone bool) error
}

// NewStarter is implemented by starters that can refuse an ID that ever
// ran, failed runs included (TemporalStarter).
type NewStarter interface {
	StartNew(ctx context.Context, id string, in RunInput) error
}

// InboxReaders names, for each inbox source this dispatcher reads (webhook
// or subscription events), the cursors that read it: what pruning the
// inbox must wait for.
func (d *Dispatcher) InboxReaders() map[string][]string {
	out := map[string][]string{}
	for _, wf := range d.Runtime.Spec.Spec.Workflows {
		_, hooked := d.Runtime.Webhooks[wf.Trigger.Endpoint][wf.Trigger.Event]
		streamed := d.Runtime.Streams[wf.Trigger.Endpoint][wf.Trigger.Event]
		if !hooked && !streamed {
			continue
		}
		src := InboxSource(wf.Trigger.Endpoint, wf.Trigger.Event)
		out[src] = append(out[src], wf.Name+"@"+wf.Trigger.Endpoint+"/"+wf.Trigger.Event+"#inbox")
	}
	return out
}

// RunID is the workflow ID for an event.
func RunID(workflow string, ev connector.Event) string {
	return workflow + "/" + ev.ID
}

// Poll performs one pass over every workflow's trigger and returns how
// many runs were started. The cursor advances only past started events.
func (d *Dispatcher) Poll(ctx context.Context) (int, error) {
	batch := d.Batch
	if batch <= 0 {
		batch = 100
	}
	wfs := append([]compiler.Workflow{}, d.Runtime.Spec.Spec.Workflows...)
	sort.Slice(wfs, func(i, j int) bool { return wfs[i].Name < wfs[j].Name })
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	reconcile := d.Reconcile
	if reconcile <= 0 {
		reconcile = DefaultReconcile
	}
	if d.lastPolled == nil {
		d.lastPolled = map[string]time.Time{}
	}
	started := 0
	var errs []error
	for _, wf := range wfs {
		name := wf.Name + "@" + wf.Trigger.Endpoint + "/" + wf.Trigger.Event
		src := d.Runtime.Sources[wf.Trigger.Endpoint]
		_, hooked := d.Runtime.Webhooks[wf.Trigger.Endpoint][wf.Trigger.Event]
		streamed := d.Runtime.Streams[wf.Trigger.Endpoint][wf.Trigger.Event]
		if streamed && d.Inbox == nil {
			errs = append(errs, fmt.Errorf("%s: arrives by subscription, which needs an inbox", name))
			continue
		}
		if !streamed {
			if err := d.seedCursor(ctx, src, wf, name, now()); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if !streamed && (!hooked || d.Inbox == nil) {
			n, err := d.drain(ctx, wf, name, func(after int64) ([]connector.Event, error) {
				evs, err := src.Poll(ctx, wf.Trigger.Event, after, batch)
				polled(wf.Name, err)
				return evs, err
			})
			metrics.Events.WithLabelValues(wf.Name, "poll").Add(float64(n))
			started += n
			errs = append(errs, err)
			continue
		}
		// The event arrives by webhook. Polling now and then reconciles:
		// what it finds goes into the same inbox, where each event ID is
		// kept once, so an event read both ways starts one run, and a run
		// that failed (an approval rejected) is not started again.
		inbox := InboxSource(wf.Trigger.Endpoint, wf.Trigger.Event)
		// A subscription resumes where it stopped: nothing to reconcile.
		if last, ok := d.lastPolled[name]; !streamed && (!ok || now().Sub(last) >= reconcile) {
			err := d.reconcile(ctx, src, wf, name, inbox, batch)
			polled(wf.Name, err)
			if err != nil {
				errs = append(errs, err)
			} else {
				d.lastPolled[name] = now()
			}
		}
		n, err := d.drain(ctx, wf, name+"#inbox", func(after int64) ([]connector.Event, error) {
			return d.Inbox.Inbox(ctx, inbox, wf.Trigger.Event, after, batch)
		})
		// Webhook deliveries, what reconciling polls found missing, and
		// what subscriptions received.
		metrics.Events.WithLabelValues(wf.Name, "inbox").Add(float64(n))
		started += n
		errs = append(errs, err)
	}
	// Sweeps come after the events: a deletion the source still reports
	// starts its run with the time it happened.
	for _, wf := range wfs {
		n, err := d.sweep(ctx, wf, now())
		metrics.Events.WithLabelValues(wf.Name, "sweep").Add(float64(n))
		started += n
		errs = append(errs, err)
	}
	return started, errors.Join(errs...)
}

// Sweep pacing: a pass reads at most sweepBatchesPerPass batches, so a
// sweep of many records spreads over passes and never holds up the other
// workflows' events; a failed sweep is tried again after sweepRetry (or its
// period, if shorter), from where it stopped.
const (
	sweepBatchesPerPass = 10
	sweepRetry          = 10 * time.Minute
)

// sweepName names a workflow's sweep in the store.
func sweepName(wf compiler.Workflow) string {
	return wf.Name + "@" + wf.Trigger.Endpoint + "/" + wf.Trigger.Event + "#sweep"
}

// sweeper returns the workflow's source as a Sweeper, when its trigger
// sweeps and there is a store for it.
func (d *Dispatcher) sweeper(wf compiler.Workflow) (connector.Sweeper, string, time.Duration, bool) {
	sw, ok := d.Runtime.Sources[wf.Trigger.Endpoint].(connector.Sweeper)
	if !ok || d.Links == nil {
		return nil, "", 0, false
	}
	entity, every, ok := sw.Sweeps(wf.Trigger.Event)
	return sw, entity, every, ok
}

// markHandled records that a record's own event started its run, so a
// sweep that finds the record gone does not start another.
// Only a linked record is marked: the sweep asks about no other.
func (d *Dispatcher) markHandled(ctx context.Context, wf compiler.Workflow, ev connector.Event) error {
	_, entity, _, ok := d.sweeper(wf)
	if !ok {
		return nil
	}
	system := compiler.SystemOf(wf.Trigger.System, wf.Trigger.Endpoint)
	return d.Links.MarkHandled(ctx, sweepName(wf), entity, system, []string{connector.RecordID(ev.ID)})
}

// sweep asks, once every period the source sets, which of the records
// Turgon linked for a workflow's trigger the source no longer has. A
// record found gone is noted; if the next round still finds it gone, and
// its own event has not started its run meanwhile (a deletion the source
// reports after its settle, or after a poll that failed), the sweep starts
// the workflow for it, as its event would have. A record started either
// way is not asked about again.
func (d *Dispatcher) sweep(ctx context.Context, wf compiler.Workflow, now time.Time) (int, error) {
	sw, entity, every, ok := d.sweeper(wf)
	if !ok {
		return 0, nil
	}
	name := sweepName(wf)
	due, after, found, err := d.Links.SweepState(ctx, name)
	if err != nil {
		return 0, err
	}
	if found && now.Before(due) {
		return 0, nil
	}
	system := compiler.SystemOf(wf.Trigger.System, wf.Trigger.Endpoint)
	batch := sw.SweepBatch(wf.Trigger.Event)
	started := 0
	var pass connector.SweepPass
	// done records the pass and its state; a pass's log failing fails the
	// pass, as its state failing does.
	done := func(due time.Time, after string, roundDone bool, err error) (int, error) {
		lastErr := ""
		if err != nil {
			lastErr = err.Error()
		}
		pass.Started, pass.Error = started, lastErr
		if serr := d.Links.SetSweepState(ctx, name, due, after, lastErr, roundDone); serr != nil {
			err = errors.Join(err, serr)
		}
		if rerr := d.Links.RecordSweepPass(ctx, name, pass); rerr != nil {
			err = errors.Join(err, rerr)
		}
		sweepMetrics(ctx, d.Links, wf.Name, name, every, pass, roundDone, err)
		if err != nil {
			return started, fmt.Errorf("%s: %w", name, err)
		}
		return started, nil
	}
	fail := func(err error) (int, error) {
		return done(now.Add(min(every, sweepRetry)), after, false, err)
	}
	for i := 0; i < sweepBatchesPerPass; i++ {
		ids, err := d.Links.SweepLinks(ctx, name, entity, system, after, batch)
		if err != nil {
			return fail(err)
		}
		if len(ids) == 0 {
			// The round is over: the next is due a period from now.
			return done(now.Add(every), "", true, nil)
		}
		pass.Asked += len(ids)
		gone, err := sw.Missing(ctx, wf.Trigger.Event, ids)
		if err != nil {
			return fail(err)
		}
		isGone := map[string]bool{}
		var goneIDs []string
		for _, ev := range gone {
			isGone[ev.ID], goneIDs = true, append(goneIDs, ev.ID)
		}
		var present []string
		for _, id := range ids {
			if !isGone[id] {
				present = append(present, id)
			}
		}
		if err := d.Links.ClearPending(ctx, name, present); err != nil {
			return fail(err)
		}
		pending, err := d.Links.SweepPending(ctx, name, goneIDs)
		if err != nil {
			return fail(err)
		}
		var noted, other []string
		for _, ev := range gone {
			if ev.Skip {
				// Gone another way than the event reports (an order
				// posted as an invoice): handled, nothing to start.
				other = append(other, ev.ID)
				continue
			}
			if !pending[ev.ID] {
				noted = append(noted, ev.ID)
				continue
			}
			in := RunInput{SpecDigest: d.Runtime.Spec.Metadata.Digest, Workflow: wf, Event: ev, ApprovalTimeout: d.ApprovalTimeout}
			start := d.Starter.Start
			if ns, ok := d.Starter.(NewStarter); ok {
				start = ns.StartNew
			}
			if err := start(ctx, RunID(wf.Name, ev), in); err != nil {
				return fail(fmt.Errorf("start %s: %w", ev.ID, err))
			}
			started++
			if err := d.Links.MarkSwept(ctx, name, []string{ev.ID}, false); err != nil {
				return fail(err)
			}
		}
		if err := d.Links.MarkSwept(ctx, name, noted, true); err != nil {
			return fail(err)
		}
		pass.Found += len(noted)
		if err := d.Links.MarkSkipped(ctx, name, other); err != nil {
			return fail(err)
		}
		pass.Skipped += len(other)
		after = ids[len(ids)-1]
	}
	// More to read: the next pass carries on from here.
	return done(now, after, false, nil)
}

// seedCursor starts a cursor never moved at the position its source gives
// for the time of the first poll (connector.Starter), for an event that
// reads from then rather than from the beginning.
func (d *Dispatcher) seedCursor(ctx context.Context, src connector.Source, wf compiler.Workflow, cursor string, now time.Time) error {
	st, ok := src.(connector.Starter)
	if !ok {
		return nil
	}
	// Asked first: most events read from the beginning, and need no
	// look at their cursor.
	start, ok := st.StartPosition(wf.Trigger.Event, now)
	if !ok {
		return nil
	}
	pos, err := d.Cursors.Cursor(ctx, cursor)
	if err != nil || pos != 0 {
		return err
	}
	return d.Cursors.SetCursor(ctx, cursor, start)
}

// sweepMetrics records a sweep pass for Prometheus: its result, what it did
// with the linked records, the records pending, and when a round ended.
func sweepMetrics(ctx context.Context, links SweepStore, workflow, sweep string, every time.Duration, p connector.SweepPass, roundDone bool, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	metrics.SweepPasses.WithLabelValues(workflow, result).Inc()
	for kind, n := range map[string]int{"asked": p.Asked, "found": p.Found, "started": p.Started, "skipped": p.Skipped} {
		metrics.SweepRecords.WithLabelValues(workflow, kind).Add(float64(n))
	}
	metrics.SweepEvery.WithLabelValues(workflow).Set(every.Seconds())
	if roundDone && err == nil {
		metrics.SweepLastRound.WithLabelValues(workflow).SetToCurrentTime()
	} else if last, ok, lerr := links.SweepLastRound(ctx, sweep); lerr == nil && ok {
		// From the store, so a restarted worker reports it from its first
		// pass, not only once a round ends again.
		metrics.SweepLastRound.WithLabelValues(workflow).Set(float64(last.UnixNano()) / 1e9)
	}
	if n, perr := links.SweepPendingCount(ctx, sweep); perr == nil {
		metrics.SweepPending.WithLabelValues(workflow).Set(float64(n))
	}
}

// polled records a poll of a workflow's source.
func polled(workflow string, err error) {
	if err != nil {
		metrics.PollErrors.WithLabelValues(workflow).Inc()
		return
	}
	metrics.LastPoll.WithLabelValues(workflow).SetToCurrentTime()
}

// reconcile polls a webhook event's source into its inbox, one batch at a
// time until the source has nothing more.
func (d *Dispatcher) reconcile(ctx context.Context, src connector.Source, wf compiler.Workflow, cursor, inbox string, batch int) error {
	for {
		pos, err := d.Cursors.Cursor(ctx, cursor)
		if err != nil {
			return err
		}
		events, err := src.Poll(ctx, wf.Trigger.Event, pos, batch)
		if err != nil {
			return fmt.Errorf("%s: %w", cursor, err)
		}
		if len(events) == 0 {
			return nil
		}
		// Skip markers only move the cursor.
		var deliver []connector.Event
		for _, ev := range events {
			if !ev.Skip {
				deliver = append(deliver, ev)
			}
		}
		if len(deliver) > 0 {
			if _, err := d.Inbox.Deliver(ctx, inbox, deliver); err != nil {
				return fmt.Errorf("%s: inbox: %w", cursor, err)
			}
		}
		if err := d.Cursors.SetCursor(ctx, cursor, events[len(events)-1].Position); err != nil {
			return err
		}
		// A short batch does not mean the source is drained: an API that
		// answers fewer rows than asked (maxItems), or a batch cut at a
		// timestamp, has more. Only an empty one does.
	}
}

// drain starts runs for the events after a cursor and advances it past
// each event whose run started.
func (d *Dispatcher) drain(ctx context.Context, wf compiler.Workflow, cursor string, read func(after int64) ([]connector.Event, error)) (int, error) {
	pos, err := d.Cursors.Cursor(ctx, cursor)
	if err != nil {
		return 0, err
	}
	events, err := read(pos)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", cursor, err)
	}
	started := 0
	for _, ev := range events {
		if ev.Skip {
			// Items the source's filter left out: nothing to start.
			if err := d.Cursors.SetCursor(ctx, cursor, ev.Position); err != nil {
				return started, err
			}
			continue
		}
		in := RunInput{SpecDigest: d.Runtime.Spec.Metadata.Digest, Workflow: wf, Event: ev, ApprovalTimeout: d.ApprovalTimeout}
		// An event read again (a crash before the cursor moved, two
		// replicas polling at once) never starts a run that already ran:
		// one that failed (an approval rejected) stays failed, and is
		// started again only by a person's retry.
		start := d.Starter.Start
		if ns, ok := d.Starter.(NewStarter); ok {
			start = ns.StartNew
		}
		if err := start(ctx, RunID(wf.Name, ev), in); err != nil {
			return started, fmt.Errorf("%s: start %s: %w", cursor, ev.ID, err) // keep the cursor before it
		}
		started++
		if err := d.markHandled(ctx, wf, ev); err != nil {
			return started, fmt.Errorf("%s: %w", cursor, err)
		}
		if err := d.Cursors.SetCursor(ctx, cursor, ev.Position); err != nil {
			return started, err
		}
	}
	return started, nil
}

// recipeDeciders gives each workflow its own OPA decider built from the
// policy packs compiled into the spec, so one recipe's packs never loosen
// another's. Workflows whose packs do not define turgon.writeback, and
// requests from no recipe, use the fallback decider.
func recipeDeciders(ctx context.Context, spec *compiler.RuntimeSpec, fallback policy.Decider) (policy.Decider, error) {
	packs := map[string]opa.Module{}
	for _, p := range spec.Spec.Policies {
		packs[p.Name] = opa.Module{Name: p.Name, Source: p.Rego}
	}
	byRecipe := map[string]policy.Decider{}
	for _, wf := range spec.Spec.Workflows {
		var mods []opa.Module
		for _, name := range wf.Policies {
			m, ok := packs[name]
			if !ok {
				return nil, fmt.Errorf("workflow %s: policy pack %s is not in the spec", wf.Name, name)
			}
			mods = append(mods, m)
		}
		if !opa.DefinesWriteback(mods) {
			continue
		}
		d, err := opa.New(ctx, mods)
		if err != nil {
			return nil, fmt.Errorf("workflow %s: policies: %w", wf.Name, err)
		}
		byRecipe[wf.Name] = d
	}
	return policy.DeciderFunc(func(ctx context.Context, in policy.Input) (policy.Decision, error) {
		if d, ok := byRecipe[in.Recipe]; ok {
			return d.Decide(ctx, in)
		}
		return fallback.Decide(ctx, in)
	}), nil
}
