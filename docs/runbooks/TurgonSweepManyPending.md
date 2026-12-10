# TurgonSweepManyPending

**Severity:** warning. A sweep found many linked records gone at once.

## What it means

A sweep found more than `sweepPending` (50) linked records gone in one round. If the next round
still finds them gone, each starts its deletion recipe, and the shop's notes say so.

## Impact

If the records were not really deleted (the source stopped answering them), customers' orders
would be noted as deleted or cancelled by mistake.

## Investigate

1. `turgon sweeps` shows how many are pending. Pick a few of their IDs from the worker's log or
   `turgon_swept` and look them up in the source system.
2. If they exist, the source stopped answering them. Look for:
   - a permission change for the integration user;
   - a filter or company change in the connection;
   - an API version change.

## What to do

- **Real deletions** (a clean-up in the ERP): nothing to do. They are noted at the next round.
- **Not real:** stop the deletion recipe's worker before the next round (scale it to 0, or remove
  the Integration), fix the access, then let a round run.
  - A record found there again is no longer pending.
  - Pending records are only started if the next round still finds them gone.
