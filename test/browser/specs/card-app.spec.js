// The app that show_canvas opens in a chat: a page, who can open it, and
// sharing it, against a real hub and a real `scrim mcp`.
import { mcpRequest, openApp } from "../lib/chat.js";
import { expect, test, trackErrors, VIEWPORTS } from "../lib/fixtures.js";

const plan = { "index.html": "<!doctype html><title>Plan</title><h1>Kitchen</h1>" };

test.use({
  canvases: { shared: plan, linked: plan, refused: plan, named: plan, open: plan, crowded: plan, themed: plan, reopened: plan, removed: plan },
  hubRoles: { named: "editor" },
});

const call = async (hub, name, args) => (await mcpRequest(hub.mcpURL, "tools/call", { name, arguments: args })).structuredContent;
const grants = async (hub, id) => (await call(hub, "list_grants", { id })).grants;
const button = (app, name) => app.getByRole("button", { name, exact: true });
const can = { openLinks: {} };

test("the owner shares a page with a person, changes their mind, and shares it with a group", async ({ page, mcpHub: hub }) => {
  const errors = trackErrors(page);
  const { app, links } = await openApp(page, hub.mcpURL, "show_canvas", { id: "shared" }, { can });
  await expect(app.getByText("Only you can open this page.")).toBeVisible();
  await expect(app.locator("body")).not.toContainText("@");
  await button(app, "Open page").click();
  await expect.poll(() => links).toEqual([hub.canvasURL("shared")]);

  await button(app, "Share").click();
  const person = app.getByRole("textbox", { name: "A person's email address" });
  await person.fill("mara");
  await person.press("Enter");
  await expect(app.getByText("Enter the whole email address").first()).toBeVisible();
  await person.fill("mara@example.com");
  await person.press("Enter");
  // The whole address, so a typo is seen before it is shared with.
  await expect(app.getByText("mara@example.com")).toBeVisible();
  await expect(app.getByRole("radio", { name: "View the page" })).toBeFocused();
  await app.getByRole("radio", { name: "View and comment" }).check();
  await button(app, "Share with mara").click();
  await expect(app.getByText("Shared with mara, who can open it after signing in as mara@example.com.").first()).toBeVisible();
  await expect(app.getByText("You and mara can open this page.")).toBeVisible();
  expect(await grants(hub, "shared")).toEqual([{ kind: "user", target: "mara@example.com", role: "commenter", pending: true }]);

  await button(app, "Change access").click();
  await button(app, "Remove access for mara").click();
  await expect(app.getByText("No longer shared with mara.").first()).toBeVisible();
  // A second Enter must not remove whoever moved up.
  await expect(button(app, "‹ Back to page")).toBeFocused();
  expect(await grants(hub, "shared")).toEqual([]);

  await app.getByRole("textbox", { name: "A group's exact name" }).fill("household");
  await button(app, "Share with this group").click();
  await button(app, "Share with everyone in household").click();
  await expect(app.getByText("You and the household group can open this page.")).toBeVisible();
  await button(app, "Change access").click();
  await button(app, "Share with everyone who signs in").click();
  await app.getByRole("radio", { name: "View, comment and change it" }).check();
  await button(app, "Share with everyone who signs in").click();
  await expect(app.getByText("You, the household group and everyone who signs in can open this page.")).toBeVisible();
  expect(await grants(hub, "shared")).toEqual([
    { kind: "group", target: "household", role: "viewer" },
    { kind: "everyone", role: "editor" },
  ]);
  expect(errors).toEqual([]);
});

test("a share link is shown once, works, and goes nowhere but its own box", async ({ page, mcpHub: hub }) => {
  const logged = [];
  page.on("console", (message) => logged.push(message.text()));
  const { app, handed } = await openApp(page, hub.mcpURL, "show_canvas", { id: "linked" }, { can: { ...can, message: {}, updateModelContext: {} } });
  await button(app, "Share").click();
  await button(app, "Make link").click();
  const box = app.getByRole("textbox", { name: "Share link" });
  const address = await box.inputValue();
  expect(address).toMatch(/\/c\/linked\/\?k=.{16,}$/);
  const secret = new URL(address).searchParams.get("k");
  await expect(app.locator("body")).not.toContainText(secret); // Not in what a screen reader is told, either.
  await button(app, "Select").click();
  expect(await box.evaluate((input) => input.value.slice(input.selectionStart, input.selectionEnd))).toBe(address);

  const asStranger = async () => (await fetch(address, { redirect: "manual" })).status;
  expect(await asStranger()).toBe(200);

  await button(app, "I saved it").click();
  await expect(app.getByText("You and anyone with the link can open this page.")).toBeVisible();
  expect(await app.locator("html").evaluate((html, text) => html.outerHTML.includes(text) || [...html.querySelectorAll("input")].some(({ value }) => value.includes(text)), secret)).toBe(false);
  expect(handed).toEqual([]);
  expect(logged.join("\n")).not.toContain(secret);

  await button(app, "Change access").click();
  await expect(app.getByText("Whoever gets the link can view the page, without signing in")).toBeVisible();
  await expect(button(app, "Make link")).toBeVisible(); // To replace it, make a new one first.
  await button(app, "Remove access for Anyone with the link").click();
  await button(app, "Remove link").click();
  await expect(app.getByText("That link no longer works.").first()).toBeVisible();
  expect(await asStranger()).not.toBe(200);
});

