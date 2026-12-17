package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/fduser123-coding/turgon/pkg/writeguard"
)

// Undoing a write again runs its compensation, with the run's own input,
// and then removes its link; an undo that fails again leaves the link,
// as the write still stands.
func TestUndoWorkflow(t *testing.T) {
	in := UndoInput{
		Compensate: CompensateInput{Request: writeguard.Request{Target: "erp-db", Operation: "create-sales-order", Compensation: "cancel-sales-order", IdempotencyKey: "006A"}, Result: json.RawMessage(`{"id":9}`)},
		Link:       &LinkInput{System: "erp-db", Result: json.RawMessage(`{"id":9}`)},
	}
	for name, c := range map[string]struct {
		undo    error
		unlinks int
	}{
		"undone":       {nil, 1},
		"failed again": {temporal.NewNonRetryableApplicationError("order 9 is shipped", ErrTypeRejected, nil), 0},
	} {
		t.Run(name, func(t *testing.T) {
			var s testsuite.WorkflowTestSuite
			env := s.NewTestWorkflowEnvironment()
			acts := &Activities{}
			Register(env, acts)
			var got CompensateInput
			env.OnActivity(acts.Compensate, mock.Anything, mock.Anything).Return(func(_ context.Context, ci CompensateInput) error {
				got = ci
				return c.undo
			})
			unlinks := 0
			env.OnActivity(acts.UnlinkWrite, mock.Anything, mock.Anything).Return(func(context.Context, LinkInput) error {
				unlinks++
				return nil
			})
			env.ExecuteWorkflow(UndoWorkflowName, in)
			err := env.GetWorkflowError()
			if (c.undo == nil) != (err == nil) || (err != nil && !strings.Contains(err.Error(), "shipped")) {
				t.Fatalf("err = %v", err)
			}
			if got.Request.IdempotencyKey != "006A" || got.Request.Compensation != "cancel-sales-order" || unlinks != c.unlinks {
				t.Fatalf("compensated %+v, unlinked %d", got, unlinks)
			}
		})
	}
}
