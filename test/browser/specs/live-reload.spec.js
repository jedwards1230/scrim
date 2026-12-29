import { canvasFrame, canvasHeading, expect, mark, marked, test, trackErrors, waitForLiveStream } from "../lib/fixtures.js";
import { FlakyProxy } from "../lib/servers.js";

const html = (heading) => `<!doctype html><title>Live</title><h1>${heading}</h1>`;

// Queue both recoveries first so their real reconnect delays overlap. Each
// worker gets its own hub, data directory and ports (lib/fixtures.js).
test.describe.configure({ mode: "parallel" });

test.use({
  canvases: {
    live: { "index.html": html("first") },
    "live-new": {},
    "live-slow": {},
    "live-restart": { "index.html": html("before") },
    "live-502": { "index.html": html("before") },
    "live-drop": { "index.html": html("before") },
    "live-idle-502": { "index.html": html("before") },
    "live-hold": { "index.html": html("before") },
    "live-lost": { "index.html": html("before") },
    "live-draft": { "index.html": html("before") },
  },
});

async function expectEditReloadsOnlyTheFrame(page, server, url) {
  await page.goto(url);
  await expect(canvasHeading(page)).toHaveText("first");
  await waitForLiveStream(page);
  await mark(page);

  server.writeFile("live", "index.html", html("second"));
  await expect(canvasHeading(page)).toHaveText("second");
  expect(await marked(page), "the shell did not reload").toBe(true);
}

// The link is handed out before anything is written, so this is what a person
// sees first.
async function expectFirstFileReplacesTheWaitingPage(page, server) {
  const errors = trackErrors(page);
  await page.goto(server.canvasURL("live-new"));
  await expect(canvasHeading(page)).toHaveText("Waiting for your agent");
  await waitForLiveStream(page);
  await mark(page);

  server.writeFile("live-new", "index.html", html("arrived"));
  await expect(canvasHeading(page)).toHaveText("arrived");
  expect(await marked(page), "the shell did not reload").toBe(true);
  expect(errors).toEqual([]);
}

test("an empty local canvas waits for its first file", async ({ page, daemon }) => {
  await expectFirstFileReplacesTheWaitingPage(page, daemon);
});

test("an empty hub canvas waits for its first file", async ({ hubPage, hub }) => {
  await expectFirstFileReplacesTheWaitingPage(hubPage, hub);
});

// Leave the file list open past the shell's old 5s fallback. A reload into
// a plain 404 used to strand the tab before the index arrived.
async function expectAnIndexWrittenLastArrives(page, server) {
  test.slow();
  const errors = trackErrors(page);
  const files = page.frameLocator("#canvas-frame").getByRole("listitem");
  await page.goto(server.canvasURL("live-slow"));
  await expect(canvasHeading(page)).toHaveText("Waiting for your agent");
  await waitForLiveStream(page);
  await mark(page);

  server.writeFile("live-slow", "style.css", "h1 { color: rgb(1, 2, 3) }");
  await expect(page.frameLocator("#canvas-frame").locator("pre")).toContainText("color");
  server.writeFile("live-slow", "app.js", "document.title = 'ran';");
  await expect(canvasHeading(page)).toHaveText("No index page");
  await expect(files).toHaveText(["app.js", "style.css"]);
  await page.waitForTimeout(7_000);
  await expect(canvasHeading(page)).toHaveText("No index page");

  // The links work from inside the frame, and lead back. (page.goBack would
  // wait for the shell to navigate, and only the frame does.)
  await files.getByRole("link", { name: "app.js" }).click();
  await expect(page.frameLocator("#canvas-frame").locator("pre")).toContainText("document.title");
  await page.evaluate(() => history.back());
  await expect(files).toHaveCount(2);

  server.writeFile("live-slow", "index.html", `<!doctype html><link rel="stylesheet" href="style.css"><h1>arrived</h1>`);
  await expect(canvasHeading(page)).toHaveText("arrived");
  await expect(canvasHeading(page)).toHaveCSS("color", "rgb(1, 2, 3)");
  expect(await marked(page), "the shell did not reload").toBe(true);
  expect(errors).toEqual([]);
}

