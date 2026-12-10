import { describe, expect, it } from "vitest";
import { alertsFor, unattached } from "./alerts";
import type { Alert, Flow } from "./types";

const flow = (name: string, system: string, targets: string[]): Flow => ({
  name,
  version: "1.0.0",
  deployable: true,
  trigger: { system, event: "E", delivery: "polling" },
  steps: [],
  targets,
});
const alert = (a: Partial<Alert>): Alert => ({ name: "TurgonRunsFailing", state: "firing", activeAt: "2026-12-10T09:00:00Z", labels: {}, ...a });

describe("alertsFor", () => {
  const a = flow("a", "shopify-store", ["ecc-prod"]);
  const b = flow("b", "ecc-prod", ["shopify-store"]);
  const own = alert({ workflow: "a" });
  const breaker = alert({ name: "TurgonCircuitOpen", target: "ecc-prod" });
  const webhook = alert({ name: "TurgonWebhookRejections", endpoint: "shopify-store" });
  const wal = alert({ name: "TurgonChangeCaptureRetainingWAL" });
  const gone = alert({ workflow: "removed-recipe" });
  const all = [own, breaker, webhook, wal, gone];

  it("ties alerts to the recipes they concern", () => {
    expect(alertsFor(a, all)).toEqual([own, breaker, webhook]);
    expect(alertsFor(b, all)).toEqual([]);
  });
  it("keeps the others apart", () => {
    expect(unattached([a, b], all)).toEqual([wal, gone]);
  });
});
