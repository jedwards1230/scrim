import { defineConfig, devices } from "@playwright/test";

const browserName = process.env.SCRIM_BROWSER ?? "chromium";
const desktop = { chromium: "Desktop Chrome", firefox: "Desktop Firefox", webkit: "Desktop Safari" };
if (!Object.hasOwn(desktop, browserName)) {
  throw new Error("SCRIM_BROWSER must be chromium, firefox or webkit");
}

const reporter = [["list"], ["html", { open: "never" }]];
if (process.env.GITHUB_STEP_SUMMARY) reporter.push(["./lib/timings.js", { browserName }]);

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
  reporter,
  use: {
    ...devices[desktop[browserName]],
    browserName,
    trace: "retain-on-failure",
  },
});
