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
  const listed = (await (await page.request.get(`${hub.url}/api/tool-connections`)).json()).servers;
  await expect(card("notes").getByText(listed.find(({ name }) => name === "notes").url, { exact: true })).toBeVisible();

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
  // Setting it up by hand, after the hub couldn't work it out.
  await page.route("**/api/tool-connections/inspect", (route) => route.fulfill({ status: 502, json: { error: "it did not answer in time" } }));
  await page.getByRole("button", { name: "Add a server", exact: true }).click();
  await page.getByLabel("Server address").fill("mcp.example.com/mcp");
  await page.getByRole("button", { name: "Continue", exact: true }).click();
  await expect(page.getByRole("alert")).toHaveText("Couldn't set up this address: it did not answer in time.");
  await page.getByRole("button", { name: "Set it up by hand", exact: true }).click();
  await expect(page.getByLabel("Name", { exact: true })).toHaveValue("example");
  await page.getByLabel("Name", { exact: true }).fill("personal-notes");
  await page.getByLabel("Authentication").selectOption("none");
  await expect(page.locator("#tool-issuer")).toBeDisabled();
  await expect(page.locator("#tool-issuer")).toBeHidden();
  await page.getByLabel("Authentication").selectOption("oauth");
  await expect(page.locator("#tool-callback")).toHaveText(`${hub.url}/tool-connections/personal-notes/callback`);
  await page.getByLabel("Authorization server issuer URL").fill("https://auth.example.com");
  await page.getByLabel("Public client ID").fill("my-public-client");
  // What was typed there counts, and so stays in sight.
  await page.getByText("Sign-in settings", { exact: true }).click();
  await expect(page.locator("#tool-issuer")).toBeHidden();
  await expect(page.getByLabel("Public client ID")).toHaveValue("my-public-client");
  await expect(page.getByLabel("Public client ID")).toBeVisible();
  await page.getByRole("button", { name: "Add server", exact: true }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const personal = page.locator('[data-tool="personal-notes"]');
  await expect(personal).toContainText("Added by you");
  const listed = await (await page.request.get(api)).json();
  const original = listed.servers.find(({ name }) => name === spec.name);
  expect(original.url).toBe(spec.url);
  await expect(personal.getByRole("button", { name: "Connect personal-notes" })).toBeFocused();

  const suggested = page.locator('[data-tool="notes"]');
  await manage(suggested);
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
  await manage(personal);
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
  await manage(personal);
  await personal.getByRole("button", { name: "Remove personal-notes" }).click();
  await expect(personal).toHaveCount(0);
});

