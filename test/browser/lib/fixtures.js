import { test as base } from "@playwright/test";

import { Hub, LocalDaemon } from "./servers.js";

export { expect } from "@playwright/test";

// One local daemon and one hub per worker, started only when a test asks for
// it. A failed test gets its worker, and so its servers, replaced.
export const test = base.extend({
  // The canvases both servers start with; each spec file sets its own.
  canvases: [{}, { option: true, scope: "worker" }],
  // These canvases stay admin-owned; the browser gets a grant instead.
  hubRoles: [{}, { option: true, scope: "worker" }],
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
    async ({ browser, canvases, hubRoles }, use) => {
      const hub = new Hub(canvases);
      try {
        await hub.start(browser, hubRoles);
        await use(hub);
      } finally {
        await hub.stop();
      }
    },
    { scope: "worker" },
  ],
  // A page signed in to the hub. Playwright applies the config's `use` options
  // and tracing to contexts made this way too.
  hubPage: async ({ hub, browser }, use) => {
    const context = await browser.newContext({ storageState: hub.storageState });
    await use(await context.newPage());
    await context.close();
  },
});

// canvasFrame waits for the canvas to render inside its shell and returns the
// frame, for running script in it.
export async function canvasFrame(page) {
  await page.frameLocator("#canvas-frame").locator("h1").waitFor();
  return (await page.locator("#canvas-frame").elementHandle()).contentFrame();
}

export function canvasHeading(page) {
  return page.frameLocator("#canvas-frame").locator("h1");
}
