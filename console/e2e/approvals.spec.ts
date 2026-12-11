import { expect, fits, test } from "./fixtures";

test("an approval is decided from the queue, and recorded", async ({ page, errors }) => {
  void errors;
  await page.goto("/approvals");
  const queue = page.locator("nav.queue .queue-item");
  await expect(queue).toHaveCount(4);
  await expect(page.locator(".approval")).toContainText("Why it waits for you");
  await fits(page);

  // The second item, chosen from the queue, is the one approved.
  await queue.nth(1).click();
  const title = await page.locator(".approval .title").innerText();
  await page.getByLabel("Note").fill("Checked against the PO");
  await page.getByRole("button", { name: "Approve and write" }).click();
  await expect(queue).toHaveCount(3);
  await expect(page.locator(".approval .title")).not.toHaveText(title);

  // In the app, not a reload: the demo keeps decisions in the page.
  await page.locator("aside").getByRole("link", { name: "Audit log" }).click();
  await expect(page.locator("ol.timeline")).toContainText("Checked against the PO");
});