test("adding a server takes its address, and the hub finds out the rest", async ({ hub, hubPage: page }) => {
  const dialog = page.getByRole("dialog", { name: "Add a server" });
  const address = page.getByLabel("Server address");
  const next = dialog.getByRole("button", { name: "Continue", exact: true });
  const asked = [];
  let answer = { auth: "oauth", issuer: "https://auth.example.com/team", needs_client_id: true };
  await page.route("**/api/tool-connections/inspect", async (route) => {
    asked.push(route.request().postDataJSON());
    await route.fulfill({ json: answer });
  });
  await page.goto(`${hub.url}/tokens`);
  await page.getByRole("button", { name: "Add a server", exact: true }).click();
  await expect(address).toBeFocused();
  await expect(dialog.getByLabel("Name", { exact: true })).toBeHidden();

  // "notes" is taken. The service wants scrim registered by hand.
  await address.fill("gateway.example.com/notes/mcp");
  await page.keyboard.press("Enter");
  await expect(dialog).toContainText("You'll sign in at auth.example.com.");
  expect(asked).toEqual([{ url: "https://gateway.example.com/notes/mcp" }]);
  await expect(dialog.getByLabel("Name", { exact: true })).toHaveValue("notes-2");
  await expect(dialog.getByLabel("Public client ID")).toBeFocused();
  await expect(page.locator("#tool-callback")).toHaveText(`${hub.url}/tool-connections/notes-2/callback`);
  let adds = 0;
  page.on("request", (request) => { if (request.method() === "POST" && request.url().endsWith("/api/tool-connections")) adds++; });
  await page.keyboard.press("Enter");
  await expect(dialog).toBeVisible();
  expect(adds).toBe(0); // it asks for the client ID first

  // A sign-in scrim can't use is said at once, with no way around it.
  answer = { auth: "oauth", issuer: "https://auth.example.com", needs_client_id: false, problem: "its issuer does not publish a signing key set" };
  await address.fill("https://weak.example.com/mcp");
  await next.click();
  await expect(dialog.getByRole("alert")).toContainText("This server can't be added: its issuer does not publish a signing key set.");
  await expect(dialog.getByRole("button", { name: "Set it up by hand" })).toBeHidden();
  await expect(dialog.getByLabel("Name", { exact: true })).toBeHidden();

  // Nor is there one left from an earlier try that failed for another reason.
  const inspect = "**/api/tool-connections/inspect";
  await page.route(inspect, (route) => route.fulfill({ status: 502, json: { error: "it did not answer in time" } }), { times: 1 });
  await address.fill("https://weak.example.com/mcp/");
  await next.click();
  await expect(dialog.getByRole("button", { name: "Set it up by hand" })).toBeVisible();
  await dialog.getByRole("button", { name: "Try again" }).click();
  await expect(dialog.getByRole("alert")).toContainText("This server can't be added");
  await expect(dialog.getByRole("button", { name: "Set it up by hand" })).toBeHidden();

  // Another address starts over, with nothing of the first one's sign-in.
  await address.fill("https://mcp.weather.example/mcp");
  await expect(dialog.getByLabel("Name", { exact: true })).toBeHidden();
  await expect(page.locator("#tool-issuer")).toHaveValue("");
  answer = { auth: "none", needs_client_id: false };
  await next.click();
  await expect(dialog).toContainText("It answers without a sign-in.");
  await expect(dialog.getByLabel("Name", { exact: true })).toHaveValue("weather");
  await expect(dialog.getByLabel("Public client ID")).toBeHidden();
  // A name cut short still ends as the hub wants it, and one that doesn't is refused here.
  await address.fill("https://example.com/abcdefghij-abcdefghij-abcdefghij-ab-tools");
  await next.click();
  const name = dialog.getByLabel("Name", { exact: true });
  await expect(name).toHaveValue("abcdefghij-abcdefghij-abcdefghij-ab");
  expect(await name.evaluate((el) => el.checkValidity())).toBe(true);
  await name.fill("notes-");
  expect(await name.evaluate((el) => el.checkValidity())).toBe(false);
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);

  // Opened again, it is empty.
  await page.getByRole("button", { name: "Add a server", exact: true }).click();
  await expect(address).toHaveValue("");
  answer = { auth: "oauth", issuer: "https://auth.example.com", needs_client_id: false };
  await address.fill("https://gateway.example.com/tasks");
  await next.click();
  await expect(dialog.getByLabel("Public client ID")).toBeHidden();
  await dialog.getByRole("button", { name: "Add server", exact: true }).click();
  await expect(result(page)).toHaveText("Added tasks. Connect it to sign in.");
  const card = page.locator('[data-tool="tasks"]');
  await expect(card).toContainText("https://gateway.example.com/tasks");
  await manage(card);
  await card.getByRole("button", { name: "Remove tasks" }).click();
  await expect(card).toHaveCount(0);
});

test("an answer about an address that was changed since is dropped", async ({ hub, hubPage: page }) => {
  let release;
  const held = new Promise((resolve) => (release = resolve));
  let arrived;
  const asked = new Promise((resolve) => (arrived = resolve));
  await page.route("**/api/tool-connections/inspect", async (route) => {
    arrived();
    await held;
    await route.fulfill({ json: { auth: "none", needs_client_id: false } }).catch(() => {});
  });
  await page.goto(`${hub.url}/tokens`);
  await page.getByRole("button", { name: "Add a server", exact: true }).click();
  await page.getByLabel("Server address").fill("https://one.example.com/mcp");
  await page.keyboard.press("Enter");
  await asked;
  await expect(page.getByRole("button", { name: "Checking…" })).toBeVisible();
  await page.getByLabel("Server address").fill("https://two.example.com/mcp");
  release();
  await expect(page.getByRole("button", { name: "Continue", exact: true })).toBeVisible();
  await expect(page.getByLabel("Name", { exact: true })).toBeHidden();
  await expect(page.getByRole("alert")).toHaveCount(0);
});