test("a local canvas whose index is written last shows it without a refresh", async ({ page, daemon }) => {
  await expectAnIndexWrittenLastArrives(page, daemon);
});

test("a hub canvas whose index is written last shows it without a refresh", async ({ hubPage, hub }) => {
  await expectAnIndexWrittenLastArrives(hubPage, hub);
});

test("an open canvas catches up and keeps updating after the hub restarts", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("live-restart"));
  await expect(canvasHeading(page)).toHaveText("before");
  await waitForLiveStream(page);

  await hub.restart(() => hub.writeFile("live-restart", "index.html", html("missed")));
  // After the browser reconnects, the shell waits 5s for a frame whose
  // token died with the old process before reloading itself.
  await expect(canvasHeading(page)).toHaveText("missed", { timeout: 25_000 });

  await waitForLiveStream(page);
  hub.writeFile("live-restart", "index.html", html("after"));
  await expect(canvasHeading(page)).toHaveText("after");
});

test("live reload reconnects after the hub answers 502", async ({ hubPage: page, hub }) => {
  const proxy = new FlakyProxy(hub.url);
  await proxy.start();
  try {
    await page.goto(`${proxy.url}/c/live-502/`);
    await expect(canvasHeading(page)).toHaveText("before");
    await waitForLiveStream(page);
    await mark(page);

    proxy.fail();
    // The browser gives up on the stream for good once it sees the 502.
    await expect.poll(() => proxy.refusedStreams, "the stream was answered 502").toBeGreaterThan(0);
    hub.writeFile("live-502", "index.html", html("missed"));
    proxy.recover();
    await expect(canvasHeading(page)).toHaveText("missed", { timeout: 20_000 });

    await waitForLiveStream(page);
    hub.writeFile("live-502", "index.html", html("after"));
    await expect(canvasHeading(page)).toHaveText("after");
    expect(await marked(page), "the shell did not reload").toBe(true);
  } finally {
    await proxy.stop();
  }
});

// A browser drops the stream of a page left in the background, so coming back
// to a tab is a reconnect. What the viewer had open in the canvas must survive.
for (const [name, id, interrupt] of [
  ["its connection drops", "live-drop", (proxy) => proxy.drop()],
  [
    "the hub answers 502 for a while",
    "live-idle-502",
    async (proxy) => {
      proxy.fail();
      await expect.poll(() => proxy.refusedStreams, "the stream was answered 502").toBeGreaterThan(0);
      proxy.recover();
    },
  ],
]) {
  test(`a canvas nobody edited keeps its state when ${name}`, async ({ hubPage: page, hub }) => {
    const proxy = new FlakyProxy(hub.url);
    await proxy.start();
    try {
      await page.goto(`${proxy.url}/c/${id}/`);
      await waitForLiveStream(page);
      await mark(page);
      const frame = await canvasFrame(page);
      await frame.evaluate(() => {
        window.picked = "part two";
        document.querySelector("h1").textContent = window.picked;
      });
      expect(proxy.frameRequests).toEqual(["GET"]);

      await interrupt(proxy);
      // Once back, the shell asks whether the frame still works, and that is
      // all: a second GET would be the frame loading again.
      await expect
        .poll(() => proxy.frameRequests, { timeout: 20_000 })
        .toEqual(["GET", "HEAD"]);
      await waitForLiveStream(page);
      await expect(canvasHeading(page)).toHaveText("part two");
      expect(await frame.evaluate(() => window.picked), "the frame did not reload").toBe("part two");

      hub.writeFile(id, "index.html", html("after"));
      await expect(canvasHeading(page)).toHaveText("after");
      expect(proxy.frameRequests).toEqual(["GET", "HEAD", "GET"]);
      expect(await marked(page), "the shell did not reload").toBe(true);
    } finally {
      await proxy.stop();
    }
  });
}

test("editing a local canvas reloads the frame and not the shell", async ({ page, daemon }) => {
  await expectEditReloadsOnlyTheFrame(page, daemon, daemon.canvasURL("live"));
});

