# TurgonPollingStalled

**Severity:** warning. A source has not been polled successfully.

## What it means

A workflow's source has not been polled successfully for `pollStalledMinutes` (15).

## Impact

New events from that source are not read. They are read later, from the cursor, once polling
works again, unless the source forgets them first: QuickBooks' change data capture keeps 30
days.

## Investigate

1. `increase(turgon_poll_errors_total{workflow="<workflow>"}[15m])`: are polls failing, or not
   happening at all?
2. **Failing:** the worker's log names the error. Run `turgon check -s <spec>` for the connection
   (credentials, network, API changes).
3. **Not happening:** check that the worker pods run and are ready, and that the dispatcher is not
   blocked. The worker's `/readyz` shows it.

## What to do

- **Fix the connection:** rotate the expired secret, or allow the host in the network policy.
- **Restart a stuck worker.** The cursor is in Turgon's database, so nothing is lost.