test("a list of tools says which ones run without a question", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "mixed-tools-reader");
  const tools = [
    { name: "read_note", enabled: true, confirm: false },
    { name: "write_note", enabled: true, confirm: true },
  ];
  try {
    await page.route("**/api/tool-connections", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      body.servers.find(({ name }) => name === "notes").tools = tools;
      await route.fulfill({ response, json: body });
    });
    await page.goto(`${hub.url}/tokens`);
    const card = page.locator('[data-tool="notes"]');
    await expect(card).toContainText("2 tools");
    await manage(card);
    await expect(card).toContainText("except the ones marked “won't ask”");
    await expect(card.locator("label", { hasText: "read_note" })).toContainText("won't ask");
    await expect(card.locator("label", { hasText: "write_note" })).not.toContainText("won't ask");
  } finally {
    await page.context().close();
  }
});

test("a long list of tools can be searched, and keeps its place", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "many-tools-reader");
  const tools = Array.from({ length: 200 }, (_, i) => ({ name: `tool_${String(i + 1).padStart(3, "0")}`, enabled: true, confirm: true }));
  try {
    await page.route("**/api/tool-connections", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      body.servers.find(({ name }) => name === "notes").tools = tools;
      await route.fulfill({ response, json: body });
    });
    await page.route("**/api/tool-connections/notes/tools", async (route) => {
      const { tool, enabled } = route.request().postDataJSON();
      tools.find(({ name }) => name === tool).enabled = enabled;
      await route.fulfill({ status: 204 });
    });
    await page.goto(`${hub.url}/tokens`);
    const card = page.locator('[data-tool="notes"]');
    await expect(card).toContainText("200 tools");
    await expect(card.getByRole("checkbox")).toHaveCount(0);
    await manage(card);
    await expect(card.getByRole("checkbox")).toHaveCount(200);
    const last = card.getByRole("checkbox", { name: "tool_200" });
    await last.uncheck();
    await expect(card).toContainText("200 tools, 1 turned off");
    await expect(last).toBeFocused();
    await expect(last).toBeInViewport();
    await last.check();
    await expect(card).not.toContainText("turned off");
    await card.getByRole("searchbox").fill("_19");
    await expect(card.getByRole("checkbox")).toHaveCount(10);
    await card.getByRole("checkbox", { name: "tool_195" }).uncheck();
    await expect(card).toContainText("200 tools, 1 turned off");
    await expect(card.getByRole("checkbox")).toHaveCount(10);
    await expect(card.getByRole("checkbox", { name: "tool_195" })).toBeFocused();
    await expect(card.getByRole("checkbox", { name: "tool_195" })).not.toBeChecked();
  } finally {
    await page.context().close();
    await hub.toolServer();
  }
});

