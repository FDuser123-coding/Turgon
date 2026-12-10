# TurgonRunsFailing

**Severity:** warning. Many of a workflow's runs fail.

## What it means

More than `runFailureRatio` (5%) of a workflow's runs failed in the last hour, and at least 3
did.

## Impact

The events of the failed runs did not reach their targets. Sagas undid what they had written,
so nothing is half done, but the work is not done either.

## Investigate

1. Group the failures by reason:
   `sum by (reason) (increase(turgon_runs_finished_total{workflow="<workflow>",outcome="failed"}[1h]))`.
2. List them: `turgon runs` (or the console's Runs page, filtered to the workflow), then open one.
   The run's failure says which step failed and what the system answered.
3. By reason:
   - `TurgonInvalid`: the target refused the data (a validation error, a blocked customer, a
     missing item). The message is the target's own.
   - `TurgonUnresolved`: see [TurgonRecordsWaitForSteward](TurgonRecordsWaitForSteward.md).
   - `TurgonDenied`: a policy refused the write. The audit log has the decision.
   - Timeouts and connection errors: run `turgon check -s <spec>` for the connection.

## What to do

- **A data problem in one system:** fix it there (unblock the customer, create the item), then
  `turgon retry <run>` or Retry in the console. Retries are audited with their reason.
- **A changed API or credentials:** fix the connection or the secret, `turgon check`, then retry
  the failed runs.
- **A mapping that no longer fits the data:** fix the mapping, recompile, deploy, retry.