test("a person who may not share is offered nothing to share with", async ({ browser, mcpHub: hub }) => {
  const open = async (options) => (await openApp(await (await browser.newContext()).newPage(), hub.mcpURL, "show_canvas", { id: "named" }, options)).app;
  const app = await open({ can });
  await expect(app.getByRole("button")).toHaveText(["Open page"]);
  // A chat app that opens no links still has to say where the page is.
  const closed = await open({});
  await expect(closed.getByText(hub.canvasURL("named"))).toBeVisible();
  await expect(closed.getByRole("button")).toHaveCount(0);
});

test("a hub without sign-in is not said to keep anyone out", async ({ page, mcpHub: hub }) => {
  const result = await mcpRequest(hub.mcpURL, "tools/call", { name: "show_canvas", arguments: { id: "open" } });
  result.structuredContent.enforced = false;
  const { app } = await openApp(page, hub.mcpURL, "show_canvas", { id: "open" }, { can, result, onCall: () => result });
  await expect(app.getByText("Anyone who can reach this hub can open this page, because the hub has no sign-in.")).toBeVisible();
  await expect(app.getByRole("button")).toHaveText(["Open page"]);
});

test("a refused or lost change is not called done", async ({ page, mcpHub: hub }) => {
  let answer = () => ({ isError: true, content: [{ type: "text", text: "hub responded 403: forbidden" }] });
  const onCall = ({ name }) => (name === "share_canvas" ? answer() : undefined);
  const { app } = await openApp(page, hub.mcpURL, "show_canvas", { id: "refused" }, { can, onCall });
  await button(app, "Share").click();
  await button(app, "Make link").click();
  await expect(app.getByText("You may not change who can open this page.").first()).toBeVisible();
  answer = () => {
    throw new Error("connection lost");
  };
  await button(app, "Make link").click();
  await expect(app.getByText(/^No confirmation came back/).first()).toBeVisible();
  await button(app, "‹ Back to page").click();
  await expect(app.getByText("Only you can open this page.")).toBeVisible();
});

test("a reopened chat shows how access stands now, not how it stood", async ({ browser, mcpHub: hub }) => {
  const open = async (id, options) => (await openApp(await (await browser.newContext()).newPage(), hub.mcpURL, "show_canvas", { id }, { can, ...options })).app;
  const old = await mcpRequest(hub.mcpURL, "tools/call", { name: "show_canvas", arguments: { id: "reopened" } });
  old.structuredContent.as_of = new Date(Date.now() - 600_000).toISOString();
  await call(hub, "share_canvas", { id: "reopened", target_kind: "user", target: "mara@example.com" });

  const app = await open("reopened", { result: old });
  await expect(app.getByText("You and mara can open this page.")).toBeVisible();
  await expect(app.getByText(/^As of/)).toHaveCount(0);

  // If it can't be read again, the old answer is dated.
  let down = true;
  const late = await open("reopened", { result: old, onCall: () => { if (down) throw new Error("connection lost"); } });
  await expect(late.getByText("Only you can open this page.")).toBeVisible();
  await expect(late.getByText(/^As of .*\d:\d\d\.$/)).toBeVisible();
  down = false;
  await button(late, "Check again").click();
  await expect(late.getByText("You and mara can open this page.")).toBeVisible();
  await expect(late.getByText(/^As of/)).toHaveCount(0);

  const last = await mcpRequest(hub.mcpURL, "tools/call", { name: "show_canvas", arguments: { id: "removed" } });
  await call(hub, "rm", { id: "removed" });
  await expect((await open("removed", { result: last })).locator("#root")).toHaveText("This page doesn't exist, or you can't open it.");
});

test("a page that isn't there, or a stopped call, is told in plain words", async ({ browser, mcpHub: hub }) => {
  const open = async (id, options) => (await openApp(await (await browser.newContext()).newPage(), hub.mcpURL, "show_canvas", { id }, options)).app.locator("#root");
  await expect(await open("nope")).toHaveText("This page doesn't exist, or you can't open it.");
  await expect(await open("nope", { result: { isError: true, content: [{ type: "text", text: "hub responded 502: bad gateway" }] } })).toHaveText("Couldn't load the page.");
  await expect(await open("nope", { result: null })).toHaveText("This was stopped before it finished.");
});

test("a long list and long names stay inside the frame", async ({ page, mcpHub: hub }) => {
  await page.setViewportSize(VIEWPORTS.phone);
  for (let i = 0; i < 25; i++) await call(hub, "share_canvas", { id: "crowded", target_kind: "user", target: `${"unbroken".repeat(9)}${i}@example.com` });
  const { app } = await openApp(page, hub.mcpURL, "show_canvas", { id: "crowded" }, { can });
  const size = () => app.locator("html").evaluate((html) => ({ height: html.scrollHeight, sideways: html.scrollWidth - html.clientWidth }));
  await expect(app.getByText(/22 more can open this page/)).toBeVisible();
  expect((await size()).sideways).toBe(0);
  await button(app, "Change access").click();
  await expect(app.getByRole("textbox", { name: "A group's exact name" })).toBeInViewport();
  expect((await size()).sideways).toBe(0);
  expect((await size()).height).toBeLessThanOrEqual(1000);
});

test("without the chat's colors the app still follows the chat's theme, not the system's", async ({ browser, mcpHub: hub }) => {
  for (const [colorScheme, theme, background, main] of [
    ["dark", "light", "rgb(255, 255, 255)", "rgb(31, 31, 29)"],
    ["light", "dark", "rgb(35, 35, 33)", "rgb(238, 237, 232)"],
  ]) {
    const page = await (await browser.newContext({ colorScheme })).newPage();
    const { app } = await openApp(page, hub.mcpURL, "show_canvas", { id: "themed" }, { can, theme });
    await expect(button(app, "Open page")).toHaveCSS("background-color", main);
    await expect(app.locator("body")).toHaveCSS("background-color", background);
  }
});