test("agent discovery reflects enabled tools without giving the browser agent access", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "connector-reader");
  try {
    const token = await hub.mintToken(page, "connector reader");
    await page.goto(`${hub.url}/tokens`);
    const card = page.locator('[data-tool="notes"]');
    await card.getByRole("button", { name: "Connect notes", exact: true }).click();
    await expect(result(page)).toHaveText("Connected to notes.");
    await manage(card);
    const tool = card.getByRole("checkbox", { name: "notes.search", exact: true });
    await expect(tool).toBeChecked();
    await tool.uncheck();
    await expect(result(page)).toHaveText("Disabled notes.search on notes.");
    await page.reload();
    await manage(card);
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
    await expect(result(page)).toHaveText("Connected to notes.");
    await manage(card);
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
    await card.getByRole("button", { name: "Refresh tools of notes" }).click();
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
    await manage(notes(other));
    await notes(other).getByRole("checkbox", { name: "notes.search", exact: true }).uncheck();
    await expect(notes(other)).toContainText("1 read-only tool");

    await page.context().addCookies(await other.context().cookies());
    await page.bringToFront();
    await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
    await expect(notes(page)).toContainText("1 read-only tool");
    await manage(notes(page));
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

const manage = (card) => card.getByRole("button", { name: "Manage" }).click();
const result = (page) => page.locator("#tool-connections").getByRole("status");

test("coming back from a sign-in lands on its result, however late the other lists load", async ({ hub, hubPage: page }) => {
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
  await page.goto(`${hub.url}/tokens?tool=notes&result=denied`);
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

  await page.goto(`${hub.url}/tokens?tool=notes&result=failed`);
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
  await manage(card);
  await card.getByRole("button", { name: "Refresh tools of notes" }).click();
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

test("a browser that is signed out is told so, and can sign in from there", async ({ hub, browser }) => {
  const { page, notes } = await signIn(browser, hub);
  await page.getByRole("button", { name: "Connect notes", exact: true }).click();
  await expect(notes).toContainText("2 read-only tools");
  await page.context().clearCookies({ name: "scrim_session" });
  await page.getByRole("button", { name: "Disconnect notes", exact: true }).click();
  await expect(page.locator("#tool-list")).toContainText("You're signed out of scrim in this browser.");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(notes).toContainText("Not connected");
  await page.context().close();
});

test("Connect signs in to scrim first where the browser has no key, and then goes on", async ({ hub, browser }) => {
  const { page, notes } = await signIn(browser, hub);
  const connect = notes.getByRole("button", { name: "Connect notes", exact: true });
  const connects = [];
  page.on("request", (request) => { if (request.url().endsWith("/connect")) connects.push(request.url()); });
  // As if it had signed in before the hub had tool servers.
  const forget = async () => {
    await page.context().clearCookies({ name: "scrim_tools" });
    await page.reload();
    await expect(notes).toContainText("Not connected");
  };
  await forget();
  await connect.click();
  await expect(result(page)).toHaveText("Connected to notes.");
  await expect(notes).toContainText("2 read-only tools");
  expect(connects).toHaveLength(1);

  // It goes on once: a later visit, or an address from elsewhere, starts nothing.
  await page.getByRole("button", { name: "Disconnect notes", exact: true }).click();
  await expect(notes).toContainText("Not connected");
  await page.goto(`${hub.url}/tokens?tool=notes&result=sign-in`);
  await expect(result(page)).toContainText("needs a fresh sign-in to scrim first");
  await expect(connect).toBeVisible();
  expect(connects).toHaveLength(1);

  // A sign-in that didn't happen is said, and doesn't go in circles.
  await forget();
  // WebKit's driver can't answer with a redirect.
  await page.route("**/auth/login?*", (route) => route.fulfill({ contentType: "text/html", body: '<script>location.replace("/tokens")</script>' }));
  await connect.click();
  await expect(result(page)).toContainText("The sign-in to scrim didn't finish, so notes isn't connected.");
  await expect(connect).toBeVisible();
  expect(connects).toHaveLength(1);

  // Nor does it go on long after.
  await page.evaluate(() => sessionStorage.setItem("scrim-connect", JSON.stringify({ name: "notes", at: Date.now() - 3600000 })));
  await page.reload();
  await expect(connect).toBeVisible();
  await expect(result(page)).toHaveText("");
  await page.context().close();
});

test("the list can be sorted, remembers how, and holds still in between", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "sorting-reader");
  const states = { "box-10": "", "box-2": "2026-01-02T00:00:00Z", alpha: "", zulu: "2026-01-03T00:00:00Z" };
  await page.route("**/api/tool-connections", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    body.servers = Object.entries(states).map(([name, at]) => ({
      ...body.servers[0], name, state: at ? "connected" : "disconnected", connected_at: at || undefined,
    }));
    await route.fulfill({ response, json: body });
  });
  await page.route("**/check", (route) => route.fulfill({ json: { listed: 0, usable: 0, tools: [] } }));
  const names = () => page.locator("#tool-list [data-tool]").evaluateAll((cards) => cards.map((card) => card.dataset.tool));
  const sort = page.getByLabel("Sort by");
  await page.goto(`${hub.url}/tokens`);
  await expect(page.locator("#tool-count")).toHaveText("2 of 4 ready to use");
  expect(await names()).toEqual(["box-2", "zulu", "alpha", "box-10"]);

  // What connects or disconnects meanwhile stays where it is.
  states["box-2"] = "";
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(page.locator("#tool-count")).toHaveText("1 of 4 ready to use");
  expect(await names()).toEqual(["box-2", "zulu", "alpha", "box-10"]);

  await sort.selectOption("Name");
  expect(await names()).toEqual(["alpha", "box-2", "box-10", "zulu"]);
  states["box-10"] = "2026-01-04T00:00:00Z";
  await page.reload();
  await expect(sort).toHaveValue("name");
  await expect(page.locator("#tool-count")).toHaveText("2 of 4 ready to use");
  expect(await names()).toEqual(["alpha", "box-2", "box-10", "zulu"]);
  await sort.selectOption("Recently connected");
  expect(await names()).toEqual(["box-10", "zulu", "alpha", "box-2"]);
  await page.context().close();
  await hub.toolServer();
});
