import { defineConfig, devices } from "@playwright/test";

// End-to-end tests of the console's demo build (sample data, no API): the
// pages people use most, in light and dark, on a desktop and a phone.
export default defineConfig({
  testDir: "e2e",
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: "list",
  // An action or assertion that waits longer than this fails by name,
  // well inside the 30 s a test has.
  expect: { timeout: 10_000 },
  use: { baseURL: "http://127.0.0.1:5199", trace: "off", actionTimeout: 10_000, navigationTimeout: 15_000 },
  webServer: {
    command: "npx vite --port 5199 --strictPort --host 127.0.0.1",
    env: { TURGON_CONSOLE_DEMO: "1" },
    url: "http://127.0.0.1:5199",
    reuseExistingServer: !process.env.CI,
    timeout: 60_000,
  },
  projects: [
    { name: "desktop", use: { viewport: { width: 1360, height: 900 } } },
    { name: "desktop-dark", use: { viewport: { width: 1360, height: 900 }, colorScheme: "dark" } },
    // A Chromium phone: the browser CI installs.
    { name: "phone", use: { ...devices["Pixel 7"] } },
  ],
});
