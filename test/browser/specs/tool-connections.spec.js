// Tool connections on Devices & access, through a real browser: the form's
// navigation to another site's sign-in and back, and the cookie with the
// browser's half of the key, which only a real cookie jar can prove.
import { expect, test, VIEWPORTS } from "../lib/fixtures.js";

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

test("personal servers and dismissed suggestions belong to the account", async ({ hub, hubPage: page, browser }) => {
  await page.goto(`${hub.url}/tokens`);
  const api = `${hub.url}/api/tool-connections`;
  const settings = await (await page.request.get(api)).json();
  const spec = { name: "personal-notes", url: "https://mcp.example.com/mcp", auth: "oauth", issuer: "https://auth.example.com", client_id: "my-public-client" };
  const refused = await page.request.post(api, {
    headers: { Origin: "https://elsewhere.example", "X-Scrim-Settings": settings.settings_token },
    data: spec,
  });
  expect(refused.status()).toBe(403);
  const missing = await page.request.post(api, { headers: { Origin: hub.url }, data: spec });
  expect(missing.status()).toBe(400);
  await page.getByText("Add a server", { exact: true }).click();
  await page.getByLabel("Server name").fill("personal-notes");
  await page.getByLabel("Authentication").selectOption("none");
  await expect(page.getByLabel("Authorization server issuer URL")).toBeDisabled();
  await page.getByLabel("Authentication").selectOption("oauth");
  await expect(page.locator("#tool-callback")).toHaveText(`${hub.url}/tool-connections/personal-notes/callback`);
  await page.getByLabel("MCP endpoint URL").fill("https://mcp.example.com/mcp");
  await page.getByLabel("Authorization server issuer URL").fill("https://auth.example.com");
  await page.getByLabel("Public client ID").fill("my-public-client");
  await page.getByRole("button", { name: "Add server", exact: true }).click();
  const personal = page.locator('[data-tool="personal-notes"]');
  await expect(personal).toContainText("Personal server");
  const listed = await (await page.request.get(api)).json();
  const original = listed.servers.find(({ name }) => name === spec.name);
  await expect(personal.getByRole("button", { name: "Connect personal-notes" })).toBeVisible();

  const suggested = page.locator('[data-tool="notes"]');
  await suggested.getByRole("button", { name: "Dismiss notes" }).click();
  await expect(suggested).toHaveCount(0);
  await page.reload();
  await expect(suggested).toHaveCount(0);
  await expect(personal).toBeVisible();

  const other = await hub.signIn(browser, "another-person");
  try {
    await other.goto(`${hub.url}/tokens`);
    await expect(other.locator('[data-tool="notes"]')).toBeVisible();
    await expect(other.locator('[data-tool="personal-notes"]')).toHaveCount(0);
    const stale = await other.request.post(api, {
      headers: { Origin: hub.url, "X-Scrim-Settings": settings.settings_token },
      data: spec,
    });
    expect(stale.status()).toBe(409);
  } finally {
    await other.context().close();
    await hub.toolServer();
  }

  await page.getByText("Dismissed suggestions", { exact: true }).click();
  await page.getByRole("button", { name: "Restore notes", exact: true }).click();
  await expect(suggested).toBeVisible();
  await personal.getByRole("button", { name: "Remove personal-notes" }).click();
  await expect(personal).toHaveCount(0);

  const addedAgain = await page.request.post(api, {
    headers: { Origin: hub.url, "X-Scrim-Settings": settings.settings_token },
    data: spec,
  });
  expect(addedAgain.status()).toBe(204);
  const stale = await page.request.delete(`${api}/${spec.name}/registry`, {
    headers: { Origin: hub.url, "X-Scrim-Settings": original.settings_token },
  });
  expect(stale.status()).toBe(409);
  await page.reload();
  await expect(personal).toBeVisible();
  await personal.getByRole("button", { name: "Remove personal-notes" }).click();
  await expect(personal).toHaveCount(0);
});

test("agent discovery reflects enabled tools without giving the browser agent access", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "connector-reader");
  try {
    const token = await hub.mintToken(page, "connector reader");
    await page.goto(`${hub.url}/tokens`);
    const card = page.locator('[data-tool="notes"]');
    await card.getByRole("button", { name: "Connect notes", exact: true }).click();
    const tool = card.getByRole("checkbox", { name: "notes.search", exact: true });
    await expect(tool).toBeChecked();
    await tool.uncheck();
    await expect(result(page)).toHaveText("Disabled notes.search on notes.");
    await page.reload();
    await expect(tool).toBeVisible();
    await expect(tool).not.toBeChecked();

    const api = `${hub.url}/api/connected-servers`;
    const resp = await fetch(api, { headers: { Authorization: `Bearer ${token}` } });
    expect(resp.ok).toBe(true);
    const body = await resp.json();
    const server = body.servers.find(({ name }) => name === "notes");
    expect(server).toMatchObject({ tools: ["notes.list"] });
    expect(Object.keys(server).sort()).toEqual(["auth", "issuer", "name", "tools", "transport", "url"]);
    expect((await page.request.get(api, { maxRedirects: 0 })).ok()).toBe(false);
    expect((await fetch(api, { headers: hub.auth(), redirect: "manual" })).ok).toBe(false);

    await tool.check();
    await expect(result(page)).toHaveText("Enabled notes.search on notes.");
    const enabled = await fetch(api, { headers: { Authorization: `Bearer ${token}` } });
    expect((await enabled.json()).servers.find(({ name }) => name === "notes").tools).toContain("notes.search");
  } finally {
    await page.context().close();
    await hub.toolServer();
  }
});

