import { canvasHeading, expect, test, trackErrors } from "../lib/fixtures.js";

const LONG = "a-very-long-canvas-title-that-cannot-fit-on-a-phone";
const files = (heading) => ({ "index.html": `<!doctype html><title>${heading}</title><h1>${heading}</h1>` });

test.use({
  canvases: {
    source: files("Another"),
    back: files("Garden plan"),
    taken: files("The first one"),
    kept: files("Kept"),
    [LONG]: files("Long"),
    one: files("One"),
    two: files("Two"),
    apple: files("Apple"),
    birch: files("Birch"),
    cedar: files("Cedar"),
  },
});

// send calls the API as the person, the way the hub's own pages do.
async function send(page, hub, method, path, data) {
  const headers = { Origin: hub.url, "Sec-Fetch-Site": "same-origin" };
  const resp = await page.request.fetch(`${hub.url}/api/canvases/${path}`, { method, data, headers });
  expect(resp.ok(), `${method} ${path}: HTTP ${resp.status()}`).toBe(true);
}

const remove = (page, hub, id) => send(page, hub, "DELETE", id);

// replace deletes canvas id and makes another at its address.
async function replace(page, hub, id) {
  await remove(page, hub, id);
  await send(page, hub, "POST", "source/copy", { to: id });
}

const item = (page, id) => page.getByRole("listitem").filter({ hasText: `/c/${id}/` });
const message = (page) => page.getByRole("status");

// answer accepts or dismisses the next question, and returns what it said.
function answer(page, accept) {
  return new Promise((resolve) =>
    page.once("dialog", async (dialog) => {
      const text = dialog.message();
      await (accept ? dialog.accept() : dialog.dismiss());
      resolve(text);
    }),
  );
}

test("a canvas deleted from its page comes back from Recently deleted", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("back"));
  await expect(canvasHeading(page)).toHaveText("Garden plan");
  await page.locator("#menu-btn").click();
  const question = answer(page, true);
  await page.getByRole("button", { name: /^Delete/ }).click();
  expect(await question).toContain("You can restore it from Recently deleted for 30 days.");
  await expect(page.getByRole("heading", { name: "Canvases" })).toBeVisible();
  await expect(page.locator('.card[data-id="back"]')).toHaveCount(0);
  expect((await page.request.get(hub.canvasURL("back"))).status()).toBe(404);

  await page.getByRole("link", { name: "Recently deleted" }).click();
  const errors = trackErrors(page);
  await expect(item(page, "back")).toContainText("30 days left");
  await expect(item(page, "back")).toContainText("Deleted just now");
  // The button that had the focus goes with the canvas.
  await item(page, "back").getByRole("button", { name: "Restore" }).press("Enter");
  await expect(message(page)).toHaveText("“back” is back. Open it");
  await expect(message(page)).toBeFocused();
  await expect(item(page, "back")).toHaveCount(0);
  await expect(page.getByText("Nothing here.")).toBeVisible();
  expect(errors).toEqual([]);
  await message(page).getByRole("link", { name: "Open it" }).click();
  await expect(canvasHeading(page)).toHaveText("Garden plan");
});

test("a canvas whose address is taken is restored under another", async ({ hubPage: page, hub }) => {
  await replace(page, hub, "taken");
  await page.goto(`${hub.url}/deleted`);
  const card = item(page, "taken");
  await card.getByRole("button", { name: "Restore" }).click();
  const address = card.getByLabel("Another canvas uses the address /c/taken/ now.");
  await expect(address).toBeFocused();
  await expect(address).toHaveValue("taken-restored");

  await address.fill("not an address");
  await address.press("Enter");
  await expect(card.getByLabel("That can't be an address")).toBeFocused();
  await card.getByRole("button", { name: "Cancel" }).click();
  await expect(card.getByRole("button", { name: "Restore", exact: true })).toBeFocused();
  await expect(card.getByRole("textbox")).toHaveCount(0);

  await card.getByRole("button", { name: "Restore", exact: true }).click();
  await address.fill("first-one");
  await address.press("Enter");
  await message(page).getByRole("link", { name: "Open it" }).click();
  await expect(page).toHaveURL(hub.canvasURL("first-one"));
  await expect(canvasHeading(page)).toHaveText("The first one");
});

