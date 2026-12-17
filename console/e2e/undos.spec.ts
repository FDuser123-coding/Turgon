import { expect, fits, test } from "./fixtures";

test("runs that undid their writes say why, and which undo failed", async ({ page, errors }) => {
  void errors;
  await page.goto("/runs");
  const section = page.locator("h2", { hasText: "Undone runs" });
  await expect(section).toBeVisible();
  await expect(page.locator(".section-head", { hasText: "Undone runs" }).locator(".pill")).toHaveText("1 with a write not undone");
  const row = page.locator("tr", { hasText: "Closed opportunities cannot be changed" });
  await expect(row.locator(".pill")).toHaveText("delete-sales-order: undone");
  await expect(page.locator("tr", { hasText: "SERVER_UNAVAILABLE" }).locator(".pill")).toHaveText("cancel-sales-order: not undone");
  await fits(page);

  // The run's own page lists the undo, and why the failed one failed.
  await page.locator("tr", { hasText: "SERVER_UNAVAILABLE" }).locator("a.recipe-name").click();
  await expect(page.getByRole("heading", { name: "Undone writes" })).toBeVisible();
  await expect(page.locator("td", { hasText: "order 9 is shipped and can no longer be cancelled" })).toBeVisible();
  await fits(page);
});

test("an operator undoes a write again, then marks it fixed by hand", async ({ page, errors }) => {
  void errors;
  await page.goto("/runs");
  await page.locator("tr", { hasText: "SERVER_UNAVAILABLE" }).locator("a.recipe-name").click();
  const row = page.locator("tr", { hasText: "cancel-sales-order" });
  const note = row.getByLabel("Why, or what you did");
  // A note is required for both.
  await expect(row.getByRole("button", { name: "Undo again" })).toBeDisabled();
  await note.fill("the warehouse reversed the shipment");
  await row.getByRole("button", { name: "Undo again" }).click();
  // The order is still shipped in the demo: the undo fails again, and says why.
  await expect(row.locator(".banner", { hasText: "shipped" })).toBeVisible();
  await expect(row.locator(".pill")).toHaveText("not undone");
  await note.fill("cancelled order 9 in the ERP by hand");
  await row.getByRole("button", { name: "Mark fixed" }).click();
  await expect(row.locator(".pill")).toHaveText("fixed by hand");
  await expect(row).toContainText("cancelled order 9 in the ERP by hand");
  await expect(row.getByRole("button", { name: "Undo again" })).toHaveCount(0);
  await fits(page);

  // The Runs page no longer counts it as a write not undone (followed
  // within the app: reloading starts the demo afresh).
  await page.locator(".crumb").getByRole("link", { name: "Runs" }).click();
  await expect(page.locator("tr", { hasText: "SERVER_UNAVAILABLE" }).locator(".pill")).toHaveText("cancel-sales-order: fixed by hand");
  await expect(page.locator(".section-head", { hasText: "Undone runs" }).locator(".pill")).toHaveCount(0);
});
