# TurgonRecordsWaitForSteward

**Severity:** info. Runs wait for a data steward.

## What it means

Runs ended unresolved: their source record (a customer, an account) has no master record that
Turgon could match with enough confidence.

## Impact

Those events are not processed until a person links the record. The runs retry by themselves
once it is linked.

## Investigate

1. Open the console's Steward queue: each entry shows the source record and the candidates
   with their scores.
2. Or list the runs: `turgon runs`, reason `TurgonUnresolved`.

## What to do

- **Link the record to its master record** in the queue. Each link is audited, and the waiting
  runs retry.
- **Or create the master record** in the target first (a new customer), then link it.
- **If many records wait,** check whether matching changed: a new source of records, or a field
  the match uses that went empty.
