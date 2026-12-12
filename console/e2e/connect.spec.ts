import { expect, fits, test } from "./fixtures";

test("a person connects Business One without YAML: sign in, check, pick flows, review fields, turn on", async ({ page, errors }) => {
  void errors;
  await page.goto("/connect");
  await expect(page.getByRole("heading", { name: "Connect a system" })).toBeVisible();
  await expect(page.locator(".cx-group h3")).toContainText(["ERP and accounting", "CRM", "HR and payroll", "Databases and files"]);
  await expect(page.getByRole("button", { name: /TeamSystem Enterprise/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /Zucchetti HR Infinity/ })).toBeVisible();
  await fits(page);
  await page.getByLabel("Search systems").fill("business one");
  await page.getByRole("button", { name: /SAP Business One/ }).click();

  await page.getByLabel("Name in Turgon").fill("Business One – Milano");
  await expect(page.locator(".cx-form")).toContainText("Saved as business-one-milano");
  await page.getByLabel("Service Layer address").fill("https://b1.milano.example:50000/b1s/v2");
  await page.getByLabel("Company database").fill("SBO_MI");
  await page.getByLabel("User", { exact: true }).fill("turgon");
  // A refused sign-in says so in words, and blocks the next step.
  await page.getByLabel("Password").fill("wrong");
  await fits(page);
  await page.getByRole("button", { name: "Check the connection" }).click();
  await expect(page.locator(".cx-checks")).toContainText("Could not sign in");
  await expect(page.getByRole("button", { name: "Choose what to sync" })).toBeDisabled();
  await page.getByRole("button", { name: "Change details" }).click();
  await page.getByLabel("Password").fill("s3cret");
  await page.getByRole("button", { name: "Check the connection" }).click();
  await expect(page.getByRole("heading", { name: "Business One – Milano is connected" })).toBeVisible();
  await page.getByRole("button", { name: "Choose what to sync" }).click();

  await expect(page.getByText("The secret is in the vault at openbao://turgon-console/business-one-milano/secret")).toBeVisible();
  await expect(page.getByRole("button", { name: "Review the fields" })).toBeDisabled();
  await page.locator(".cx-flows .cx-switch").first().check();
  await expect(page.locator(".cx-guard .cx-switch")).toBeChecked();
  await fits(page);
  await page.getByRole("button", { name: "Review the fields" }).click();

  await expect(page.locator(".cx-plan").first()).toContainText("Ready");
  await expect(page.locator(".cx-plan tbody tr").first()).toBeVisible();
  await expect(page.locator(".cx-plan").first()).toContainText("Each write waits for a person in Approvals");
  await fits(page);
  await page.getByLabel("Note for the reviewers (optional)").fill("Milan branch");
  await page.getByRole("button", { name: "Turn on" }).click();
  await expect(page.getByRole("heading", { name: "Business One – Milano is on its way" })).toBeVisible();
  await expect(page.locator(".cx-done")).toContainText("turgon/connect-business-one-milano-");
  await fits(page);
});

test("a second Magento store is connected from YAML, tested and given a verified recipe", async ({ page, errors }) => {
  void errors;
  await page.goto("/connect/yaml");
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
  // A recipe's long name must not push the form past the screen (on a
  // phone it did, and taps landed on whatever slid under them).
  const menu = await page.getByRole("combobox").boundingBox();
  expect(menu!.x).toBeGreaterThanOrEqual(0);
  expect(menu!.x + menu!.width).toBeLessThanOrEqual(page.viewportSize()!.width);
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
