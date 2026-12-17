# TurgonCompensationFailed

**Severity:** critical. A saga could not undo its writes.

## What it means

A run failed after writing, and at least one of the writes that undo them (its compensations)
failed too. A target system holds a partial result: for example an ERP order whose note never
reached the shop.

## Impact

The systems disagree until a person fixes it. Nothing retries a failed compensation on its own:
an operator can undo it again from the console, or mark it fixed by hand. Until then,
[TurgonUndosOpen](TurgonUndosOpen.md) keeps firing.

## Investigate

1. Find the run:
   `turgon runs` or the console, outcome `failed`, reason `TurgonCompensationFailed`.
2. The run's notification and its detail list each write with its result, and each compensation
   with its error. Note the record IDs in the target systems.
3. Read the compensation's error. Common causes:
   - SAP refuses to delete an order that already has a delivery.
   - Xero refuses to void an invoice that has payments.
   - The record was changed meanwhile, and the guard refused to overwrite it.

## What to do

- **Undo by hand in the target system** what the compensation could not (delete or cancel the
  order, void the invoice), or complete the missing half instead (write the note).
- **If the cause is gone**, press **Undo again** on the run's page in the console.
- **Record what you did**: **Mark fixed** on the run's page, with what you did. It goes in the
  audit log, and the write stops counting as open.
- **If the cause is structural**, raise it, for example orders delivered before a saga's last step.
  A different compensation, such as cancel instead of delete, or an earlier approval, may be
  needed.
