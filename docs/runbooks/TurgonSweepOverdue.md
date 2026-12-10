# TurgonSweepOverdue

**Severity:** warning. A sweep has not finished a round in several periods.

## What it means

No round of the sweep has finished in `sweepOverdueRounds` (3) of its periods (`every`).

## Impact

Deletions that only the sweep finds are noticed late.

## Investigate

1. `turgon sweeps`: is it in a round, failing, or not running at all?
2. Rounds are paced at 10 batches a pass, so many linked records take several passes. Is the
   number of links larger than a period allows?
   `turgon_sweep_records_total{kind="asked"}` shows how many are asked about.
3. If no passes happen at all, the worker's dispatcher is stopped: check the pods.

## What to do

- **Failing passes:** see [TurgonSweepFailing](TurgonSweepFailing.md).
- **Too many records for the period:** lengthen `every`, or raise the batch where the API allows.
- **A stopped worker:** restart it. The sweep's state is in Turgon's database.
