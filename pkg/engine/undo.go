package engine

import (
	"time"

	"go.temporal.io/sdk/workflow"
)

// UndoWorkflowName runs again the undo of one write that a failed run
// could not undo, when an operator asks from the console.
const UndoWorkflowName = "turgon.undo-write"

// UndoInput is a write to undo again: the run's own compensation input and,
// when the write was linked as a cross-reference, its link, removed once
// the record is undone.
type UndoInput struct {
	Compensate CompensateInput `json:"compensate"`
	Link       *LinkInput      `json:"link,omitempty"`
}

// UndoWorkflow undoes one write. The compensation's idempotency key is the
// one the run used, so a target that did undo it on an earlier attempt
// answers as already done rather than undoing twice.
func UndoWorkflow(ctx workflow.Context, in UndoInput) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         activityRetry,
	})
	var a *Activities
	if err := workflow.ExecuteActivity(ctx, a.Compensate, in.Compensate).Get(ctx, nil); err != nil {
		return err
	}
	if in.Link != nil {
		if err := workflow.ExecuteActivity(ctx, a.UnlinkWrite, *in.Link).Get(ctx, nil); err != nil {
			workflow.GetLogger(ctx).Warn("removing the link of a write undone again", "error", err)
		}
	}
	return nil
}
