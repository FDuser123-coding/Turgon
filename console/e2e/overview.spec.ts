import { expect, fits, test } from "./fixtures";

test("the overview says what needs a person, and filters recipes", async ({ page, errors }) => {
  void errors;
  await page.goto("/");
  await expect(page.getByRole("heading", { level: 1 })).toContainText(/Good (morning|afternoon|evening)/);
  await expect(page.locator(".stat", { hasText: "Waiting for approval" }).locator(".stat-value")).toHaveText("4");
  await expect(page.locator("ul.next li").first()).toContainText("Approve");
  await fits(page);

  const rows = page.locator("table.recipes tbody tr");
  const all = await rows.count();
  await page.getByRole("tab", { name: /Needs attention/ }).click();
  const attention = await rows.count();
  expect(attention).toBeGreaterThan(0);
  expect(attention).toBeLessThan(all);
  await expect(rows.first().locator(".pill").first()).not.toHaveText("Healthy");

  // A recipe opens on its own page, which says what it does.
  await rows.first().locator("a.recipe-name").click();
  await expect(page).toHaveURL(/\/recipes\//);
  await expect(page.getByRole("heading", { name: "How it works" })).toBeVisible();
  await expect(page.locator("ol.howto li").first()).toContainText("When ");
  await fits(page);
});
