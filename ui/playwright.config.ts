import { defineConfig, devices } from "@playwright/test";

// By default, exercise the production bundle on a private loopback port.
// PLAYWRIGHT_BASE_URL lets a developer supply a running server instead.
const previewURL = "http://127.0.0.1:42179";

export default defineConfig({
  testDir: "./e2e",
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 1 : 0,
  failOnFlakyTests: !!process.env.CI,
  workers: process.env.CI ? 1 : undefined,
  reporter: process.env.CI ? "github" : "list",
  use: {
    baseURL: process.env.PLAYWRIGHT_BASE_URL ?? previewURL,
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
  },
  projects: [
    {
      name: "chromium",
      use: { ...devices["Desktop Chrome"] },
    },
  ],
  webServer: (process.env.PLAYWRIGHT_BASE_URL || process.env.PLAYWRIGHT_NO_WEBSERVER) ? undefined : {
    command: "npm run preview -- --mode playwright --host 127.0.0.1 --port 42179 --strictPort",
    url: previewURL,
  },
});
