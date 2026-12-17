# Alert runbooks

One page per alert in the chart's PrometheusRule (and the operator's SLO rules). Each alert's `runbook_url` points here: what the alert means, how to investigate, and what to do. Set `monitoring.rules.runbookBaseURL` to your own copy to add your team's steps.

| Alert | Severity | |
|---|---|---|
| [TurgonRecipeLatencySLO](TurgonRecipeLatencySLO.md) | warning | A recipe's runs take longer than its SLO |
| [TurgonRunsFailing](TurgonRunsFailing.md) | warning | Many of a workflow's runs fail |
| [TurgonCompensationFailed](TurgonCompensationFailed.md) | critical | A saga could not undo its writes |
| [TurgonUndosOpen](TurgonUndosOpen.md) | warning | Writes not undone still wait for a person |
| [TurgonRecordsWaitForSteward](TurgonRecordsWaitForSteward.md) | info | Runs wait for a data steward |
| [TurgonApprovalsTimingOut](TurgonApprovalsTimingOut.md) | warning | Writes rejected because nobody approved them in time |
| [TurgonPollingStalled](TurgonPollingStalled.md) | warning | A source has not been polled successfully |
| [TurgonCircuitOpen](TurgonCircuitOpen.md) | warning | A target refuses writes after repeated failures |
| [TurgonWebhookRejections](TurgonWebhookRejections.md) | warning | Many webhook deliveries with bad signatures |
| [TurgonChangeCaptureRetainingWAL](TurgonChangeCaptureRetainingWAL.md) | warning | A change capture slot holds the source database's log |
| [TurgonSweepFailing](TurgonSweepFailing.md) | warning | A sweep fails every pass |
| [TurgonSweepOverdue](TurgonSweepOverdue.md) | warning | A sweep has not finished a round in several periods |
| [TurgonSweepManyPending](TurgonSweepManyPending.md) | warning | A sweep found many linked records gone at once |
