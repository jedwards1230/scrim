// The app that show_versions opens in a chat, against a real hub and a real
// `scrim mcp`, framed the way a strict chat app frames it.
import { gzipSync } from "node:zlib";

import { mcpRequest, openApp } from "../lib/chat.js";
import { expect, test, trackErrors, VIEWPORTS } from "../lib/fixtures.js";

const plan = { "index.html": "<!doctype html>\n<title>Plan</title>\n<h1>Kitchen</h1>\n<p>Two stools</p>\n", "logo.bin": "\u0000" };

test.use({
  canvases: { restore: plan, raced: plan, viewed: plan, words: plan, crowded: plan, none: plan, minute: plan, reopened: plan },
  hubRoles: { viewed: "viewer" },
});

const button = (app, name) => app.getByRole("button", { name, exact: true });
const pane = (app) => app.locator(".pane");

async function call(hub, name, args) {
  const result = await mcpRequest(hub.mcpURL, "tools/call", { name, arguments: args });
  expect(result.isError, `${name}: ${result.content?.[0]?.text}`).toBeFalsy();
  return result;
}
const read = async (hub, id, file = "index.html") => (await call(hub, "read_file", { id, path: file })).content[0].text;

// change writes the page and names the version it replaces, so the hub keeps
// the old one and who changed it.
async function change(hub, id, content, more = {}) {
  const { version } = (await call(hub, "list_files", { id })).structuredContent;
  await call(hub, "write_file", { id, path: "index.html", content, expected_version: version, ...more });
}

test("a person compares an old version with now, restores it and undoes that", async ({ page, mcpHub: hub }) => {
  const errors = trackErrors(page);
  const old = plan["index.html"];
  const now = old.replace("Two stools", "Four <b>stools</b>");
  await call(hub, "snap", { id: "restore", label: "for-mara" });
  await change(hub, "restore", now);
  const { app } = await openApp(page, hub.mcpURL, "show_versions", { id: "restore" });

  const newest = app.getByRole("button", { name: /Before Chat changed index\.html/ });
  await expect(newest).toHaveAttribute("aria-pressed", "true");
  await expect(app.getByRole("button", { name: /Saved as "for-mara"/ })).toHaveAttribute("aria-pressed", "false");
  await expect(pane(app)).toContainText("1 place in index.html is different now.");
  await expect(pane(app).locator("del")).toHaveText(["<p>Two stools</p>"]);
  await button(app, "Now").click();
  await expect(pane(app).locator("ins")).toHaveText(["<p>Four <b>stools</b></p>"]);
  await expect(pane(app).locator("b")).toHaveCount(0);

  // Nothing happens before a second, separate yes, and Enter twice isn't one.
  const restore = app.getByRole("button", { name: /^Restore / });
  await restore.focus();
  await page.keyboard.press("Enter");
  await expect(button(app, "Cancel")).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(restore).toBeFocused();
  expect(await read(hub, "restore")).toBe(now);

  await restore.click();
  await button(app, "Replace the page").click();
  await expect(app.getByText(/^Restored the page from .*The one it replaced is saved too\.$/).first()).toBeVisible();
  expect(await read(hub, "restore")).toBe(old);
  await expect(pane(app)).toContainText("index.html is the same now.");
  await expect(app.getByRole("button", { name: /Before Chat restored a version/ })).toBeVisible();

  await button(app, "Undo").click();
  await expect(app.getByText("Put back the page you had.").first()).toBeVisible();
  expect(await read(hub, "restore")).toBe(now);
  await expect(button(app, "Undo")).toHaveCount(0);
  expect(errors).toEqual([]);
});

test("a page that changed meanwhile is not replaced", async ({ page, mcpHub: hub }) => {
  await change(hub, "raced", "second");
  const { app } = await openApp(page, hub.mcpURL, "show_versions", { id: "raced" });
  await app.getByRole("button", { name: /^Restore / }).click();
  await change(hub, "raced", "somebody else's work");
  await button(app, "Replace the page").click();
  await expect(app.getByText("The page changed in the meantime, so nothing was restored. This is how things stand now.").first()).toBeVisible();
  expect(await read(hub, "raced")).toBe("somebody else's work");
  await button(app, "Now").click();
  await expect(pane(app)).toContainText("somebody else's work");
});

test("a lost answer is not called a failure or a success", async ({ page, mcpHub: hub }) => {
  await change(hub, "words", "second");
  let arrives = false;
  const onCall = async (params) => {
    if (params.name !== "revert") return undefined;
    if (arrives) await mcpRequest(hub.mcpURL, "tools/call", params);
    throw new Error("connection lost");
  };
  const { app } = await openApp(page, hub.mcpURL, "show_versions", { id: "words" }, { onCall });
  const tryIt = async () => {
    await app.getByRole("button", { name: /^Restore / }).click();
    await button(app, "Replace the page").click();
  };
  await tryIt();
  await expect(app.getByText("No confirmation came back. The page hasn't changed.").first()).toBeVisible();
  arrives = true;
  await tryIt();
  await expect(app.getByText("No confirmation came back. The page has changed: look at it before you try again.").first()).toBeVisible();
});

