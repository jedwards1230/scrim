import { canvasHeading, expect, test } from "../lib/fixtures.js";

const VIEWPORTS = {
  desktop: { width: 1280, height: 800 },
  phone: { width: 390, height: 844 },
};

// Each page's check waits for the content its script fetches, so an error on
// the way there has happened by the time the test looks for one.
const PAGES = {
  gallery: async (page, hub) => {
    await page.goto(hub.url);
    await expect(page.locator('.card[data-id="pages"]')).toBeVisible();
  },
  "canvas shell": async (page, hub) => {
    await page.goto(hub.canvasURL("pages"));
    await expect(page.locator("#menu-btn")).toBeVisible();
    await expect(canvasHeading(page)).toHaveText("Pages canvas");
  },
  "share dialog": async (page, hub) => {
    await page.goto(hub.canvasURL("pages"));
    await page.getByRole("button", { name: "Share", exact: true }).click();
    const dialog = page.getByRole("dialog", { name: "Share" });
    await expect(dialog).toBeVisible();
    await expect(dialog.locator("#share-summary")).toContainText("Only you can see this");
    await expect(dialog.locator("#share-error")).toBeHidden();
  },
  "devices page": async (page, hub) => {
    await page.goto(`${hub.url}/tokens`);
    await expect(page.getByRole("heading", { name: "Devices & access" })).toBeVisible();
    for (const list of ["#session-list", "#agent-list", "#token-list"]) {
      await expect(page.locator(list)).not.toContainText("Loading");
    }
    for (const error of ["#session-error", "#agent-error", "#token-error"]) {
      await expect(page.locator(error)).toBeHidden();
    }
  },
};

test.beforeAll(async ({ hub }) => {
  await hub.addCanvas("pages", { "index.html": "<!doctype html><title>Pages canvas</title><h1>Pages canvas</h1>" });
});

for (const [device, viewport] of Object.entries(VIEWPORTS)) {
  for (const [name, open] of Object.entries(PAGES)) {
    test(`${name} loads without errors (${device})`, async ({ hubPage: page, hub }) => {
      const errors = [];
      page.on("pageerror", (err) => errors.push(`page error: ${err.message}`));
      page.on("console", (msg) => {
        if (msg.type() === "error") errors.push(`console error: ${msg.text()} (${msg.location().url})`);
      });
      await page.setViewportSize(viewport);
      await open(page, hub);
      await expect(page.locator("#account-btn")).toBeVisible();
      await page.waitForLoadState("load");
      expect(errors).toEqual([]);
    });
  }
}
