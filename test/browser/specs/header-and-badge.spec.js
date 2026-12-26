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

for (const width of [320, 390, 768, 860, 1280]) {
  test(`the canvas header is one row with a long title at ${width}px`, async ({ hubPage: page, hub }) => {
    await page.setViewportSize({ width, height: 800 });
    await page.goto(hub.canvasURL(LONG));
    const more = page.getByRole("button", { name: "More", exact: true });
    const narrow = width <= 832;
    await expect(more).toBeVisible({ visible: narrow });
    const boxes = [await page.locator("#menu-btn").boundingBox()];
    for (const name of narrow ? ["Comments", "More"] : ["Comments", "Share", "Toggle light/dark theme"]) {
      boxes.push(await page.getByRole("button", { name, exact: true }).boundingBox());
    }
    boxes.push(await page.getByRole("link", { name: "Gallery", exact: true }).boundingBox());
    if (!narrow) boxes.push(await page.locator("#account-btn").boundingBox());
    boxes.sort((a, b) => a.x - b.x);
    boxes.forEach((box, i) => {
      expect(Math.abs(box.y + box.height / 2 - (boxes[0].y + boxes[0].height / 2)), "on the same row").toBeLessThan(2);
      if (i) expect(box.x, "controls do not overlap").toBeGreaterThanOrEqual(boxes[i - 1].x + boxes[i - 1].width);
    });
    const last = boxes.at(-1);
    expect(last.x + last.width, "on screen").toBeLessThanOrEqual(width);
    const name = page.locator("#menu-btn .name");
    if (width < 700) {
      expect(await name.evaluate((el) => el.scrollWidth > el.clientWidth), "the title is shortened").toBe(true);
    }
  });
}

test("on a phone the More menu holds sharing, theme and account", async ({ hubPage: page, hub }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(hub.canvasURL("badge"));
  const more = page.getByRole("button", { name: "More", exact: true });
  const share = page.getByRole("button", { name: "Share", exact: true });
  await expect(share).toBeHidden();
  await more.click();
  await expect(page.getByRole("link", { name: "Devices & access" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Log out" })).toBeVisible();
  const menu = await page.locator("#bar-more").boundingBox();
  expect(menu.x).toBeGreaterThanOrEqual(0);
  expect(menu.x + menu.width).toBeLessThanOrEqual(390);

  await page.getByRole("button", { name: "Toggle light/dark theme" }).click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", /light|dark/);
  await page.keyboard.press("Escape");
  await expect(share).toBeHidden();
  await expect(more).toBeFocused();

  await more.click();
  await share.click();
  const dialog = page.getByRole("dialog", { name: "Share" });
  await expect(dialog).toBeVisible();
  await dialog.getByRole("button", { name: "Close" }).click();
  await expect(share).toBeHidden();
  await expect(more).toBeFocused();
});
