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
