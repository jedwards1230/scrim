import { canvasHeading, expect, mark, marked, test, trackErrors, waitForLiveStream } from "../lib/fixtures.js";
import { FlakyProxy } from "../lib/servers.js";

const html = (heading) => `<!doctype html><title>Live</title><h1>${heading}</h1>`;

// Queue both recoveries first so their real reconnect delays overlap. Each
// worker gets its own hub, data directory and ports (lib/fixtures.js).
test.describe.configure({ mode: "parallel" });

test.use({
  canvases: {
    live: { "index.html": html("first") },
    "live-new": {},
    "live-restart": { "index.html": html("before") },
    "live-502": { "index.html": html("before") },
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

test("an open canvas catches up and keeps updating after the hub restarts", async ({ hubPage: page, hub, browserName }) => {
  await page.goto(hub.canvasURL("live-restart"));
  await expect(canvasHeading(page)).toHaveText("before");
  await waitForLiveStream(page);

  await hub.restart(() => hub.writeFile("live-restart", "index.html", html("missed")));
  // After the browser reconnects, the shell waits 5s for a frame whose
  // token died with the old process before reloading itself.
  // Firefox can wait for the first body bytes (the 15s SSE heartbeat)
  // after its 5s reconnect delay, before the shell's own 5s recovery starts.
  await expect(canvasHeading(page)).toHaveText("missed", { timeout: browserName === "firefox" ? 35_000 : 25_000 });

  await waitForLiveStream(page);
  hub.writeFile("live-restart", "index.html", html("after"));
  await expect(canvasHeading(page)).toHaveText("after");
});

test("live reload reconnects after the hub answers 502", async ({ hubPage: page, hub, browserName }) => {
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
    await expect(canvasHeading(page)).toHaveText("missed", { timeout: browserName === "firefox" ? 30_000 : 20_000 });

    await waitForLiveStream(page);
    hub.writeFile("live-502", "index.html", html("after"));
    await expect(canvasHeading(page)).toHaveText("after");
    expect(await marked(page), "the shell did not reload").toBe(true);
  } finally {
    await proxy.stop();
  }
});

test("editing a local canvas reloads the frame and not the shell", async ({ page, daemon }) => {
  await expectEditReloadsOnlyTheFrame(page, daemon, daemon.canvasURL("live"));
});

test("editing a hub canvas reloads the frame and not the shell", async ({ hubPage, hub }) => {
  await expectEditReloadsOnlyTheFrame(hubPage, hub, hub.canvasURL("live"));
});
