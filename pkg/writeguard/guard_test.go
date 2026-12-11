package writeguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/policy"
)

// fakeSAP simulates BAPI test-run mode and numbers created documents.
type fakeSAP struct {
	mu        sync.Mutex
	next      int
	docs      map[string]string // doc number -> status
	commits   int
	failOps   map[string]error
	simulated int
	keys      []string // the idempotency keys commits carried
}

func newFakeSAP() *fakeSAP {
	return &fakeSAP{next: 4500000001, docs: map[string]string{}, failOps: map[string]error{}}
}

func (s *fakeSAP) Simulate(_ context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.simulated++
	if op != "create-sales-order" {
		return nil, ErrSimulationUnsupported
	}
	return json.RawMessage(fmt.Sprintf(`{"testrun":true,"input":%s}`, payload)), nil
}

func (s *fakeSAP) Commit(_ context.Context, op, key string, payload json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failOps[op]; err != nil {
		return nil, err
	}
	s.commits++
	s.keys = append(s.keys, key)
	switch op {
	case "create-sales-order", "create-delivery":
		doc := fmt.Sprint(s.next)
		s.next++
		s.docs[doc] = "open"
		return json.RawMessage(fmt.Sprintf(`{"document":%q}`, doc)), nil
	case "cancel-sales-order", "cancel-delivery":
		var r struct{ Document string }
		if err := json.Unmarshal(payload, &r); err != nil {
			return nil, err
		}
		s.docs[r.Document] = "cancelled"
		return json.RawMessage(`{"cancelled":true}`), nil
	}
	return nil, fmt.Errorf("unknown op %s", op)
}

