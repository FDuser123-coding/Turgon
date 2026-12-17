package console

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/engine"
	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

func compensateScheduled(t *testing.T, id int64, req writeguard.Request, result string) *historypb.HistoryEvent {
	t.Helper()
	in, err := engine.DataConverter().ToPayloads(engine.CompensateInput{Request: req, Result: json.RawMessage(result)})
	if err != nil {
		t.Fatal(err)
	}
	return &historypb.HistoryEvent{EventId: id, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{ActivityType: &commonpb.ActivityType{Name: "Compensate"}, Input: in},
	}}
}

func TestUndosFromHistory(t *testing.T) {
	m3 := writeguard.Request{Target: "infor-m3", Operation: "create-sales-order", Compensation: "delete-sales-order", IdempotencyKey: "006A"}
	sf := writeguard.Request{Target: "salesforce-prod", Operation: "upsert-customer", Compensation: "restore-customer", IdempotencyKey: "C1"}
	m3c := writeguard.Request{Target: "infor-m3", Operation: "create-customer", Compensation: "block-customer", IdempotencyKey: "C2"}
	failure := engine.FailureConverter().ErrorToFailure(temporal.NewApplicationError("order 1000000002 is delivered and cannot be deleted", "TurgonRejected"))
	events := []*historypb.HistoryEvent{
		compensateScheduled(t, 10, m3, `{"orderNumber":"1000000002"}`),
		{EventId: 12, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{
			ActivityTaskFailedEventAttributes: &historypb.ActivityTaskFailedEventAttributes{ScheduledEventId: 10, Failure: failure}}},
		compensateScheduled(t, 13, sf, `{"id":"001A"}`),
		{EventId: 15, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
			ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 13}}},
		compensateScheduled(t, 16, m3c, `{"CUNO":"C2","turgonPreexisting":true}`),
		{EventId: 18, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
			ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 16}}},
	}
	got := undosFrom(events)
	if len(got) != 3 {
		t.Fatalf("undos %+v", got)
	}
	if got[0].Status != "failed" || got[0].Compensation != "delete-sales-order" || !strings.Contains(got[0].Error, "delivered") {
		t.Errorf("failed undo %+v", got[0])
	}
	if got[1].Status != "undone" || got[1].Target != "salesforce-prod" || got[1].Key != "C1" {
		t.Errorf("undone %+v", got[1])
	}
	if got[2].Status != "skipped" {
		t.Errorf("a pre-existing record's undo %+v", got[2])
	}
}

type undoRuns struct{ fakeRuns }

func (u *undoRuns) List(context.Context, int) ([]RunSummary, error) {
	now := time.Now()
	return []RunSummary{
		{ID: "sf-to-m3/1", Workflow: "sf-to-m3", Status: "failed", Started: now.Add(-time.Hour)},
		{ID: "sf-to-m3/2", Workflow: "sf-to-m3", Status: "failed", Started: now},
		{ID: "sf-to-m3/3", Workflow: "sf-to-m3", Status: "completed", Started: now},
	}, nil
}

func (u *undoRuns) Get(_ context.Context, id string) (RunDetail, error) {
	d := RunDetail{RunSummary: RunSummary{ID: id, Workflow: "sf-to-m3", Status: "failed"}, Failure: "write-back refused"}
	if id == "sf-to-m3/2" {
		d.Undos = []Undo{{Target: "infor-m3", Operation: "create-sales-order", Compensation: "delete-sales-order", Status: "undone"}}
	}
	return d, nil
}

// /api/undos lists the failed runs that undid writes, and only those.
func TestListUndos(t *testing.T) {
	s := New(Config{Runs: &undoRuns{}, Auth: proxyAuth()})
	rec := do(t, s, http.MethodGet, "/api/undos", "", map[string]string{"X-Auth-Request-Email": "ops@acme.it"})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out []UndoneRun
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out) != 1 || out[0].ID != "sf-to-m3/2" || out[0].Undos[0].Status != "undone" || out[0].Failure != "write-back refused" {
		t.Fatalf("%s", rec.Body)
	}
}

