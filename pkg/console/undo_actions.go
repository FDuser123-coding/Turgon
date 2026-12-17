package console

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/fduser123-coding/turgon/pkg/engine"
	"github.com/fduser123-coding/turgon/pkg/metrics"
)

// UndoFix is a write a run could not undo that an operator fixed by hand.
type UndoFix struct {
	WorkflowID, RunID, Key, By, Note string
	At                               time.Time
}

// UndoFixes keeps the writes operators fixed by hand.
type UndoFixes interface {
	// FixUndo records a fix; the first one stands and is returned.
	FixUndo(ctx context.Context, f UndoFix) (UndoFix, error)
	UndoFixes(ctx context.Context, workflowID, runID string) ([]UndoFix, error)
}

// UndoRetrier undoes again a write a run could not undo.
type UndoRetrier interface {
	// RetryUndo starts undoing the write of run id with this key again,
	// waits up to wait for it, and returns the undo as it then stands.
	RetryUndo(ctx context.Context, id, key string, wait time.Duration) (Undo, error)
}

// ErrNotUndoable is returned for a write that is not waiting for a person:
// unknown, undone, or being undone.
var ErrNotUndoable = errors.New("no write with this key is waiting to be undone in this run")

// undoID is the workflow that undoes a run's write again: one per run and
// write, so asking twice while it runs starts it once.
func undoID(id, runID, key string) string {
	return "undo/" + id + "/" + runID + "/" + key
}

// followUndos says how the undos run again from the console went.
func (t TemporalRuns) followUndos(ctx context.Context, id, runID string, undos []Undo) {
	for i := range undos {
		u := &undos[i]
		if u.Status != "failed" || u.Key == "" {
			continue
		}
		desc, err := t.Client.DescribeWorkflowExecution(ctx, undoID(id, runID, u.Key), "")
		if err != nil {
			continue
		}
		u.Retried = true
		info := desc.GetWorkflowExecutionInfo()
		switch info.GetStatus() {
		case enums.WORKFLOW_EXECUTION_STATUS_RUNNING:
			u.Status = "retrying"
		case enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
			u.Status, u.Error = "undone", ""
			if ct := info.GetCloseTime(); ct != nil {
				u.At = ct.AsTime()
			}
		default:
			if msg := t.undoFailure(ctx, undoID(id, runID, u.Key)); msg != "" {
				u.Error = msg
			}
			if ct := info.GetCloseTime(); ct != nil {
				u.At = ct.AsTime()
			}
		}
	}
}

// undoFailure is why an undo run again failed.
func (t TemporalRuns) undoFailure(ctx context.Context, wid string) string {
	it := t.Client.GetWorkflowHistory(ctx, wid, "", false, enums.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			return ""
		}
		if a := ev.GetWorkflowExecutionFailedEventAttributes(); a != nil {
			_, msg := describeFailure(engine.FailureConverter().FailureToError(a.GetFailure()))
			return msg
		}
		if ev.GetWorkflowExecutionTimedOutEventAttributes() != nil {
			return "the undo timed out"
		}
		if ev.GetWorkflowExecutionTerminatedEventAttributes() != nil {
			return "the undo was terminated"
		}
	}
	return ""
}

// RetryUndo implements UndoRetrier on Temporal. The undo runs on the run's
// own task queue, where the workers have its connectors.
func (t TemporalRuns) RetryUndo(ctx context.Context, id, key string, wait time.Duration) (Undo, error) {
	desc, err := t.Client.DescribeWorkflowExecution(ctx, id, "")
	if err != nil {
		var nf *serviceerror.NotFound
		if errors.As(err, &nf) {
			return Undo{}, ErrNotFound
		}
		return Undo{}, err
	}
	info := desc.GetWorkflowExecutionInfo()
	runID := info.GetExecution().GetRunId()
	undos := t.undos(ctx, id, runID)
	t.followUndos(ctx, id, runID, undos)
	var u *Undo
	for i := range undos {
		if undos[i].Key == key && undos[i].Status == "failed" {
			u = &undos[i]
		}
	}
	if u == nil || u.input == nil {
		return Undo{}, ErrNotUndoable
	}
	run, err := t.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                       undoID(id, runID, key),
		TaskQueue:                info.GetTaskQueue(),
		WorkflowIDReusePolicy:    enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
		WorkflowIDConflictPolicy: enums.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		// The activity retries on its own; a run that cannot finish in
		// this time leaves the write for a person again.
		WorkflowExecutionTimeout: 15 * time.Minute,
	}, engine.UndoWorkflowName, *u.input)
	if err != nil {
		var done *serviceerror.WorkflowExecutionAlreadyStarted
		if !errors.As(err, &done) {
			return Undo{}, err
		}
	}
	out := *u
	out.input = nil
	out.Retried = true
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if run == nil {
		run = t.Client.GetWorkflow(ctx, undoID(id, runID, key), "")
	}
	switch err := run.Get(wctx, nil); {
	case err == nil:
		out.Status, out.Error, out.At = "undone", "", time.Now()
	case wctx.Err() != nil && ctx.Err() == nil:
		out.Status = "retrying"
	default:
		_, out.Error = describeFailure(err)
		out.At = time.Now()
	}
	return out, nil
}

// withFixes marks the writes operators fixed by hand.
func (s *Server) withFixes(ctx context.Context, id, runID string, undos []Undo) {
	if s.cfg.UndoFixes == nil || len(undos) == 0 {
		return
	}
	fixes, err := s.cfg.UndoFixes.UndoFixes(ctx, id, runID)
	if err != nil {
		return
	}
	for _, f := range fixes {
		for i := range undos {
			u := &undos[i]
			if u.Key == f.Key && u.Status == "failed" {
				u.Status, u.FixedBy, u.Note, u.At = "fixed", f.By, f.Note, f.At
			}
		}
	}
}

