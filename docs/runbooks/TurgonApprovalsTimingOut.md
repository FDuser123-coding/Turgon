# TurgonApprovalsTimingOut

**Severity:** warning. Writes rejected because nobody approved them in time.

## What it means

Writes waited for approval longer than the approval timeout and were rejected.

## Impact

Those writes did not happen. Sagas undid what came before them.

## Investigate

1. `turgon approvals` lists what is waiting now. The console's Approvals page shows who may
   approve.
2. Check that the notifications reach people: the notification channel and its recipients.
3. Check that approvers exist: the console's approver group (`console.auth.approverGroup`) has
   members.

## What to do

- **Approve the pending writes in time.**
- **Retry the timed-out runs** once someone can approve them: `turgon retry <run>`.
- **If approvals are routinely late,** lengthen the timeout, add approvers, or let policy approve
  low-risk writes by itself (the recipe's policy pack).