// A run terminated while it undid a write leaves that undo without an end:
// it is a write not undone, not one still being undone. A write whose undo
// failed is linked again, and undoing it later must remove that link.
func TestUndosOfARunEndedMidUndo(t *testing.T) {
	m3 := writeguard.Request{Target: "infor-m3", Operation: "create-sales-order", Compensation: "delete-sales-order", IdempotencyKey: "006A"}
	sf := writeguard.Request{Target: "salesforce-prod", Operation: "upsert-customer", Compensation: "restore-customer", IdempotencyKey: "C1"}
	failure := engine.FailureConverter().ErrorToFailure(temporal.NewApplicationError("delivered", "TurgonRejected"))
	link, err := engine.DataConverter().ToPayloads(engine.LinkInput{System: "infor-m3", Result: json.RawMessage(`{"ORNO":"1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	events := []*historypb.HistoryEvent{
		compensateScheduled(t, 10, m3, `{"ORNO":"1"}`),
		{EventId: 12, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{
			ActivityTaskFailedEventAttributes: &historypb.ActivityTaskFailedEventAttributes{ScheduledEventId: 10, Failure: failure}}},
		{EventId: 13, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
			ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{ActivityType: &commonpb.ActivityType{Name: "LinkWrite"}, Input: link}}},
		compensateScheduled(t, 16, sf, `{"id":"001A"}`),
		{EventId: 20, EventTime: timestamppb.Now(), Attributes: &historypb.HistoryEvent_WorkflowExecutionTerminatedEventAttributes{
			WorkflowExecutionTerminatedEventAttributes: &historypb.WorkflowExecutionTerminatedEventAttributes{Reason: "stuck"}}},
	}
	got := undosFrom(events)
	if len(got) != 2 || got[0].input == nil || got[0].input.Link == nil || got[0].input.Link.System != "infor-m3" {
		t.Fatalf("the failed undo's link %+v", got)
	}
	if got[1].Status != "failed" || !strings.Contains(got[1].Error, "ended before") {
		t.Fatalf("the cut-off undo %+v", got[1])
	}
}

type fixRuns struct {
	fakeRuns
	retried []string
}

func (f *fixRuns) Get(_ context.Context, id string) (RunDetail, error) {
	if id != "sf-to-m3/2" {
		return RunDetail{}, ErrNotFound
	}
	return RunDetail{RunSummary: RunSummary{ID: id, RunID: "r1", Workflow: "sf-to-m3", Status: "failed"}, Undos: []Undo{
		{Target: "infor-m3", Operation: "create-sales-order", Compensation: "delete-sales-order", Key: "006A", Status: "failed", Error: "delivered"},
		{Target: "salesforce-prod", Operation: "upsert-customer", Compensation: "restore-customer", Key: "C1", Status: "undone"},
	}}, nil
}

func (f *fixRuns) RetryUndo(_ context.Context, id, key string, _ time.Duration) (Undo, error) {
	f.retried = append(f.retried, id+" "+key)
	return Undo{Key: key, Status: "undone", Retried: true}, nil
}

type memFixes struct{ fixes []UndoFix }

func (m *memFixes) FixUndo(_ context.Context, f UndoFix) (UndoFix, error) {
	for _, g := range m.fixes {
		if g.WorkflowID == f.WorkflowID && g.RunID == f.RunID && g.Key == f.Key {
			return g, nil
		}
	}
	f.At = time.Now()
	m.fixes = append(m.fixes, f)
	return f, nil
}

func (m *memFixes) UndoFixes(_ context.Context, wid, rid string) ([]UndoFix, error) {
	var out []UndoFix
	for _, f := range m.fixes {
		if f.WorkflowID == wid && f.RunID == rid {
			out = append(out, f)
		}
	}
	return out, nil
}

// Operators undo again, or mark fixed by hand, a write a run could not
// undo; each is audited, with the reason, before it happens. Only a write
// still waiting for a person can be acted on.
func TestOperatorsActOnWritesNotUndone(t *testing.T) {
	var log bytes.Buffer
	runs, fixes := &fixRuns{fakeRuns: *newRuns()}, &memFixes{}
	s := New(Config{Runs: runs, Auth: operatorAuth(), Recorder: audit.New(&log), UndoRetry: runs, UndoFixes: fixes})
	retry := `{"id":"sf-to-m3/2","key":"006A","note":"the delivery was reversed"}`
	for name, c := range map[string]struct {
		path, body, groups string
		code               int
	}{
		"viewers are not operators": {"/api/undos/retry", retry, "", http.StatusForbidden},
		"a note is required":        {"/api/undos/retry", strings.Replace(retry, "the delivery was reversed", " ", 1), "turgon-operators", http.StatusBadRequest},
		"an undone write":           {"/api/undos/fixed", strings.Replace(retry, "006A", "C1", 1), "turgon-operators", http.StatusConflict},
		"an unknown run":            {"/api/undos/retry", strings.Replace(retry, "sf-to-m3/2", "sf-to-m3/9", 1), "turgon-operators", http.StatusNotFound},
	} {
		if rec := do(t, s, "POST", c.path, c.body, as("olga@example.com", c.groups)); rec.Code != c.code {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(runs.retried) != 0 || len(fixes.fixes) != 0 || log.Len() != 0 {
		t.Fatalf("refused requests changed state: %v %v\n%s", runs.retried, fixes.fixes, log.String())
	}
	rec := do(t, s, "POST", "/api/undos/retry", retry, as("olga@example.com", "turgon-operators"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"undone"`) || len(runs.retried) != 1 {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(log.String(), "undo.retried") || !strings.Contains(log.String(), "the delivery was reversed") {
		t.Fatalf("audit %s", log.String())
	}
	rec = do(t, s, "POST", "/api/undos/fixed", strings.Replace(retry, "the delivery was reversed", "deleted order 1 in M3 by hand", 1), as("olga@example.com", "turgon-operators"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"fixed"`) {
		t.Fatalf("fixed: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, "GET", "/api/runs/sf-to-m3/2", "", as("vera@example.com", ""))
	if !strings.Contains(rec.Body.String(), `"fixedBy":"olga@example.com"`) || !strings.Contains(rec.Body.String(), "deleted order 1 in M3 by hand") {
		t.Fatalf("run %s", rec.Body)
	}
	// Fixed: nothing left to act on.
	if rec := do(t, s, "POST", "/api/undos/fixed", retry, as("olga@example.com", "turgon-operators")); rec.Code != http.StatusConflict {
		t.Fatalf("fixed twice: %d", rec.Code)
	}
}

// turgon_undos_open counts per recipe the writes still waiting for a
// person.
func TestOpenUndos(t *testing.T) {
	got := openUndos([]UndoneRun{
		{RunSummary: RunSummary{Workflow: "a"}, Undos: []Undo{{Status: "failed"}, {Status: "undone"}, {Status: "fixed"}}},
		{RunSummary: RunSummary{Workflow: "a"}, Undos: []Undo{{Status: "failed"}, {Status: "retrying"}}},
		{RunSummary: RunSummary{Workflow: "b"}, Undos: []Undo{{Status: "skipped"}}},
	})
	if got["a"] != 2 || got["b"] != 0 {
		t.Fatalf("%v", got)
	}
}
