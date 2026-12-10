# TurgonRecipeLatencySLO

**Severity:** warning. A recipe's runs take longer than its SLO.

## What it means

95% of a recipe's runs took longer than its `slo.p95Latency` over 30 minutes, measured without
the time runs wait for people (`turgon_run_active_seconds`). Turgon or the systems it writes to
are slow, not the approvers.

## Impact

Orders, notes and other writes still happen, only later than promised. A queue builds up if the
slowness lasts.

## Investigate

1. Find the slow step. In the console, open a recent run of the recipe: the history shows each
   activity's duration. Writes are usually the slow part.
2. Compare the targets' latency:
   `histogram_quantile(0.95, sum by (le, target) (rate(turgon_write_duration_seconds_bucket[30m])))`.
3. Check for an open circuit breaker (`turgon_breaker_open == 1`): retries after failures add
   minutes to each run.
4. Check the target's rate limits. A connection's `limits` (`requestsPerSecond`,
   `maxConcurrentCalls`) queue calls inside Turgon when the target allows fewer.
5. Check the workers: CPU, and the Temporal SDK's `temporal_activity_schedule_to_start_latency`.
   A high schedule-to-start means too few workers.

## What to do

- **A target is slow:** raise it with the system's owner. If it is temporary, the alert clears
  by itself.
- **Too few workers:** scale the worker Deployment (or the Integration's `replicas`).
- **The SLO is too tight for what the recipe does:** change `slo.p95Latency` in the recipe,
  recompile, and deploy the spec.