test("an older tool check cannot undo a newer tool setting in the UI", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "connector-race-reader");
  let release;
  const blocked = new Promise((resolve) => { release = resolve; });
  try {
    await page.goto(`${hub.url}/tokens`);
    const card = page.locator('[data-tool="notes"]');
    await card.getByRole("button", { name: "Connect notes", exact: true }).click();
    const tool = card.getByRole("checkbox", { name: "notes.search", exact: true });
    await expect(tool).toBeChecked();
    await expect(card).toContainText("2 read-only tools");

    let hasOldCheck = false;
    await page.route("**/api/tool-connections/notes/check", async (route) => {
      const old = await route.fetch();
      hasOldCheck = true;
      await blocked;
      await route.fulfill({ response: old });
    }, { times: 1 });
    await card.getByRole("button", { name: "Refresh tools" }).click();
    await expect.poll(() => hasOldCheck).toBe(true);
    await tool.focus();
    await page.keyboard.press("Space");
    await expect(result(page)).toHaveText("Disabled notes.search on notes.");
    await expect(card).toContainText("1 read-only tool");
    const finished = page.waitForResponse("**/api/tool-connections/notes/check");
    release();
    await finished;
    await expect(tool).not.toBeChecked();
    await expect(tool).toBeFocused();
    await expect(card).toContainText("1 read-only tool");
  } finally {
    release();
    await page.context().close();
    await hub.toolServer();
  }
});

test("a tab refreshes tool counts when its signed-in account changes", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "first-connector-reader");
  const notes = (tab) => tab.locator('[data-tool="notes"]');
  const connect = (tab) => notes(tab).getByRole("button", { name: "Connect notes", exact: true }).click();
  let other;
  try {
    await page.goto(`${hub.url}/tokens`);
    await connect(page);
    await expect(notes(page)).toContainText("2 read-only tools");

    other = await hub.signIn(browser, "other-connector-reader");
    await other.goto(`${hub.url}/tokens`);
    await connect(other);
    await notes(other).getByRole("checkbox", { name: "notes.search", exact: true }).uncheck();
    await expect(notes(other)).toContainText("1 read-only tool");

    await page.context().addCookies(await other.context().cookies());
    await page.bringToFront();
    await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
    await expect(notes(page)).toContainText("1 read-only tool");
    await expect(notes(page).getByRole("checkbox", { name: "notes.search", exact: true })).not.toBeChecked();
  } finally {
    await page.context().close();
    await other?.context().close();
    await hub.toolServer();
  }
});

// signIn opens the page in a browser with a session of its own.
async function signIn(browser, hub) {
  const page = await (await browser.newContext()).newPage();
  await page.goto(`${hub.url}/tokens`);
  return { page, notes: page.locator('[data-tool="notes"]') };
}

test("signing out ends the connection, and another browser never had it", async ({ hub, browser }) => {
  const [one, two] = [await signIn(browser, hub), await signIn(browser, hub)];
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
  await page.getByRole("button", { name: "Disconnect notes", exact: true }).click();
  await expect(card).toContainText("Not connected");
});

const result = (page) => page.locator("#tool-connections").getByRole("status");

test("coming back from a sign-in lands on its result, however late the lists above load", async ({ hub, hubPage: page }) => {
  await page.setViewportSize(VIEWPORTS.phone);
  // As in a browser that lets content above push the page down.
  await page.addInitScript(() => {
    addEventListener("DOMContentLoaded", () => document.documentElement.style.setProperty("overflow-anchor", "none"));
  });
  let release;
  const held = new Promise((resolve) => (release = resolve));
  await page.route("**/api/sessions", async (route) => {
    await held;
    const now = new Date().toISOString();
    const session = { id: "x", user_agent: "", created_at: now, last_seen: now, expires_at: now };
    await route.fulfill({ json: Array(12).fill(session) });
  });
  await page.goto(`${hub.url}/tokens?tool=notes&result=denied#tool-connections`);
  await expect(result(page)).toHaveText("The sign-in to notes was cancelled or refused. Nothing changed.");
  await expect(page.locator('[data-tool="notes"]')).toBeVisible();
  release();
  await expect(page.locator("#session-list .card")).toHaveCount(12);
  await expect(result(page)).toBeInViewport();
  await expect(result(page)).toBeFocused();

  // Somebody who has moved on is left where they are.
  const summary = page.getByText("What revoking an agent does");
  await summary.focus();
  await page.locator("#session-list").evaluate((el) => el.append(...Array.from({ length: 5 }, () => el.firstChild.cloneNode(true))));
  await expect(page.locator("#session-list .card")).toHaveCount(17);
  await expect(summary).toBeFocused();

  await page.goto(`${hub.url}/tokens?tool=notes&result=failed#tool-connections`);
  await expect(result(page)).toContainText("Couldn't connect to notes.");
});