// UndoAction is an operator's request about a write a run could not undo.
type UndoAction struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Note string `json:"note"`
}

func (s *Server) undoAction(w http.ResponseWriter, r *http.Request) (UndoAction, User, RunDetail, *Undo, bool) {
	user := userFrom(r)
	if !user.Has(RoleOperator) {
		writeError(w, http.StatusForbidden, "you are not an operator")
		return UndoAction{}, user, RunDetail{}, nil, false
	}
	if s.cfg.Recorder == nil {
		writeError(w, http.StatusServiceUnavailable, "acting on undos needs Turgon's state database for the audit log; start the console with --database-url")
		return UndoAction{}, user, RunDetail{}, nil, false
	}
	var req UndoAction
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return req, user, RunDetail{}, nil, false
	}
	req.Note = strings.TrimSpace(req.Note)
	if req.ID == "" || req.Key == "" || req.Note == "" || len(req.Note) > 500 {
		writeError(w, http.StatusBadRequest, "id, key and a note (at most 500 characters) are required")
		return req, user, RunDetail{}, nil, false
	}
	d, err := s.cfg.Runs.Get(r.Context(), req.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "run not found")
		return req, user, RunDetail{}, nil, false
	case err != nil:
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
		return req, user, RunDetail{}, nil, false
	}
	s.withFixes(r.Context(), d.ID, d.RunID, d.Undos)
	for i := range d.Undos {
		if d.Undos[i].Key == req.Key && d.Undos[i].Status == "failed" {
			u := d.Undos[i]
			return req, user, d, &u, true
		}
	}
	writeError(w, http.StatusConflict, ErrNotUndoable.Error())
	return req, user, RunDetail{}, nil, false
}

// retryUndo undoes again a write a run could not undo.
func (s *Server) retryUndo(w http.ResponseWriter, r *http.Request) {
	if s.cfg.UndoRetry == nil {
		writeError(w, http.StatusServiceUnavailable, "undoing again needs the workflow engine")
		return
	}
	req, user, _, u, ok := s.undoAction(w, r)
	if !ok {
		return
	}
	// Recorded before the undo, so no undo is ever unaudited.
	data := map[string]any{"runs": []string{req.ID}, "key": req.Key, "target": u.Target, "operation": u.Compensation, "reason": req.Note}
	if _, err := s.record(user.ID, "undo.retried", data); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	out, err := s.cfg.UndoRetry.RetryUndo(r.Context(), req.ID, req.Key, 20*time.Second)
	switch {
	case errors.Is(err, ErrNotUndoable):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		_, _ = s.record(user.ID, "undo.retry-failed", map[string]any{"runs": []string{req.ID}, "key": req.Key, "error": err.Error()})
		writeError(w, http.StatusBadGateway, "workflow engine: "+err.Error())
		return
	}
	if out.Status == "undone" {
		_, _ = s.record(user.ID, "undo.undone", map[string]any{"runs": []string{req.ID}, "key": req.Key})
	}
	writeJSON(w, http.StatusOK, out)
}

// fixUndo records that an operator fixed a write by hand in the system.
func (s *Server) fixUndo(w http.ResponseWriter, r *http.Request) {
	if s.cfg.UndoFixes == nil {
		writeError(w, http.StatusServiceUnavailable, "marking undos fixed needs Turgon's state database; start the console with --database-url")
		return
	}
	req, user, d, u, ok := s.undoAction(w, r)
	if !ok {
		return
	}
	data := map[string]any{"runs": []string{req.ID}, "key": req.Key, "target": u.Target, "operation": u.Operation, "note": req.Note}
	if _, err := s.record(user.ID, "undo.fixed", data); err != nil {
		writeError(w, http.StatusBadGateway, "audit log: "+err.Error())
		return
	}
	f, err := s.cfg.UndoFixes.FixUndo(r.Context(), UndoFix{WorkflowID: req.ID, RunID: d.RunID, Key: req.Key, By: user.ID, Note: req.Note})
	if err != nil {
		writeError(w, http.StatusBadGateway, "state database: "+err.Error())
		return
	}
	out := *u
	out.Status, out.FixedBy, out.Note, out.At = "fixed", f.By, f.Note, f.At
	writeJSON(w, http.StatusOK, out)
}

// openUndos counts, per recipe, the writes recent runs could not undo that
// nobody undid again or fixed by hand yet.
func openUndos(runs []UndoneRun) map[string]int {
	out := map[string]int{}
	for _, r := range runs {
		for _, u := range r.Undos {
			if u.Status == "failed" {
				out[r.Workflow]++
			}
		}
	}
	return out
}

// WatchUndos keeps turgon_undos_open up to date, every period, until ctx
// ends: the alert TurgonUndosOpen fires on it while a write waits for a
// person.
func (s *Server) WatchUndos(ctx context.Context, period time.Duration) {
	seen := map[string]bool{}
	for {
		runs, err := s.undoneRuns(ctx, 100)
		if err == nil {
			open := openUndos(runs)
			for wf := range seen {
				if open[wf] == 0 {
					metrics.UndosOpen.WithLabelValues(wf).Set(0)
				}
			}
			for wf, n := range open {
				metrics.UndosOpen.WithLabelValues(wf).Set(float64(n))
				seen[wf] = true
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
		}
	}
}
