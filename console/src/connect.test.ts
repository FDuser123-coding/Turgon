import { describe, expect, it } from "vitest";
import { checkTitle, flowTitle, slugOf } from "./connect";

describe("slugOf", () => {
  it("matches the server's connection names", () => {
    // The same cases as TestConnectBuildsFromTheForm.
    expect(slugOf("Società Ünità – Città 2")).toBe("societa-unita-citta-2");
    expect(slugOf("Magento – Milano")).toBe("magento-milano");
    expect(slugOf("  --B1!! ")).toBe("b1");
    expect(slugOf("x".repeat(60))).toHaveLength(50);
  });
});

describe("checkTitle", () => {
  it("says what a check found in words", () => {
    expect(checkTitle("reach 127.0.0.1:4000", true)).toBe("Reached 127.0.0.1:4000");
    expect(checkTitle("event Order.Created", false)).toBe("Cannot read Order.Created");
    expect(checkTitle("credentials", false)).toBe("Could not sign in");
    expect(checkTitle("token_scope", true)).toBe("Token scope");
  });
});

describe("flowTitle", () => {
  it("prefers the recipe's description", () => {
    expect(flowTitle({ name: "a-b", description: "New orders go to the ERP." })).toBe("New orders go to the ERP");
    expect(flowTitle({ name: "shopify-orders-to-odoo" })).toBe("Shopify orders to odoo");
  });
});