test("only a confirmed delete is for good, and a failed one says so", async ({ hubPage: page, hub }) => {
  for (const id of ["kept", "one", "two"]) await remove(page, hub, id);
  await page.goto(`${hub.url}/deleted`);
  const forever = (id) => item(page, id).getByRole("button", { name: "Delete forever…" });

  let question = answer(page, false);
  await forever("kept").click();
  expect(await question).toContain("can't be recovered");
  await expect(item(page, "kept")).toBeVisible();

  await page.route("**/api/deleted-canvases/*", (route) => route.fulfill({ status: 500 }), { times: 1 });
  question = answer(page, true);
  await forever("kept").click();
  await question;
  await expect(item(page, "kept").getByRole("alert")).toContainText("Couldn't delete this for good (HTTP 500)");
  await expect(forever("kept")).toBeEnabled();

  question = answer(page, true);
  await forever("kept").click();
  await question;
  await expect(message(page)).toHaveText("“kept” is gone for good.");
  await expect(page.getByText(/^2 canvases · /)).toBeVisible();

  question = answer(page, true);
  await page.getByRole("button", { name: "Delete all forever…" }).click();
  expect(await question).toContain("Delete all 2 canvases on this page forever?");
  await expect(message(page)).toHaveText("2 canvases deleted for good.");
  await page.reload();
  await expect(page.getByText("Nothing here.")).toBeVisible();
});

test("deleting all and restoring one don't get in each other's way", async ({ hubPage: page, hub }) => {
  for (const id of ["apple", "birch", "cedar"]) await remove(page, hub, id);
  await page.goto(`${hub.url}/deleted`);
  const all = page.getByRole("button", { name: "Delete all forever…" });
  const restore = (id) => item(page, id).getByRole("button", { name: "Restore", exact: true });
  // held keeps the next request waiting, until its result is called.
  const held = async (url) => {
    let release;
    const until = new Promise((resolve) => (release = resolve));
    await page.route(url, async (route) => { await until; await route.continue(); }, { times: 1 });
    return release;
  };

  let release = await held("**/restore");
  await restore("apple").click();
  await expect(all).toBeDisabled();
  await expect(restore("birch")).toBeEnabled();
  release();
  await expect(message(page)).toContainText("“apple” is back.");
  await expect(all).toBeEnabled();

  // The first one goes, and the second fails.
  release = await held("**/api/deleted-canvases/*");
  let question = answer(page, true);
  await all.click();
  await question;
  for (const id of ["birch", "cedar"]) await expect(restore(id)).toBeDisabled();
  await expect(all).toBeDisabled();
  await page.route("**/api/deleted-canvases/*", (route) => route.fulfill({ status: 500 }));
  release();
  await expect(message(page)).toContainText("Stopped with 1 canvas left.");
  await expect(page.getByRole("listitem").getByRole("button", { name: "Restore" })).toBeEnabled();
  await expect(all).toBeEnabled();
});

for (const width of [320, 390, 1280]) {
  test(`Recently deleted fits a ${width}px screen`, async ({ hubPage: page, hub }) => {
    await page.setViewportSize({ width, height: 800 });
    await page.goto(hub.url);
    await expect(page.getByRole("link", { name: "Recently deleted" })).toBeInViewport({ ratio: 1 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);

    await replace(page, hub, LONG);
    await page.goto(`${hub.url}/deleted`);
    const card = item(page, LONG).first();
    await card.getByRole("button", { name: "Restore" }).click();
    await expect(card.getByRole("textbox")).toBeFocused();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    for (const name of ["Restore", "Delete forever…", "Restore here", "Cancel"]) {
      const box = await card.getByRole("button", { name, exact: true }).boundingBox();
      expect(box.x + box.width, name).toBeLessThanOrEqual(width);
    }
  });
}