test("only people who can edit see older versions", async ({ browser, mcpHub: hub }) => {
  const admin = (path, init = {}) => fetch(`${hub.url}/api/canvases/viewed${path}`, { ...init, headers: { ...hub.auth(), ...init.headers } });
  expect((await admin("/snapshots", { method: "POST", body: '{"label":"kept"}' })).status).toBe(201);
  const role = (as) => hub.grantPerson("viewed", as);
  const calls = [];
  const open = async (options) => (await openApp(await (await browser.newContext()).newPage(), hub.mcpURL, "show_versions", { id: "viewed" }, { onCall: ({ name }) => void calls.push(name), ...options })).app;
  const refusal = "Only people who can edit this page can see its older versions.";
  const locked = await open();
  await expect(locked.locator("#root")).toHaveText(refusal);
  await expect(locked.getByRole("button")).toHaveCount(0);
  await expect.poll(() => calls).toEqual(["show_versions"]);

  // Losing the role hides them in a chat opened again, and refuses the files in one still open.
  await role("editor");
  const old = await call(hub, "show_versions", { id: "viewed" });
  let hold;
  const held = new Promise((resolve) => { hold = resolve; });
  const app = await open({ onCall: async ({ name }) => { if (name === "read_file") await held; } });
  await expect(app.getByRole("group", { name: "Versions" }).getByRole("button")).toHaveText([/Saved as "kept"$/]);
  await role("viewer");
  hold();
  await expect(pane(app)).toHaveText("This version is gone, or you can't edit this page any more.");
  await expect((await open({ result: old })).locator("#root")).toHaveText(refusal);
  await app.getByRole("button", { name: /^Restore / }).click();
  await button(app, "Replace the page").click();
  await expect(app.getByText(refusal)).toBeVisible();
  await expect(app.getByRole("button")).toHaveCount(0);
});

test("versions kept in the same minute can be told apart, also in the question", async ({ page, mcpHub: hub }) => {
  for (const text of ["one", "two", "three", "four", "five"]) await change(hub, "minute", text);
  const { app } = await openApp(page, hub.mcpURL, "show_versions", { id: "minute" });
  const times = app.getByRole("group", { name: "Versions" }).locator("b");
  await expect(times).toHaveCount(5);
  const said = await times.allTextContents();
  expect(new Set(said).size, said.join()).toBe(5);
  await app.getByRole("group", { name: "Versions" }).getByRole("button").nth(2).click();
  await button(app, `Restore ${said[2]}`).click();
  await expect(app.getByText(`with what was there at ${said[2]}?`)).toBeVisible();
  await button(app, "Replace the page").click();
  await expect(app.getByText(`Restored the page from ${said[2]}.`).first()).toBeVisible();
  expect(await read(hub, "minute")).toBe("two");
});

test("a reopened chat shows the versions there are now", async ({ browser, mcpHub: hub }) => {
  const open = async (options) => (await openApp(await (await browser.newContext()).newPage(), hub.mcpURL, "show_versions", { id: "reopened" }, options)).app;
  const old = await mcpRequest(hub.mcpURL, "tools/call", { name: "show_versions", arguments: { id: "reopened" } });
  old.structuredContent.as_of = new Date(Date.now() - 600_000).toISOString();
  await change(hub, "reopened", "second");
  await expect((await open({ result: old })).getByRole("button", { name: /Before Chat changed index\.html/ })).toHaveAttribute("aria-pressed", "true");

  let down = true;
  const late = await open({ result: old, onCall: () => { if (down) throw new Error("connection lost"); } });
  await expect(late.getByText(/^As of .*\d:\d\d\.$/)).toBeVisible();
  down = false;
  await button(late, "Check again").click();
  await expect(late.getByRole("button", { name: /Before Chat changed index\.html/ })).toBeVisible();
  await expect(late.getByText(/^As of/)).toHaveCount(0);
});

test("many versions and long lines stay inside the frame", async ({ page, mcpHub: hub }) => {
  await page.setViewportSize(VIEWPORTS.phone);
  const long = (text) => `<p>${"unbroken".repeat(900)}${text}</p>\n`.repeat(40);
  await change(hub, "crowded", long("before"));
  await change(hub, "crowded", long("after"));
  for (let i = 0; i < 12; i++) await call(hub, "snap", { id: "crowded", label: `${"n".repeat(60)}${i}` });
  await change(hub, "crowded", gzipSync(Buffer.from([0xff, 0xfe])).toString("base64"), { path: "logo.bin", encoding: "gzip+base64" });
  const { app } = await openApp(page, hub.mcpURL, "show_versions", { id: "crowded" });
  const size = () => app.locator("html").evaluate((html) => ({ height: html.scrollHeight, sideways: html.scrollWidth - html.clientWidth }));
  await expect(pane(app)).toContainText("logo.bin isn't text, so it can't be compared here.");
  await button(app, "Show 10 more").click();
  await app.getByRole("button", { name: /Before Chat changed index\.html/ }).first().click();
  await expect(pane(app)).toContainText("before");
  expect((await size()).sideways).toBe(0);
  expect((await size()).height).toBeLessThanOrEqual(1000);
});

test("nothing to show is said, not left blank", async ({ browser, mcpHub: hub }) => {
  const open = async (options, id = "none") => (await openApp(await (await browser.newContext()).newPage(), hub.mcpURL, "show_versions", { id }, options)).app;
  await call(hub, "add", { id: "none", title: "Kitchen plan" });
  await expect((await open()).locator("#root")).toHaveText(/^No earlier versions of Kitchen plan\.One is kept when someone saves it, and when a new version replaces the page\. That hasn't happened here yet\.$/);
  await expect((await open({ result: null })).getByText("This was stopped before it finished.")).toBeVisible();
  await expect((await open({ result: { isError: true, content: [{ type: "text", text: "hub responded 404: gone" }] } })).locator("#root")).toHaveText("This page doesn't exist, or you can't open it.");
  await expect((await open({ result: { content: [], structuredContent: { threads: [] } } })).getByText("Couldn't show the versions.")).toBeVisible();
});
