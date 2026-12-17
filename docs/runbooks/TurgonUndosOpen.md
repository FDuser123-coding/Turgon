# TurgonUndosOpen

**Severity:** warning. Writes that recent runs could not undo are still waiting for a person.

## What it means

A run failed after writing, and undoing some of its writes failed too (see
[TurgonCompensationFailed](TurgonCompensationFailed.md), which fires once when it happens). The
console counts those writes that nobody has undone again or marked fixed by hand yet
(`turgon_undos_open`, refreshed every 5 minutes over the last 100 failed runs). This alert keeps
firing until that count is zero.

## Impact

The systems disagree: a target holds a record the run meant to take back.

## Investigate

1. Open the console's **Runs** page. **Undone runs** lists the runs with a write not undone.
2. Open a run. **Undone writes** shows each write, how it was to be undone, and the system's error.
3. Read the error. Is the cause gone (the system was down, a lock was released)? Or does the
   record now need a person (an order already delivered, an invoice already paid)?

## What to do

- **The cause is gone**: press **Undo again** and say why. Turgon runs the same undo, with the same
  idempotency key, on the recipe's workers, and shows how it went. A target that had undone it
  already answers as done.
- **It needs a person**: fix it in the target system (cancel instead of delete, credit note
  instead of void), then press **Mark fixed** and say what you did.

Both are operator actions, recorded in the audit log (`undo.retried`, `undo.undone`, `undo.fixed`)
before they take effect.
