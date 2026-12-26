import { expect, test } from "../lib/fixtures.js";

const LONG = "a-very-long-canvas-title-that-cannot-fit-on-a-phone";
const files = { "index.html": "<!doctype html><title>Canvas</title><h1>Canvas</h1>" };

test.use({ canvases: { badge: files, [LONG]: files } });

test("the gallery badge follows sharing without a reload", async ({ hubPage: page, hub }) => {
  await page.goto(hub.url);
  const badge = page.locator('[data-visibility="badge"]');
  const other = page.locator(`[data-visibility="${LONG}"]`);
  await expect(badge).toHaveText("Private");

  await page.locator('[data-share="badge"]').click();
  const dialog = page.getByRole("dialog", { name: "Share" });
  await dialog.getByLabel("Email address").fill("friend@browser.example");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(dialog.locator("#share-summary")).toHaveText("Shared with 1 person.");
  await expect(badge).toHaveText("Shared");
  await expect(other).toHaveText("Private");

  await page.reload();
  await expect(badge).toHaveText("Shared");

  await page.locator('[data-share="badge"]').click();
  await dialog.getByRole("button", { name: /^Revoke/ }).click();
  await expect(badge).toHaveText("Private");
});

test("gallery search filters whole cards and clears an empty result", async ({ hubPage: page, hub }) => {
  await page.goto(hub.url);
  const search = page.getByRole("searchbox", { name: "Search canvases" });
  const badge = page.getByRole("link", { name: "Open badge" });
  const long = page.getByRole("link", { name: `Open ${LONG}` });
  await search.fill("  CANVAS phone  ");
  await expect(long).toBeVisible();
  await expect(badge).toBeHidden();
  await expect(page.getByRole("button", { name: "Share badge", exact: true })).toBeHidden();
  await search.fill("not-a-canvas");
  await expect(page.getByRole("heading", { name: "No matching canvases" })).toBeVisible();
  await page.getByRole("button", { name: "Clear search" }).click();
  await expect(search).toBeFocused();
  await expect(search).toHaveValue("");
  await expect(badge).toBeVisible();
  await expect(long).toBeVisible();
  await badge.click();
  await page.getByRole("link", { name: "Gallery", exact: true }).click();
  await expect(badge).toBeVisible();
});

test("a long title ends in an ellipsis clear of the header buttons on a phone", async ({ hubPage: page, hub }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(hub.canvasURL(LONG));
  await expect(page.locator("#account-btn")).toBeVisible();

  const name = page.locator("#menu-btn .name");
  await expect(name).toHaveCSS("text-overflow", "ellipsis");
  expect(await name.evaluate((el) => el.scrollWidth > el.clientWidth), "the title is shortened").toBe(true);

  const title = await page.locator("#menu-btn").boundingBox();
  for (const id of ["#account-btn", "#theme-toggle", "#bar-share"]) {
    const box = await page.locator(id).boundingBox();
    const apart =
      title.x + title.width <= box.x ||
      box.x + box.width <= title.x ||
      title.y + title.height <= box.y ||
      box.y + box.height <= title.y;
    expect(apart, `the title does not overlap ${id}`).toBe(true);
    expect(box.x + box.width, `${id} is on screen`).toBeLessThanOrEqual(390);
  }
});
