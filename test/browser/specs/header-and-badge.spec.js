import { expect, test } from "../lib/fixtures.js";

const LONG = "a-very-long-canvas-title-that-cannot-fit-on-a-phone";
const files = { "index.html": "<!doctype html><title>Canvas</title><h1>Canvas</h1>" };

test.use({ canvases: { badge: files, [LONG]: files, doomed: files, theirs: files }, hubRoles: { theirs: "commenter" } });

// A card's menu, opened.
async function cardMenu(page, title) {
  const more = page.getByRole("button", { name: `Actions for ${title}`, exact: true });
  await more.click();
  return { more, item: (name) => page.locator(".card-actions").getByRole("button", { name, exact: true }) };
}

test("a gallery card shows one role and follows sharing without a reload", async ({ hubPage: page, hub }) => {
  await page.goto(hub.url);
  const card = page.locator('.card[data-id="badge"]');
  const shared = page.locator('[data-shared="badge"]');
  await expect(card.locator(".pill")).toHaveText(["Owner"]);
  await expect(shared).toBeHidden();

  const { more, item } = await cardMenu(page, "badge");
  await item("Share…").click();
  const dialog = page.getByRole("dialog", { name: "Share" });
  await dialog.getByLabel("Email address").fill("friend@browser.example");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(dialog.locator("#share-summary")).toHaveText("Shared with 1 person.");
  await expect(shared).toBeVisible();
  await expect(page.locator(`[data-shared="${LONG}"]`)).toBeHidden();
  await dialog.getByRole("button", { name: "Close" }).click();
  await expect(more).toBeFocused();
  await expect(item("Share…")).toBeHidden();

  await page.reload();
  await expect(shared).toBeVisible();

  await more.click();
  await item("Share…").click();
  await dialog.getByRole("button", { name: /^Revoke/ }).click();
  await expect(shared).toBeHidden();
});

for (const width of [320, 390, 1280]) {
  test(`a card's menu opens on screen and inside its card at ${width}px`, async ({ hubPage: page, hub }) => {
    await page.setViewportSize({ width, height: 800 });
    await page.goto(hub.url);
    for (const title of ["badge", LONG]) {
      await cardMenu(page, title);
      const menu = await page.locator(".card-actions .menu:visible").boundingBox();
      expect(menu.x).toBeGreaterThanOrEqual(0);
      expect(menu.x + menu.width).toBeLessThanOrEqual(width);
      const card = await page.locator("article").filter({ has: page.locator(`.card[data-id="${title}"]`) }).boundingBox();
      expect(menu.y).toBeGreaterThanOrEqual(card.y);
      await page.keyboard.press("Escape");
    }
  });
}

test("the owner deletes a canvas from the gallery", async ({ hubPage: page, hub }) => {
  await page.goto(hub.url);
  const status = page.locator("#gallery-status");
  const card = page.getByRole("link", { name: "Open doomed" });
  await expect(status).toHaveText("4 canvases");

  page.once("dialog", (dialog) => dialog.dismiss());
  await (await cardMenu(page, "doomed")).item("Delete…").click();
  await expect(card).toBeVisible();

  // A refused delete says so on the card and leaves it there.
  await page.route("**/api/canvases/doomed", (route) => route.fulfill({ status: 500 }), { times: 1 });
  page.once("dialog", (dialog) => dialog.accept());
  await (await cardMenu(page, "doomed")).item("Delete…").click();
  await expect(page.getByRole("alert")).toContainText("Couldn't delete this canvas (HTTP 500)");
  await expect(card).toBeVisible();

  let question = "";
  page.once("dialog", (dialog) => {
    question = dialog.message();
    return dialog.accept();
  });
  await (await cardMenu(page, "doomed")).item("Delete…").click();
  await expect(card).toHaveCount(0);
  expect(question).toContain("Delete “doomed”?");
  await expect(status).toHaveText("3 canvases");
  await page.reload();
  await expect(status).toHaveText("3 canvases");
  await expect(card).toHaveCount(0);
  expect((await page.goto(hub.canvasURL("doomed"))).status()).toBe(404);
});

test("a shared canvas shows the granted role and offers no menu", async ({ hubPage: page, hub }) => {
  await page.goto(hub.url);
  const card = page.locator("article").filter({ has: page.locator('.card[data-id="theirs"]') });
  await expect(card.locator(".pill")).toHaveText(["Commenter"]);
  await expect(card.getByTitle("owner")).toBeVisible();
  await expect(card.getByRole("button")).toHaveCount(0);
});

for (const width of [320, 390, 1280]) {
  test(`Devices & access fits a ${width}px screen`, async ({ hubPage: page, hub }) => {
    await page.setViewportSize({ width, height: 800 });
    await page.goto(`${hub.url}/tokens`);
    await expect(page.getByText("This browser")).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    expect(await page.evaluate(() => window.innerWidth), "laid out at the screen's width").toBe(width);
    await page.getByText("What revoking an agent does").click();
    await expect(page.getByText("disable them at the identity provider")).toBeVisible();
    await page.getByRole("link", { name: "Gallery" }).click();
    await expect(page.getByRole("heading", { name: "Canvases" })).toBeVisible();
  });
}

test("gallery search filters whole cards and clears an empty result", async ({ hubPage: page, hub }) => {
  await page.goto(hub.url);
  const search = page.getByRole("searchbox", { name: "Search canvases" });
  const badge = page.getByRole("link", { name: "Open badge" });
  const long = page.getByRole("link", { name: `Open ${LONG}` });
  await search.fill("  CANVAS phone  ");
  await expect(long).toBeVisible();
  await expect(badge).toBeHidden();
  await expect(page.getByRole("button", { name: "Actions for badge", exact: true })).toBeHidden();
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
