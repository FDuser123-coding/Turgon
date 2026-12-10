import { describe, expect, it } from "vitest";
import { health, plain } from "./recipes";
import type { Alert, Flow, RunSummary } from "./types";

const run = (over: Partial<RunSummary>): RunSummary => ({ id: "w/1", runId: "r", workflow: "w", status: "completed", started: "2026-12-10T10:00:00Z", ...over });

describe("health", () => {
  it("needs attention for an approval, a failure or an alert firing", () => {
    expect(health([], [])).toBe("idle");
    expect(health([run({})], [])).toBe("healthy");
    expect(health([run({ status: "failed" })], [])).toBe("attention");
    const firing: Alert = { name: "X", state: "firing", activeAt: "", labels: {} };
    expect(health([run({})], [firing])).toBe("attention");
    expect(health([run({})], [{ ...firing, silenced: { id: "s", until: "", by: "ops", comment: "" } }])).toBe("healthy");
  });
});

describe("plain", () => {
  it("says what a recipe does, a sentence per step", () => {
    const flow: Flow = {
      name: "shopify-store-orders-to-netsuite", version: "1.0.0", deployable: true, targets: ["netsuite", "shopify-store"],
      trigger: { system: "shopify-store", event: "Order.Created", delivery: "webhook" },
      steps: [
        { kind: "map", mapping: "shopify-order-to-order@1.2.0" },
        { kind: "resolve", entity: "model.Customer", strategy: "deterministic" },
        { kind: "map", mapping: "sales-order-to-netsuite-order@1.0.0" },
        { kind: "write", system: "netsuite", operation: "create-sales-order", simulation: "preview", approval: "policy", compensation: "delete-sales-order" },
        { kind: "write", system: "shopify-store", operation: "add-order-note" },
      ],
    };
    expect(plain(flow)).toEqual([
      "When shopify-store reports Order.Created (it pushes it by webhook).",
      "Match the Customer to its master record (deterministic match).",
      "Write to netsuite (create-sales-order), shaped by sales-order-to-netsuite-order: Turgon tries it as a dry run first, asks a person to approve when the policy says so and can undo it with delete-sales-order.",
      "Write back to shopify-store (add-order-note).",
    ]);
  });
});
