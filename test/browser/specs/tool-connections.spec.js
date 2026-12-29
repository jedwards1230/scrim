// Tool connections on Devices & access, through a real browser: the form's
// navigation to another site's sign-in and back, and the cookie with the
// browser's half of the key, which only a real cookie jar can prove.
import { expect, test } from "../lib/fixtures.js";

test.use({ hubTools: { notes: ["notes.search", "notes.list"], "notes-more": ["notes.search", "write"] } });

test("connecting, reloading, restarting the hub and disconnecting", async ({ hub, hubPage: page }) => {
  const section = page.locator("#tool-connections");
  const card = (name) => section.locator(`[data-tool="${name}"]`);
  await page.goto(`${hub.url}/tokens`);
  await expect(card("notes")).toContainText("Not connected");

  await section.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(section.getByRole("status")).toHaveText("Connected to notes.");
  await expect(card("notes")).toContainText("2 read-only tools");
  await expect(card("notes-more")).toContainText("Not connected");
  expect(new URL(page.url()).search).toBe("");

  // "write" is there, and not marked read-only.
  await section.getByRole("button", { name: "Connect notes-more", exact: true }).click();
  await expect(card("notes-more")).toContainText("1 read-only tool. 1 more can't be used");

  // Script never sees the browser's half of the key.
  const key = (await page.context().cookies()).find(({ name }) => name === "scrim_tools");
  expect(key).toMatchObject({ httpOnly: true, sameSite: "Lax" });
  expect(await page.evaluate(() => document.cookie)).not.toContain("scrim_tools");

  await hub.restart();
  await page.reload();
  await expect(card("notes")).toContainText("2 read-only tools");

  await section.getByRole("button", { name: "Disconnect notes", exact: true }).click();
  await expect(card("notes")).toContainText("Not connected");
  await expect(card("notes-more")).toContainText("1 read-only tool. 1 more can't be used");
});

test("signing out ends the connection, and another browser never had it", async ({ hub, browser }) => {
  const signIn = async () => {
    const page = await (await browser.newContext()).newPage();
    await page.goto(`${hub.url}/tokens`);
    return { page, notes: page.locator('[data-tool="notes"]') };
  };
  const [one, two] = [await signIn(), await signIn()];
  await one.page.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(one.notes).toContainText("read-only tools");
  await two.page.reload();
  await expect(two.notes).toContainText("Not connected");

  const cookies = await one.page.context().cookies();
  await one.page.evaluate(() => fetch("/auth/logout", { method: "POST", redirect: "manual" }));
  expect((await one.page.context().cookies()).map(({ name }) => name)).not.toContain("scrim_tools");
  // The old cookies, as a thief would have kept them.
  await one.page.context().addCookies(cookies);
  expect((await one.page.request.get(`${hub.url}/api/tool-connections`, { maxRedirects: 0 })).status()).toBe(401);
  for (const { page } of [one, two]) await page.context().close();
});

test("an answer that isn't the hub's own JSON reads as an error, not as a parser's", async ({ hub, hubPage: page }) => {
  const card = page.locator('[data-tool="notes"]');
  await page.goto(`${hub.url}/tokens`);
  await page.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(card).toContainText("2 read-only tools");
  await page.route("**/api/tool-connections/notes/check", (route) => route.fulfill({ status: 502, contentType: "text/plain", body: "Bad Gateway" }));
  await page.reload();
  await expect(card).toContainText("Couldn't check its tools: HTTP 502.");
});
