# TurgonWebhookRejections

**Severity:** warning. Many webhook deliveries with bad signatures.

## What it means

More than `webhookRejections` (20) deliveries to one endpoint failed their signature check in
15 minutes.

## Impact

Either real events are being refused, or someone is posting forged deliveries. Refused events
are still found by the reconciling poll, later.

## Investigate

1. Did the signing secret change at the provider (Shopify, Stripe, HubSpot) without being
   updated in Turgon?
2. The ingress logs show where the deliveries come from. Are they the provider's addresses?

## What to do

- **A rotated secret:** update the webhook's secret in Turgon, then restart or let the worker
  reload it.
- **Forged deliveries:** nothing reaches a workflow without a valid signature. Block the source
  at the ingress if the volume is a problem.
