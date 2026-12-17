package console

import (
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
