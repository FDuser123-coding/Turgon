package console

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"

	"github.com/fduser123-coding/turgon/pkg/engine"
)

// Undo is one write a failed run undid, or tried to (its compensation).
type Undo struct {
	Target       string `json:"target"`
	Operation    string `json:"operation"`
	Compensation string `json:"compensation"`
	Key          string `json:"key,omitempty"`
	// Status is undone, skipped (the record was there before the write,
	// so nothing of the run's was undone), failed (the write stands: a
	// person must act) or running.
	Status string    `json:"status"`
	Error  string    `json:"error,omitempty"`
	At     time.Time `json:"at"`
}

// UndoneRun is a run that undid writes because a later step failed.
type UndoneRun struct {
	RunSummary
	Failure     string `json:"failure,omitempty"`
	FailureType string `json:"failureType,omitempty"`
	Undos       []Undo `json:"undos"`
}

// preexisting reports a write result whose record was found rather than
// made (rest's turgonPreexisting): its undo does nothing.
func preexisting(result json.RawMessage) bool {
	var r struct {
		P bool `json:"turgonPreexisting"`
	}
	return json.Unmarshal(result, &r) == nil && r.P
}

// undos reads a closed run's compensations from its history.
func (t TemporalRuns) undos(ctx context.Context, id, runID string) []Undo {
	var events []*historypb.HistoryEvent
	it := t.Client.GetWorkflowHistory(ctx, id, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			break
		}
		events = append(events, ev)
	}
	return undosFrom(events)
}

// undosFrom finds the Compensate activities in a history and how each
// ended.
func undosFrom(events []*historypb.HistoryEvent) []Undo {
	dc := engine.DataConverter()
	var out []Undo
	index := map[int64]int{} // scheduled event ID -> out index
	for _, ev := range events {
		at := ev.GetEventTime().AsTime()
		if a := ev.GetActivityTaskScheduledEventAttributes(); a != nil && a.GetActivityType().GetName() == "Compensate" {
			var in engine.CompensateInput
			u := Undo{Status: "running", At: at}
			if dc.FromPayloads(a.GetInput(), &in) == nil {
				u.Target, u.Operation, u.Compensation, u.Key = in.Request.Target, in.Request.Operation, in.Request.Compensation, in.Request.IdempotencyKey
				if preexisting(in.Result) {
					u.Status = "skipped"
				}
			}
			index[ev.GetEventId()] = len(out)
			out = append(out, u)
			continue
		}
		if a := ev.GetActivityTaskCompletedEventAttributes(); a != nil {
			if i, ok := index[a.GetScheduledEventId()]; ok {
				if out[i].Status == "running" {
					out[i].Status = "undone"
				}
				out[i].At = at
			}
		}
		if a := ev.GetActivityTaskFailedEventAttributes(); a != nil {
			if i, ok := index[a.GetScheduledEventId()]; ok {
				_, msg := describeFailure(engine.FailureConverter().FailureToError(a.GetFailure()))
				out[i].Status, out[i].Error, out[i].At = "failed", msg, at
			}
		}
		if a := ev.GetActivityTaskTimedOutEventAttributes(); a != nil {
			if i, ok := index[a.GetScheduledEventId()]; ok {
				out[i].Status, out[i].Error, out[i].At = "failed", "the undo timed out", at
			}
		}
	}
	return out
}

// undoneRuns are the recent runs that undid writes: failed runs whose
// detail lists undos, newest first.
func undoneRuns(ctx context.Context, runs Runs, limit int) ([]UndoneRun, error) {
	list, err := runs.List(ctx, 300)
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Started.After(list[j].Started) })
	var out []UndoneRun
	looked := 0
	for _, r := range list {
		if r.Status != "failed" && r.Status != "terminated" && r.Status != "timed_out" {
			continue
		}
		if looked++; looked > 100 || len(out) >= limit {
			break
		}
		d, err := runs.Get(ctx, r.ID)
		if err != nil || len(d.Undos) == 0 {
			continue
		}
		out = append(out, UndoneRun{RunSummary: d.RunSummary, Failure: d.Failure, FailureType: d.FailureType, Undos: d.Undos})
	}
	return out, nil
}

func (s *Server) listUndos(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 100 {
		limit = n
	}
	out, err := undoneRuns(r.Context(), s.cfg.Runs, limit)
	if err != nil {
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
		return
	}
	if out == nil {
		out = []UndoneRun{}
	}
	writeJSON(w, http.StatusOK, out)
}
