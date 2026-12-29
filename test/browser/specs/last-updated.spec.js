import { canvasHeading, expect, test, VIEWPORTS, waitForLiveStream } from "../lib/fixtures.js";

const html = (heading) => `<!doctype html><title>Canvas</title><h1>${heading}</h1>`;
const HOUR_MS = 60 * 60 * 1000;

test.use({ canvases: { bar: { "index.html": html("first") }, card: { "index.html": html("first") } } });

async function expectBarFollowsAnEdit(page, server, viewport) {
  const changed = new Date(Date.now() - 3 * HOUR_MS);
  server.age("bar", changed);
  await page.setViewportSize(viewport);
  await page.goto(server.canvasURL("bar"));
  const updated = page.locator("#updated");
  await expect(updated).toHaveText("Updated 3h ago");
  await expect(updated).toHaveAttribute("title", /\d/);
  await expect(updated).toBeInViewport({ ratio: 1 });
  const title = await page.locator("#menu-btn").boundingBox();
  const age = await updated.boundingBox();
  expect(age.x >= title.x + title.width || age.y >= title.y + title.height, "the update age stays clear of the title").toBe(true);

  await waitForLiveStream(page);
  server.writeFile("bar", "index.html", html("second"));
  await expect(canvasHeading(page)).toHaveText("second");
  await expect(updated).toHaveText("Updated just now");
}

test("the local bar says when the canvas last changed", async ({ page, daemon }) => {
  await expectBarFollowsAnEdit(page, daemon, VIEWPORTS.phone);
});

test("the hub bar says when the canvas last changed", async ({ hubPage, hub }) => {
  await expectBarFollowsAnEdit(hubPage, hub, VIEWPORTS.desktop);
  // A phone's bar has no room for the age, so the title menu carries it.
  await hubPage.setViewportSize(VIEWPORTS.phone);
  await expect(hubPage.locator("#updated")).toBeHidden();
  await hubPage.locator("#menu-btn").click();
  await expect(hubPage.locator("#canvas-menu")).toContainText("Your canvas");
  await expect(hubPage.locator("#updated-exact")).toHaveText(/^Updated .*\d:\d\d/);
});

test("the open canvas age advances and immediately catches up on return to the tab", async ({ hubPage: page, hub }) => {
  const now = Date.now();
  hub.age("bar", new Date(now));
  await page.clock.install({ time: now });
  // The stream redraws the age too, as soon as its first message arrives.
  // Without it, only the timer and the return to the tab can.
  await page.route("**/__events*", (route) => route.abort());
  await page.goto(hub.canvasURL("bar"));
  const updated = page.locator("#updated");
  await expect(updated).toHaveText("Updated just now");
  const exact = await updated.getAttribute("title");

  await page.clock.fastForward(65_000);
  await expect(updated).toHaveText("Updated 1m ago");
  await page.clock.fastForward(59 * 60_000);
  await expect(updated).toHaveText("Updated 1h ago");
  await page.clock.setSystemTime(now + 49 * HOUR_MS);
  await expect(updated).toHaveText("Updated 1h ago");
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(updated).toHaveText("Updated 2d ago");
  await expect(updated).toHaveAttribute("title", exact);
});

test("a gallery card says when its canvas last changed", async ({ hubPage: page, hub }) => {
  hub.age("card", new Date(Date.now() - 50 * HOUR_MS));
  await page.goto(hub.url);
  const updated = page.locator('.card[data-id="card"] [data-updated]');
  await expect(updated).toHaveText("Updated 2d ago");
  hub.writeFile("card", "index.html", html("second"));
  await expect(updated).toHaveText("Updated just now");
});
