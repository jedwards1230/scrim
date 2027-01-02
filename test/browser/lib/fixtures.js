import { expect, test as base } from "@playwright/test";

import { Hub, LocalDaemon } from "./servers.js";

export { expect };

export const VIEWPORTS = {
  desktop: { width: 1280, height: 800 },
  phone: { width: 390, height: 844 },
};

// One local daemon and one hub per worker, started only when a test asks for
// it. A failed test gets its worker, and so its servers, replaced.
export const test = base.extend({
  // The canvases both servers start with; each spec file sets its own.
  canvases: [{}, { option: true, scope: "worker" }],
  // These canvases stay admin-owned; the browser gets a grant instead.
  hubRoles: [{}, { option: true, scope: "worker" }],
  // The hub's tool servers, as {name: [tools] or "all"}; none, unless a spec sets them.
  hubTools: [{}, { option: true, scope: "worker" }],
  // Who it trusts as page authors besides the person, by name.
  hubAuthors: [[], { option: true, scope: "worker" }],
  // Put a FlakyProxy in front of the hub, as hub.proxy.
  hubProxied: [false, { option: true, scope: "worker" }],
  // Use a test-only executable scanner so a real hub can publish fixture files.
  hubUploadScanner: [false, { option: true, scope: "worker" }],
  daemon: [
    async ({ canvases }, use) => {
      const daemon = new LocalDaemon(canvases);
      try {
        await daemon.start();
        await use(daemon);
      } finally {
        await daemon.stop();
      }
    },
    { scope: "worker" },
  ],
  hub: [
    async ({ browser, canvases, hubRoles, hubTools, hubAuthors, hubProxied, hubUploadScanner }, use) => {
      const hub = new Hub(canvases);
      try {
        if (hubUploadScanner) hub.enableFixtureScanner();
        await hub.start(browser, hubRoles, hubTools, hubProxied, hubAuthors);
        await use(hub);
      } finally {
        await hub.stop();
      }
    },
    { scope: "worker" },
  ],
  // The hub, with `scrim login` done, so `scrim post` acts as the person.
  postingHub: [
    async ({ browser, hub }, use) => {
      await hub.login(browser);
      await use(hub);
    },
    { scope: "worker" },
  ],
  // The hub, plus an MCP server that acts as the person's own device.
  mcpHub: [
    async ({ browser, hub }, use) => {
      const context = await browser.newContext({ storageState: hub.storageState });
      const token = await hub.mintToken(await context.newPage(), "Chat");
      await context.close();
      await hub.startMCP(token);
      await use(hub);
    },
    { scope: "worker" },
  ],
  // A page signed in to the hub. Playwright applies the config's `use` options
  // and tracing to contexts made this way too.
  hubPage: async ({ hub, browser }, use) => {
    const context = await browser.newContext({ storageState: hub.storageState });
    await use(await context.newPage());
    await context.close();
    // The test may have signed in as somebody else. The next one to use this
    // worker's hub signs in as the person again.
    if (hub.control) await hub.toolServer();
  },
});

// canvasFrame waits for the canvas to render inside its shell and returns the
// frame, for running script in it.
export async function canvasFrame(page) {
  await page.frameLocator("#canvas-frame").locator("h1").waitFor();
  return (await page.locator("#canvas-frame").elementHandle()).contentFrame();
}

// Firefox doesn't reliably expose an open EventSource as a Playwright
// response. Wait for the server to register this canvas's actual listener
// before writing. Each test has its own canvas and one page viewing it.
export async function waitForLiveStream(page) {
  const url = new URL(page.url());
  const id = url.pathname.split("/")[2];
  await expect.poll(async () => {
    const response = await page.request.get(`${url.origin}/api/canvases`, { failOnStatusCode: true });
    const canvases = await response.json();
    return canvases.find((canvas) => canvas.id === id)?.sse_clients;
  }, "the live reload stream is registered").toBe(1);
}

export function canvasHeading(page) {
  return page.frameLocator("#canvas-frame").locator("h1");
}

// A marker on the shell's window is gone if the outer page ever reloads.
export const mark = (page) => page.evaluate(() => (window.shellMarker = true));
export const marked = (page) => page.evaluate(() => window.shellMarker === true);

// trackErrors collects what goes wrong on the page and in its frames from here
// on: uncaught errors, console errors (which include HTTP errors) and requests
// that got no answer.
export function trackErrors(page) {
  const errors = [];
  page.on("pageerror", (err) => errors.push(`page error: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(`console error: ${msg.text()} (${msg.location().url})`);
  });
  page.on("requestfailed", (req) => errors.push(`request failed: ${req.url()} (${req.failure()?.errorText})`));
  return errors;
}

// openComments opens a canvas on the hub and its Comments panel.
export async function openComments(page, hub, id) {
  await page.goto(hub.canvasURL(id));
  await page.getByRole("button", { name: "Comments", exact: true }).click();
  const panel = page.getByRole("complementary", { name: "Comments" });
  await expect(panel).toBeVisible();
  return panel;
}

export async function postComment(panel, text) {
  await panel.getByRole("textbox").fill(text);
  await panel.getByRole("button", { name: /^Post (comment|reply)$/ }).click();
  await expect(panel.getByRole("article").getByText(text, { exact: true })).toBeVisible();
}
