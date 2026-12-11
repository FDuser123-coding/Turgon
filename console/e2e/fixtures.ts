import { expect, test as base, type Page } from "@playwright/test";

// Every page loads without a script error or a console error, and fits the
// screen: nothing scrolls sideways.
export const test = base.extend<{ errors: string[] }>({
  errors: async ({ page }, use) => {
    const errors: string[] = [];
    page.on("pageerror", (e) => errors.push(String(e)));
    page.on("console", (m) => {
      if (m.type() === "error") errors.push(m.text());
    });
    await use(errors);
    expect(errors, "script or console errors").toEqual([]);
  },
});

export async function fits(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
  expect(overflow, "horizontal overflow in px").toBeLessThanOrEqual(0);
}

export { expect };