func (s *fakeSAP) Confirm(_ context.Context, _ string, result json.RawMessage) error {
	var r struct{ Document string }
	_ = json.Unmarshal(result, &r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Document != "" && s.docs[r.Document] == "" {
		return errors.New("document not found on read-back")
	}
	return nil
}

type harness struct {
	guard    *Guard
	sap      *fakeSAP
	log      *bytes.Buffer
	approver *recordingApprover
}

type recordingApprover struct {
	mu       sync.Mutex
	decision string
	seen     []ApprovalRequest
}

func (a *recordingApprover) Approve(_ context.Context, req ApprovalRequest) (policy.Approval, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, req)
	return policy.Approval{Status: a.decision, By: "approver@customer"}, nil
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{sap: newFakeSAP(), log: &bytes.Buffer{}, approver: &recordingApprover{decision: policy.ApprovalApproved}}
	g, err := New(Config{
		Targets: map[string]TargetConfig{
			"erp": {Target: h.sap, Limits: v1alpha1.Limits{MaxConcurrentCalls: 4, RequestsPerSecond: 1000}, Metered: true},
		},
		Policy:   policy.WritebackDefault{},
		Approver: h.approver,
		Audit:    audit.New(h.log),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.guard = g
	return h
}

func (h *harness) actions(t *testing.T) []string {
	t.Helper()
	if _, err := audit.Verify(bytes.NewReader(h.log.Bytes())); err != nil {
		t.Fatalf("audit chain broken: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(h.log.String()), "\n") {
		var e audit.Entry
		_ = json.Unmarshal([]byte(line), &e)
		out = append(out, e.Action)
	}
	return out
}

func agentOrder(key string) Request {
	return Request{
		Target: "erp", Operation: "create-sales-order", Tool: "create_sales_order", Risk: v1alpha1.RiskHigh,
		Subject:        policy.Subject{ID: "agent-7", Agent: true, OnBehalfOf: "alice", Roles: []string{policy.RoleOperator}},
		IdempotencyKey: key, Payload: json.RawMessage(`{"customer":"C1","netValue":1200}`),
		Entity: "SalesOrder", Amount: 1200, Simulate: true, Compensation: "cancel-sales-order",
	}
}

// The governed write-back sequence of architecture §8, Figure 4.
func TestGovernedWriteBack(t *testing.T) {
	h := newHarness(t)
	out, err := h.guard.Execute(context.Background(), agentOrder("006Qy00000AbCdE"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != StatusCommitted || !strings.Contains(string(out.Result), "4500000001") {
		t.Fatalf("outcome = %+v", out)
	}
	if len(h.approver.seen) != 1 || !strings.Contains(string(h.approver.seen[0].Preview), `"testrun":true`) {
		t.Fatalf("approver did not see a simulated preview: %+v", h.approver.seen)
	}
	if got := h.guard.Metered()["erp"]; got != 1 {
		t.Errorf("metered = %d, want 1", got)
	}
	want := []string{"policy.decision", "writeback.simulated", "writeback.approval", "policy.decision", "writeback.committed"}
	if got := h.actions(t); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("audit trail = %v, want %v", got, want)
	}
	if !strings.Contains(h.log.String(), `"actor":"agent-7 for alice"`) {
		t.Error("audit does not record the user the agent acted for")
	}
}

func TestRetriesNeverDuplicate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	first, err := h.guard.Execute(ctx, agentOrder("opp-1"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		again, err := h.guard.Execute(ctx, agentOrder("opp-1"))
		if err != nil || again.Status != StatusDuplicate || string(again.Result) != string(first.Result) {
			t.Fatalf("retry %d: %+v %v", i, again, err)
		}
	}
	if h.sap.commits != 1 || len(h.approver.seen) != 1 {
		t.Fatalf("commits=%d approvals=%d, want 1 and 1", h.sap.commits, len(h.approver.seen))
	}
}

func TestConcurrentRetriesCommitOnce(t *testing.T) {
	h := newHarness(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = h.guard.Execute(context.Background(), agentOrder("opp-race"))
		}()
	}
	wg.Wait()
	if h.sap.commits != 1 {
		t.Fatalf("commits = %d, want 1", h.sap.commits)
	}
}

func TestRejectedApprovalDoesNotWrite(t *testing.T) {
	h := newHarness(t)
	h.approver.decision = policy.ApprovalRejected
	out, err := h.guard.Execute(context.Background(), agentOrder("opp-2"))
	if !errors.Is(err, ErrRejected) || out.Status != StatusRejected || h.sap.commits != 0 {
		t.Fatalf("out=%+v err=%v commits=%d", out, err, h.sap.commits)
	}
	// Rejection releases the key so a corrected request can be resubmitted.
	h.approver.decision = policy.ApprovalApproved
	if out, err := h.guard.Execute(context.Background(), agentOrder("opp-2")); err != nil || out.Status != StatusCommitted {
		t.Fatalf("resubmission: %+v %v", out, err)
	}
}

func TestPolicyDeniesWithoutRole(t *testing.T) {
	h := newHarness(t)
	req := agentOrder("x")
	req.Risk = v1alpha1.RiskLow
	req.Subject.Roles = nil
	out, err := h.guard.Execute(context.Background(), req)
	if !errors.Is(err, ErrDenied) || out.Status != StatusDenied || h.sap.commits != 0 || h.sap.simulated != 0 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

func TestSagaCompensatesOnFailure(t *testing.T) {
	h := newHarness(t)
	h.sap.failOps["create-delivery"] = errors.New("BAPI returned E: plant blocked")
	ctx := context.Background()
	saga := h.guard.NewSaga("opp-3")

	order, err := saga.Write(ctx, agentOrder("opp-3"))
	if err != nil {
		t.Fatal(err)
	}
	delivery := agentOrder("opp-3")
	delivery.Operation, delivery.Compensation, delivery.Risk = "create-delivery", "cancel-delivery", v1alpha1.RiskLow
	if _, err := saga.Write(ctx, delivery); err == nil {
		t.Fatal("expected the delivery step to fail")
	}
	var r struct{ Document string }
	_ = json.Unmarshal(order.Result, &r)
	if h.sap.docs[r.Document] != "cancelled" {
		t.Fatalf("order %s not compensated: %v", r.Document, h.sap.docs)
	}
	acts := strings.Join(h.actions(t), ",")
	if !strings.Contains(acts, "writeback.failed") || !strings.HasSuffix(acts, "writeback.committed,saga.compensated") {
		t.Fatalf("audit trail = %s", acts)
	}
}

// A run whose saga undid its write and that is retried writes again, as a
// new generation of the key, instead of being answered with the undone
// document as a duplicate; the target sees the new key, so its own
// idempotency does not find the undone one either.
func TestRetryAfterCompensationWritesANewGeneration(t *testing.T) {
	h := newHarness(t)
	h.sap.failOps["create-delivery"] = errors.New("BAPI returned E: plant blocked")
	ctx := context.Background()
	delivery := agentOrder("opp-9")
	delivery.Operation, delivery.Compensation, delivery.Risk = "create-delivery", "cancel-delivery", v1alpha1.RiskLow
	var docs []string
	for attempt := 1; attempt <= 3; attempt++ {
		saga := h.guard.NewSaga("opp-9")
		order, err := saga.Write(ctx, agentOrder("opp-9"))
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if order.Status != StatusCommitted {
			t.Fatalf("attempt %d answered %s, not a new write", attempt, order.Status)
		}
		var r struct{ Document string }
		_ = json.Unmarshal(order.Result, &r)
		docs = append(docs, r.Document)
		if _, err := saga.Write(ctx, delivery); err == nil {
			t.Fatal("expected the delivery step to fail")
		}
		if h.sap.docs[r.Document] != "cancelled" {
			t.Fatalf("attempt %d: order %s not compensated", attempt, r.Document)
		}
	}
	if docs[0] == docs[1] || docs[1] == docs[2] {
		t.Fatalf("documents %v: a retry reused an undone one", docs)
	}
	got := strings.Join(h.sap.keys, ",")
	for _, want := range []string{"opp-9,", "opp-9#compensate", "opp-9~2,", "opp-9~2#compensate", "opp-9~3,", "opp-9~3#compensate"} {
		if !strings.Contains(got+",", want) {
			t.Fatalf("keys %s lack %s", got, want)
		}
	}
	// Without a compensation, a committed write is still a duplicate.
	again, err := h.guard.Execute(ctx, agentOrder("opp-9"))
	if err != nil || again.Status != StatusCommitted {
		t.Fatalf("a fourth attempt after three undos: %s, %v", again.Status, err)
	}
	dup, err := h.guard.Execute(ctx, agentOrder("opp-9"))
	if err != nil || dup.Status != StatusDuplicate {
		t.Fatalf("a repeat of a write that stands: %s, %v", dup.Status, err)
	}
}

func TestSagaRequiresCompensation(t *testing.T) {
	h := newHarness(t)
	req := agentOrder("opp-4")
	req.Compensation = ""
	if _, err := h.guard.NewSaga("s").Write(context.Background(), req); err == nil {
		t.Fatal("saga accepted a step without an undo action")
	}
}

func TestCircuitBreakerOpensAndRecovers(t *testing.T) {
	now := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	sap := newFakeSAP()
	sap.failOps["create-sales-order"] = errors.New("RFC connection reset")
	g, err := New(Config{
		Targets: map[string]TargetConfig{"erp": {Target: sap, Limits: v1alpha1.Limits{MaxConcurrentCalls: 1, RequestsPerSecond: 1e6}}},
		Policy:  policy.WritebackDefault{},
		Approver: ApproverFunc(func(context.Context, ApprovalRequest) (policy.Approval, error) {
			return policy.Approval{Status: policy.ApprovalApproved}, nil
		}),
		Audit:   audit.New(&bytes.Buffer{}),
		Breaker: BreakerConfig{Failures: 3, Cooldown: time.Minute},
		Now:     clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := g.Execute(ctx, agentOrder(fmt.Sprint("k", i))); errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("circuit opened early at attempt %d", i)
		}
	}
	if _, err := g.Execute(ctx, agentOrder("k3")); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("err = %v, want ErrCircuitOpen", err)
	}
	now = now.Add(time.Minute)
	delete(sap.failOps, "create-sales-order")
	if out, err := g.Execute(ctx, agentOrder("k4")); err != nil || out.Status != StatusCommitted {
		t.Fatalf("trial request after cooldown: %+v %v", out, err)
	}
}

func TestGovernorHoldsDeclaredRate(t *testing.T) {
	g := newGovernor(20, 2, time.Now)
	start := time.Now()
	for i := 0; i < 30; i++ { // 20 burst + 10 at 20/s ≈ 0.5s
		release, err := g.acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if elapsed := time.Since(start); elapsed < 400*time.Millisecond {
		t.Fatalf("30 requests at 20/s took %v", elapsed)
	}
}

func TestGovernorHonoursContext(t *testing.T) {
	g := newGovernor(1, 1, time.Now)
	release, _ := g.acquire(context.Background())
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := g.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

// A write whose amount the target's dry run does not confirm (the ERP
// priced it differently) waits for a person, with both amounts as the
// reason, even when policy alone would let it through.
func TestDryRunAmountMustMatch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	req := Request{
		Target: "erp", Operation: "create-sales-order", Tool: "create_sales_order", Risk: v1alpha1.RiskLow,
		Subject: policy.Subject{ID: "turgon/recipe/r", Roles: []string{policy.RoleOperator}}, IdempotencyKey: "k1",
		Payload: json.RawMessage(`{"customer":"C1","netValue":"1200.00"}`), Entity: "SalesOrder", Amount: 1200, Simulate: true,
		Compensation: "cancel-sales-order", CheckAmount: &AmountCheck{Preview: "input.netValue"},
	}
	p, err := h.guard.Prepare(ctx, req)
	if err != nil || p.NeedsApproval || p.AmountMismatch != "" {
		t.Fatalf("agreeing amounts: %+v %v", p, err)
	}

	req.Amount = 1000
	p, err = h.guard.Prepare(ctx, req)
	want := "the target's dry run shows 1200.00 at input.netValue, the source 1000.00"
	if err != nil || !p.NeedsApproval || p.AmountMismatch != want || p.Decision.Reasons[len(p.Decision.Reasons)-1] != want {
		t.Fatalf("differing amounts: %+v %v", p, err)
	}
	if a := h.actions(t); a[len(a)-1] != "writeback.amount-mismatch" {
		t.Fatalf("audit: %v", a)
	}

	req.CheckAmount.Tolerance = 0.25
	if p, _ := h.guard.Prepare(ctx, req); p.NeedsApproval {
		t.Fatalf("within tolerance: %+v", p)
	}
	req.CheckAmount = &AmountCheck{Preview: "input.total"}
	if p, _ := h.guard.Prepare(ctx, req); !p.NeedsApproval || !strings.Contains(p.AmountMismatch, "shows no amount at input.total") {
		t.Fatalf("no amount in the dry run: %+v", p)
	}
	// A target that cannot dry-run cannot confirm the amount either.
	req.Operation, req.CheckAmount = "cancel-sales-order", &AmountCheck{Preview: "input.netValue"}
	if p, _ := h.guard.Prepare(ctx, req); !p.NeedsApproval || !strings.Contains(p.AmountMismatch, "gave no dry run") {
		t.Fatalf("no dry run: %+v", p)
	}
}

func TestMemoryLedgerKeepsOneRequestPerWrite(t *testing.T) {
	s := NewMemoryStore()
	soon := time.Now().Add(time.Hour)
	if h, _ := s.OpenApproval("k", "a", soon); h != "" {
		t.Fatalf("first: %q", h)
	}
	if h, _ := s.OpenApproval("k", "a", soon); h != "" {
		t.Fatalf("the holder again: %q", h)
	}
	for _, run := range []string{"b", "c", "b"} {
		if h, _ := s.OpenApproval("k", run, soon); h != "a" {
			t.Fatalf("%s: holder %q", run, h)
		}
	}
	if w, _ := s.CloseApproval("k", "c"); w != nil {
		t.Fatalf("a waiter closing: %v", w)
	}
	if w, _ := s.CloseApproval("k", "a"); len(w) != 1 || w[0] != "b" {
		t.Fatalf("waiters %v", w)
	}
	if h, _ := s.OpenApproval("k", "b", soon); h != "" {
		t.Fatalf("after close: %q", h)
	}
	// A request past its time is taken over, with its waiters.
	_, _ = s.OpenApproval("x", "old", time.Now().Add(-time.Second))
	_, _ = s.OpenApproval("y", "old", time.Now().Add(-time.Second))
	if h, _ := s.OpenApproval("x", "new", soon); h != "" {
		t.Fatalf("expired: %q", h)
	}
}

// flakyAudit fails once on an action, then records.
type flakyAudit struct {
	inner  audit.Recorder
	action string
	failed bool
}

func (f *flakyAudit) Record(actor, action string, data any) (audit.Entry, error) {
	if action == f.action && !f.failed {
		f.failed = true
		return audit.Entry{}, errors.New("audit db down")
	}
	return f.inner.Record(actor, action, data)
}

// A write that landed while its audit record failed is never written
// again: the retry records it late instead.
func TestAuditFailureAfterCommitDoesNotWriteTwice(t *testing.T) {
	sap := newFakeSAP()
	var log bytes.Buffer
	g, err := New(Config{
		Targets: map[string]TargetConfig{"erp": {Target: sap, Limits: v1alpha1.Limits{MaxConcurrentCalls: 1, RequestsPerSecond: 1000}}},
		Policy:  policy.WritebackDefault{},
		Approver: ApproverFunc(func(context.Context, ApprovalRequest) (policy.Approval, error) {
			return policy.Approval{Status: policy.ApprovalApproved}, nil
		}),
		Audit: &flakyAudit{inner: audit.New(&log), action: "writeback.committed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := g.Execute(ctx, agentOrder("k1")); err == nil || !strings.Contains(err.Error(), "audit db down") {
		t.Fatalf("first attempt: %v", err)
	}
	out, err := g.Execute(ctx, agentOrder("k1"))
	if err != nil || out.Status != StatusCommitted || out.Unaudited {
		t.Fatalf("retry: %+v %v", out, err)
	}
	if sap.commits != 1 {
		t.Fatalf("the target got %d commits", sap.commits)
	}
	if !strings.Contains(log.String(), `"late":true`) {
		t.Fatalf("the late audit record is missing: %s", log.String())
	}
	// Once recorded, a further retry is an ordinary duplicate.
	if out, err := g.Execute(ctx, agentOrder("k1")); err != nil || out.Status != StatusDuplicate || sap.commits != 1 {
		t.Fatalf("third: %+v %v", out, err)
	}
}

// A half-open breaker's trial that never reaches the target (its context
// ended waiting for the governor) does not leave the breaker open for good.
func TestBreakerTrialThatNeverRunsDoesNotJamIt(t *testing.T) {
	now := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	sap := newFakeSAP()
	sap.failOps["create-sales-order"] = errors.New("RFC connection reset")
	g, err := New(Config{
		Targets: map[string]TargetConfig{"erp": {Target: sap, Limits: v1alpha1.Limits{MaxConcurrentCalls: 1, RequestsPerSecond: 1e6}}},
		Policy:  policy.WritebackDefault{},
		Approver: ApproverFunc(func(context.Context, ApprovalRequest) (policy.Approval, error) {
			return policy.Approval{Status: policy.ApprovalApproved}, nil
		}),
		Audit:   audit.New(&bytes.Buffer{}),
		Breaker: BreakerConfig{Failures: 1, Cooldown: time.Minute},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _ = g.Execute(ctx, agentOrder("a"))
	now = now.Add(time.Minute)
	delete(sap.failOps, "create-sales-order")
	// The only slot is taken: the trial's context ends before it gets one.
	release, _ := g.targets["erp"].gov.acquire(ctx)
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, _ = g.Commit(short, agentOrder("b"), &policy.Approval{Status: policy.ApprovalApproved, By: "ops"})
	cancel()
	release()
	now = now.Add(time.Hour)
	if out, err := g.Execute(ctx, agentOrder("c")); err != nil || out.Status != StatusCommitted {
		t.Fatalf("the breaker stayed open: %+v %v", out, err)
	}
}
