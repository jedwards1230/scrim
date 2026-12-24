import { defineConfig, devices } from "@playwright/test";

export default defineConfig({
  testDir: "./specs",
  globalSetup: "./lib/build.js",
  // Files run in parallel; each worker starts its own servers (lib/fixtures.js).
  workers: 4,
  // No retries on purpose: a flaky test here is a bug to fix, not to re-run.
  retries: 0,
  forbidOnly: !!process.env.CI,
  timeout: 45_000,
  expect: { timeout: 10_000 },
  reporter: [["list"], ["html", { open: "never" }]],
  use: {
    ...devices["Desktop Chrome"],
    trace: "retain-on-failure",
  },
});
