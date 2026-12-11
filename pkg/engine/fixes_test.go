package engine

import (
	"context"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/compiler"
	"github.com/fduser123-coding/turgon/pkg/connector"
)

// A commit's retries outlast the idempotency claim's lease (five minutes
// in pgstore): a worker that died mid-commit leaves the write claimed, and
// the run must still be retrying when the lease lets it claim the write.
func TestCommitRetriesOutlastTheClaimLease(t *testing.T) {
	var total, next time.Duration = 0, commitRetry.InitialInterval
	for i := 1; i < int(commitRetry.MaximumAttempts); i++ {
		total += next
		next = time.Duration(float64(next) * commitRetry.BackoffCoefficient)
		if next > commitRetry.MaximumInterval {
			next = commitRetry.MaximumInterval
		}
	}
	if total <= 5*time.Minute+time.Minute {
		t.Fatalf("commit retries span %v, not past the 5 minute lease", total)
	}
}

// newRecorder starts only IDs that never ran, as TemporalStarter.StartNew.
type newRecorder struct {
	recorder
	news int
}

func (r *newRecorder) StartNew(ctx context.Context, id string, in RunInput) error {
	r.news++
	return r.Start(ctx, id, in)
}

// An event read again never restarts a run that already ran (a failed one
// included): the dispatcher starts event runs with StartNew.
func TestEventRunsStartOnlyNew(t *testing.T) {
	ctx := context.Background()
	r := &newRecorder{}
	d := &Dispatcher{Runtime: &Runtime{Spec: &compiler.RuntimeSpec{}}, Cursors: memCursors{}, Starter: r}
	read := func(after int64) ([]connector.Event, error) {
		if after > 0 {
			return nil, nil
		}
		return []connector.Event{ev("a", 1), ev("b", 2)}, nil
	}
	if n, err := d.drain(ctx, compiler.Workflow{Name: "wf"}, "c", read); err != nil || n != 2 || r.news != 2 {
		t.Fatalf("drain: %d %v, StartNew %d times", n, err, r.news)
	}
}
