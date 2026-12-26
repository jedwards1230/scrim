import { canvasHeading, expect, test, trackErrors, VIEWPORTS } from "../lib/fixtures.js";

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
    const more = page.getByRole("button", { name: "More", exact: true });
    if (await more.isVisible()) await more.click();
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

test.use({
  canvases: { pages: { "index.html": "<!doctype html><title>Pages canvas</title><h1>Pages canvas</h1>" } },
  // The trace snapshot script itself logs a blocked-script error in a
  // scriptless gallery preview. Keep the network and screenshot traces.
  trace: { mode: "retain-on-failure", snapshots: false },
});

for (const [device, viewport] of Object.entries(VIEWPORTS)) {
  for (const [name, open] of Object.entries(PAGES)) {
    test(`${name} loads without errors (${device})`, async ({ hubPage: page, hub }) => {
      const errors = trackErrors(page);
      await page.setViewportSize(viewport);
      await open(page, hub);
      await expect(page.locator("#account-btn, #more-btn").filter({ visible: true })).toHaveCount(1);
      await page.waitForLoadState("load");
      expect(errors).toEqual([]);
    });
  }
}
