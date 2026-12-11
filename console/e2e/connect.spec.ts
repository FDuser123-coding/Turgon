import { expect, fits, test } from "./fixtures";

test("a second Magento store is connected, tested and given a verified recipe", async ({ page, errors }) => {
  void errors;
  await page.goto("/connect");
  await page.getByPlaceholder(/Search/).fill("magento");
  await expect(page.locator(".template")).toHaveCount(1);
  await fits(page);
  await page.locator(".template").first().click();

  await page.locator(".form-row input").first().fill("magento-eu");
  await expect(page.locator("textarea.yaml-edit")).toHaveValue(/name: magento-eu\b/);
  await page.getByRole("button", { name: "Next: test it" }).click();

  // Without a secret the test says what to fix; with one it passes.
  await page.getByRole("button", { name: "Test the connection", exact: true }).click();
  await expect(page.locator("ul.checks li.bad")).toContainText("credentials");
  await page.getByRole("button", { name: /Configure it/ }).click();
  await page.locator("input[type=password]").fill("token");
  await page.getByRole("button", { name: "Next: test it" }).click();
  await page.getByRole("button", { name: "Test the connection", exact: true }).click();
  await expect(page.locator("ul.checks li.bad")).toHaveCount(0);
  await expect(page.locator("ul.checks li.ok").first()).toBeVisible();

  await page.getByRole("button", { name: "Next: first recipe" }).click();
  await page.getByRole("combobox").selectOption("magento-store-orders-to-netsuite");
  await page.getByRole("button", { name: "Draft and verify" }).click();
  await expect(page.locator(".callout-ok")).toContainText("can deploy");
  await expect(page.locator("details.file summary")).toHaveCount(3);
  await expect(page.locator("details.file").last()).toContainText("magento-eu-orders-to-netsuite");
  await fits(page);

  // Or proposed to the catalog's repository as a pull request.
  await page.getByLabel("Note for the pull request").fill("For the EU shop");
  await page.getByRole("button", { name: /Open a pull request on acme\/turgon-catalog/ }).click();
  await expect(page.locator(".propose")).toContainText("Pull request opened");
  await expect(page.locator(".propose")).toContainText("turgon/connect-magento-eu-");
});
