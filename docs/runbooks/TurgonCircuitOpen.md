# TurgonCircuitOpen

**Severity:** warning. A target refuses writes after repeated failures.

## What it means

A target's circuit breaker opened after repeated failed writes, and has stayed open for
`breakerOpenMinutes` (5). Writes to it fail fast until its cooldown ends and a trial write
succeeds.

## Impact

Runs that write to it fail or wait, and their sagas undo what came before.

## Investigate

1. `turgon_writes_total{target="<target>",status="failed"}` and the worker's log: what does the
   target answer?
2. `turgon check -s <spec>`: is the target reachable, are the credentials valid?
3. Check the target's status page or maintenance window.

## What to do

- **Wait,** if the target is down for maintenance. The breaker retries after its cooldown.
- **Fix the cause** (credentials, a quota, a changed API), then retry the failed runs.
