# TurgonSweepFailing

**Severity:** warning. A sweep fails every pass.

## What it means

A sweep, which looks up the linked records for deletions its source cannot always report, has
failed every pass for `sweepFailingMinutes` (60).

## Impact

Deletions the source does not report go unnoticed meanwhile. They are found once the sweep
works again, from where it stopped.

## Investigate

1. `turgon sweeps`, or the console's Runs page (the Sweeps section), shows the last error and
   when the sweep retries. It retries every 10 minutes.
2. Typical errors:
   - The source refuses the query: permissions, or a changed API.
   - An answer with more pages than the sweep reads: lower the sweep's `batch`.
   - A rate limit.

## What to do

- **Fix the connection or the permissions** (`turgon check -s <spec>`). The next pass carries
  on.
- **For a paged answer,** lower `sweep.batch` (or the `sap-odata` sweep's `batch`) to fit one
  page, recompile and deploy.
