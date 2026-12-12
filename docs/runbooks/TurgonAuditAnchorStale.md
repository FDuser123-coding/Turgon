# TurgonAuditAnchorStale

**Severity:** warning. No audit anchor has been written for a while.

## What it means

The `<release>-audit-anchor` CronJob (`audit.anchor` in the chart) has not succeeded for
`audit.anchor.staleAfterMinutes` (120), or kube-state-metrics has never seen it succeed.

## Impact

Audit entries added since the last anchor are not pinned outside the database. Someone able to
rewrite the database could change or remove them without `turgon audit verify --anchors`
noticing. Entries before the last anchor stay protected.

## Investigate

1. `kubectl -n <namespace> get jobs -l app.kubernetes.io/component=audit-anchor` and the
   failed job's log (`kubectl logs job/<name>`).
2. `audit log tampered` in the log: the chain itself is broken. Treat it as an incident: run
   `turgon audit verify --database-url ... --anchors s3://... --public-key anchor.pub`
   from a trusted machine and compare with the last anchor.
3. `put s3://...` errors: the bucket's credentials, region or endpoint (`AWS_ENDPOINT_URL_S3`),
   or egress to it (add the object store to `networkPolicy.egressRules`).
4. Database errors: the database secret, or the database being down.
5. No jobs at all: is the CronJob suspended, or `audit.anchor.enabled` off?

## What to do

- **Credentials or endpoint:** fix the Secret named in `audit.anchor.envFrom` or the service
  account's cloud binding; the next run writes an anchor for everything so far.
- **Egress:** allow the object store's address on port 443.
- **A broken chain:** do not "fix" the log. Keep the database as it is and escalate.