test("a sign-in that takes a while to open says so", async ({ hub, hubPage: page }) => {
  const card = page.locator('[data-tool="notes"]');
  await page.goto(`${hub.url}/tokens`);
  // What the page shows until the hub answers, which here it never gets to.
  await page.evaluate(() => addEventListener("submit", (e) => e.preventDefault()));
  await page.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(card).toContainText("Opening its sign-in…");
  await expect(result(page)).toHaveText("Opening the sign-in to notes…");
});

test("disconnecting by keyboard keeps its place and says what happened", async ({ hub, hubPage: page }) => {
  const connect = page.getByRole("button", { name: "Connect notes", exact: true });
  const disconnect = page.getByRole("button", { name: "Disconnect notes", exact: true });
  const card = page.locator('[data-tool="notes"]');
  await page.goto(`${hub.url}/tokens`);
  await connect.click();
  // A route set while the browser is still coming back may not hold for the page.
  await expect(result(page)).toHaveClass(/shown/);

  // The hub, or a proxy in front of it, didn't do it.
  await page.route("**/api/tool-connections/notes", (route) => route.fulfill({ status: 502, body: "Bad Gateway" }));
  await disconnect.focus();
  await page.keyboard.press("Enter");
  await expect(card).toContainText("Couldn't disconnect. Try again.");
  await expect(result(page)).toHaveText("notes: Couldn't disconnect. Try again.");
  await expect(disconnect).toBeFocused();

  // It did, and couldn't write that down: there is nothing to try again.
  await page.unroute("**/api/tool-connections/notes");
  await page.route("**/api/tool-connections/notes", async (route) => {
    await route.fetch();
    await route.fulfill({ status: 503, json: { error: "tool connections are unavailable" } });
  });
  await page.keyboard.press("Enter");
  await expect(card).toContainText("Disconnected, but the hub couldn't delete the saved sign-in yet.");
  await expect(connect).toBeFocused();

  await page.unroute("**/api/tool-connections/notes");
  await connect.click();
  await expect(result(page)).toHaveClass(/shown/);
  await expect(card).toContainText("2 read-only tools");
  let releaseCheck;
  const pendingCheck = new Promise((resolve) => { releaseCheck = resolve; });
  await page.route("**/api/tool-connections/notes/check", releaseCheck, { times: 1 });
  await card.getByRole("button", { name: "Refresh tools" }).click();
  const check = await pendingCheck;
  await page.route("**/api/tool-connections", async (route) => {
    const list = await route.fetch();
    await check.fulfill({ status: 409 });
    await route.fulfill({ response: list });
  }, { times: 1 });
  await disconnect.focus();
  await page.keyboard.press("Enter");
  await expect(result(page)).toHaveText("Disconnected from notes.");
  // The card shows it, so the sign-in's banner, or its error colour, goes.
  await expect(result(page)).not.toHaveClass(/shown/);
  await expect(connect).toBeFocused();

  // Connect is now where Disconnect was: a double click there only disconnects.
  const requests = [];
  page.on("request", (request) => requests.push(request.url()));
  await connect.dispatchEvent("click", { detail: 2 });
  await expect(card).not.toContainText("Opening its sign-in…");
  expect(requests.filter((url) => url.endsWith("/connect"))).toEqual([]);
});

test("a tab left open shows what changed in another one", async ({ hub, hubPage: page }) => {
  await page.goto(`${hub.url}/tokens`);
  const card = page.locator('[data-tool="notes"]');
  await expect(card).toContainText("Not connected");
  const other = await page.context().newPage();
  await other.goto(`${hub.url}/tokens`);
  await other.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(result(other)).toHaveText("Connected to notes.");
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(card).toContainText("Connected just now");
  await page.getByRole("button", { name: "Disconnect notes", exact: true }).click();
  await expect(card).toContainText("Not connected");
});

test("a browser that is signed out, or signed in too long ago, is told the way on", async ({ hub, browser }) => {
  const { page, notes } = await signIn(browser, hub);
  await page.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(notes).toContainText("2 read-only tools");
  await page.context().clearCookies({ name: "scrim_session" });
  await page.getByRole("button", { name: "Disconnect notes", exact: true }).click();
  await expect(page.locator("#tool-list")).toContainText("You're signed out of scrim in this browser.");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(notes).toContainText("Not connected");

  // As if it had signed in before the hub had tool servers.
  await page.context().clearCookies({ name: "scrim_tools" });
  await page.reload();
  await expect(notes).toContainText("Not connected");
  await expect(notes.getByRole("button", { name: "Connect notes", exact: true })).toHaveCount(0);
  await page.getByRole("button", { name: "Sign out of scrim", exact: true }).click();
  await page.waitForURL((url) => url.origin !== hub.url); // the provider's own sign-out
  await page.goto(`${hub.url}/tokens`);
  await expect(notes.getByRole("button", { name: "Connect notes" })).toBeVisible();
  await page.context().close();
});
