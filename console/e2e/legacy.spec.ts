import { expect, fits, test } from "./fixtures";

test("legacy sources become drafts; a steward reviews Claude's mapping", async ({ page, errors }) => {
  void errors;
  await page.goto("/legacy");
  await page.getByRole("button", { name: "Use the sample programs" }).click();
  await expect(page.locator("ul.chips li")).toHaveCount(5);
  await page.locator(".ai-toggle input").check();
  await page.getByRole("button", { name: "Analyze" }).click();

  // Claude's mapping first: every field needs a decision, a rejection a reason.
  const fields = page.locator("ul.fields li");
  await expect(fields).toHaveCount(2);
  const submit = page.getByRole("button", { name: "Review and download" });
  await fields.nth(0).getByRole("radio", { name: "Approve" }).click();
  await expect(submit).toBeDisabled();
  await fields.nth(1).getByRole("radio", { name: "Reject" }).click();
  await expect(submit).toBeDisabled();
  await page.getByLabel("Note").fill("ORD-DATE is YYYYMMDD");
  await submit.click();
  await expect(page.locator("pre.yaml")).toContainText("approved: true");
  await expect(page.locator("pre.yaml")).not.toContainText("ORD-DATE");
  await fits(page);

  await page.getByRole("tab", { name: "Report" }).click();
  await expect(page.locator(".md h2")).toContainText("Legacy analysis");
  await page.getByRole("tab", { name: "Connection" }).click();
  await expect(page.locator("pre.yaml")).toContainText("kind: Connection");
});

test("a program is translated into a connector module, downloaded as a zip", async ({ page, errors }) => {
  void errors;
  await page.goto("/legacy");
  await page.getByRole("button", { name: "Use the sample programs" }).click();
  await page.getByRole("button", { name: "Analyze" }).click();
  await page.getByRole("tab", { name: /Programs/ }).click();
  await page.locator("tr", { hasText: "PRICECALC" }).getByRole("button", { name: "Translate" }).click();
  await page.locator(".translate").getByRole("button", { name: "Translate", exact: true }).click();
  await expect(page.locator(".translate")).toContainText("translated by Claude");
  await page.locator("ul.tree button", { hasText: "PricecalcProgram.java" }).click();
  await expect(page.locator(".module-file pre")).toContainText("static void run(ObjectNode rec)");
  const download = page.waitForEvent("download");
  await page.getByRole("link", { name: "Download zip" }).click();
  expect((await download).suggestedFilename()).toBe("legacy-pricecalc.zip");
  await fits(page);
});
