# TurgonChangeCaptureRetainingWAL

**Severity:** warning. A change capture slot holds the source database's log.

## What it means

A Postgres change capture slot keeps more than `cdcRetainedWALMiB` (4096 MiB) of write-ahead
log on the source database.

## Impact

The source database's disk fills unless the slot advances. `max_slot_wal_keep_size` bounds it,
at the cost of losing events.

## Investigate

1. Is the worker that reads the slot running and starting runs? See `turgon_events_total` and the
   worker's log.
2. Is the slot still used? A removed integration leaves its slot behind.

## What to do

- **Fix or restart the worker.** The slot advances as events are dispatched.
- **Drop a slot no longer used:** `SELECT pg_drop_replication_slot('<slot>')` on the source.