test("editing a hub canvas reloads the frame and not the shell", async ({ hubPage, hub }) => {
  await expectEditReloadsOnlyTheFrame(hubPage, hub, hub.canvasURL("live"));
});

// A frame whose token the hub has ended never says it is ready, so the shell
// loads the whole page again: but not over an open dialog or an unsent comment.
test("reloading the page waits for an open dialog and an unsent comment", async ({ hubPage: page, hub }) => {
  test.slow();
  await page.goto(hub.canvasURL("live-hold"));
  await expect(canvasHeading(page)).toHaveText("before");
  await waitForLiveStream(page);
  await mark(page);
  await page.locator("#comments-toggle").click();
  const draft = page.locator("#comments-panel").getByRole("textbox");
  await draft.fill("unsent");
  await page.locator("#bar-share").click();
  const dialog = page.locator("#share-dialog");
  await expect(dialog).toBeVisible();

  const frame = (route) => route.fulfill({ status: 404, body: "not found" });
  await page.route("**/c/live-hold/__raw/**", frame);
  hub.writeFile("live-hold", "index.html", html("after"));
  await page.waitForTimeout(8_000);
  await expect(dialog).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();
  await page.waitForTimeout(2_500);
  expect(await marked(page), "the page waited for the comment").toBe(true);
  await expect(draft).toHaveValue("unsent");

  await page.unroute("**/c/live-hold/__raw/**", frame);
  await draft.fill("");
  await expect(canvasHeading(page)).toHaveText("after");
  expect(await marked(page), "the page reloaded").toBe(false);
});

test("a reload held by an unsent comment says so", async ({ hubPage: page, hub }) => {
  test.slow();
  await page.goto(hub.canvasURL("live-draft"));
  await expect(canvasHeading(page)).toHaveText("before");
  await waitForLiveStream(page);
  await mark(page);
  const toggle = page.locator("#comments-toggle");
  const panel = page.locator("#comments-panel");
  await toggle.click();
  await panel.getByRole("textbox").fill("unsent");
  await toggle.click();
  await expect(panel).toBeHidden();
  await expect(toggle).toBeFocused();

  const frame = (route) => route.fulfill({ status: 404, body: "not found" });
  await page.route("**/c/live-draft/__raw/**", frame);
  hub.writeFile("live-draft", "index.html", html("after"));
  await expect(panel.getByText("This page needs to reload.")).toBeVisible({ timeout: 15_000 });
  await expect(toggle, "the focus did not move").toBeFocused();

  // It is said once; Refresh brings it back.
  await toggle.click();
  await page.waitForTimeout(2_500);
  await expect(panel).toBeHidden();
  await page.locator("#menu-btn").click();
  await page.locator("#menu-refresh").click();
  await expect(panel.getByRole("textbox")).toBeFocused();
  await expect(panel.getByRole("textbox")).toHaveValue("unsent");
  expect(await marked(page), "the page waited").toBe(true);

  await page.unroute("**/c/live-draft/__raw/**", frame);
  await panel.getByRole("textbox").fill("");
  await expect(canvasHeading(page)).toHaveText("after");
  expect(await marked(page), "the page reloaded").toBe(false);
});

test("a comment that can no longer be posted doesn't hold the reload", async ({ hubPage: page, hub }) => {
  test.slow();
  await page.goto(hub.canvasURL("live-lost"));
  await expect(canvasHeading(page)).toHaveText("before");
  await waitForLiveStream(page);
  await mark(page);
  const toggle = page.locator("#comments-toggle");
  await toggle.click();
  await page.locator("#comments-panel").getByRole("textbox").fill("unsent");
  await toggle.click();
  await expect(page.locator("#comments-panel")).toBeHidden();

  const gone = (route) => route.fulfill({ status: 404, body: "not found" });
  await page.route("**/api/canvases/live-lost/comments", gone);
  await page.route("**/c/live-lost/__raw/**", gone);
  hub.writeFile("live-lost", "index.html", html("after"));
  await expect(async () => {
    expect(await marked(page), "the page reloaded").toBe(false);
  }).toPass({ timeout: 20_000 });
});
