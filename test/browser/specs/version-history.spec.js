import { canvasHeading, expect, test, trackErrors, VIEWPORTS } from "../lib/fixtures.js";

const html = (heading) => `<!doctype html><title>Plan</title><h1>${heading}</h1>`;
const canvases = Object.fromEntries(["undo", "conflict", "phone"].map((id) => [id, { "index.html": html("first") }]));

test.use({ canvases: { ...canvases, viewed: { "index.html": html("first") } }, hubRoles: { viewed: "viewer" } });

const versions = (page) => page.locator("#version-list a");
const oldHeading = (page) => page.frameLocator("iframe.frame").locator("h1");

async function openVersions(page) {
  await page.locator("#menu-btn").click();
  await page.getByRole("button", { name: "Version history" }).click();
}

async function restore(page) {
  await page.getByRole("button", { name: "Restore this version" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Restore", exact: true }).click();
}

test("an overwritten canvas can be opened as it was, restored, and restored back", async ({ hubPage: page, postingHub: hub }) => {
  await hub.push("undo", { "index.html": html("second") });
  await hub.restart();
  await page.goto(hub.canvasURL("undo"));
  await expect(canvasHeading(page)).toHaveText("second");
  await openVersions(page);
  await expect(versions(page)).toHaveText([/^Version 1 — Before a push/]);

  const errors = trackErrors(page);
  await versions(page).click();
  await expect(oldHeading(page)).toHaveText("first");
  await expect(page.getByRole("heading", { level: 1 })).toHaveText("Version 1 — Before a push");
  // Leaving the live page ends its event stream.
  expect(errors.filter((e) => !e.includes("/__events"))).toEqual([]);
  const live = await page.context().newPage();
  await live.goto(hub.canvasURL("undo"));
  await expect(canvasHeading(live)).toHaveText("second");

  await restore(page);
  await expect(canvasHeading(page)).toHaveText("first");
  await expect(canvasHeading(live), "an open tab follows the restore").toHaveText("first");

  await openVersions(page);
  await expect(versions(page)).toHaveText([/^Version 2 — Before a restore/, /^Version 1/]);
  await versions(page).first().click();
  await expect(oldHeading(page)).toHaveText("second");
  await restore(page);
  await expect(canvasHeading(page)).toHaveText("second");
});

test("a restore does not throw away what was published meanwhile", async ({ hubPage: page, postingHub: hub }) => {
  await hub.push("conflict", { "index.html": html("second") });
  await page.goto(hub.canvasURL("conflict"));
  await openVersions(page);
  await versions(page).click();
  await expect(oldHeading(page)).toHaveText("first");
  await hub.push("conflict", { "index.html": html("third") });

  await restore(page);
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading")).toHaveText("Nothing was restored");
  await expect(dialog.getByRole("alert")).toContainText("has changed since you opened this page");
  await expect(dialog.getByRole("button", { name: "Restore", exact: true })).toBeHidden();
  await dialog.getByRole("link", { name: "See the current version" }).click();
  await expect(canvasHeading(page)).toHaveText("third");
});

test("a version fits a phone, and Cancel changes nothing", async ({ hubPage: page, postingHub: hub }) => {
  await hub.push("phone", { "index.html": html("second") });
  await page.setViewportSize(VIEWPORTS.phone);
  await page.goto(hub.canvasURL("phone"));
  await openVersions(page);
  // It fills the list that would cut it off, and WebKit rounds that to half pixels.
  await expect(versions(page)).toBeInViewport({ ratio: 0.99 });
  await versions(page).click();
  await expect(oldHeading(page)).toHaveText("first");
  await expect(page.getByRole("link", { name: "Current version" })).toBeInViewport({ ratio: 1 });
  await expect(page.getByRole("button", { name: "Restore this version" })).toBeInViewport({ ratio: 1 });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "no sideways scroll").toBe(true);

  await page.getByRole("button", { name: "Restore this version" }).click();
  await page.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByRole("dialog")).toBeHidden();
  await page.getByRole("link", { name: "Current version" }).click();
  await expect(canvasHeading(page)).toHaveText("second");
});

test("a viewer is not offered old versions", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("viewed"));
  await expect(canvasHeading(page)).toHaveText("first");
  await page.locator("#menu-btn").click();
  await expect(page.locator("#menu-refresh")).toBeVisible();
  await expect(page.getByRole("button", { name: "Version history" })).toHaveCount(0);
});
