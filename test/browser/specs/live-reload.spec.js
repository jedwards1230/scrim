import { canvasHeading, expect, test } from "../lib/fixtures.js";
import { FlakyProxy } from "../lib/servers.js";

const html = (heading) => `<!doctype html><title>Live</title><h1>${heading}</h1>`;

test.use({
  canvases: {
    live: { "index.html": html("first") },
    "live-restart": { "index.html": html("before") },
    "live-502": { "index.html": html("before") },
  },
});

// trackLiveConnection reports whether the page currently on screen has its
// event stream open. An edit made before that would be missed, by design.
function trackLiveConnection(page) {
  let stream = null;
  page.on("framenavigated", (frame) => {
    if (frame === page.mainFrame()) stream = null;
  });
  page.on("response", (resp) => {
    if (resp.url().includes("/__events") && resp.status() === 200) stream = resp.request();
  });
  const closed = (req) => {
    if (req === stream) stream = null;
  };
  page.on("requestfailed", closed);
  page.on("requestfinished", closed);
  return () => expect.poll(() => stream !== null, "the live reload stream is open").toBe(true);
}

// A marker on the shell's window is gone if the outer page ever reloads.
const mark = (page) => page.evaluate(() => (window.shellMarker = true));
const marked = (page) => page.evaluate(() => window.shellMarker === true);

async function expectEditReloadsOnlyTheFrame(page, server, url) {
  const connected = trackLiveConnection(page);
  await page.goto(url);
  await expect(canvasHeading(page)).toHaveText("first");
  await connected();
  await mark(page);

  server.writeFile("live", "index.html", html("second"));
  await expect(canvasHeading(page)).toHaveText("second");
  expect(await marked(page), "the shell did not reload").toBe(true);
}

test("editing a local canvas reloads the frame and not the shell", async ({ page, daemon }) => {
  await expectEditReloadsOnlyTheFrame(page, daemon, daemon.canvasURL("live"));
});

test("editing a hub canvas reloads the frame and not the shell", async ({ hubPage, hub }) => {
  await expectEditReloadsOnlyTheFrame(hubPage, hub, hub.canvasURL("live"));
});

test("an open canvas catches up and keeps updating after the hub restarts", async ({ hubPage: page, hub }) => {
  const connected = trackLiveConnection(page);
  await page.goto(hub.canvasURL("live-restart"));
  await expect(canvasHeading(page)).toHaveText("before");
  await connected();

  await hub.restart(() => hub.writeFile("live-restart", "index.html", html("missed")));
  // The browser retries after about 3s, then the shell waits 5s for a frame
  // whose token died with the old process before reloading itself.
  await expect(canvasHeading(page)).toHaveText("missed", { timeout: 25_000 });

  await connected();
  hub.writeFile("live-restart", "index.html", html("after"));
  await expect(canvasHeading(page)).toHaveText("after");
});

test("live reload reconnects after the hub answers 502", async ({ hubPage: page, hub }) => {
  const proxy = new FlakyProxy(hub.url);
  await proxy.start();
  try {
    const connected = trackLiveConnection(page);
    await page.goto(`${proxy.url}/c/live-502/`);
    await expect(canvasHeading(page)).toHaveText("before");
    await connected();
    await mark(page);

    proxy.fail();
    // The browser gives up on the stream for good once it sees the 502.
    await expect.poll(() => proxy.refusedStreams, "the stream was answered 502").toBeGreaterThan(0);
    hub.writeFile("live-502", "index.html", html("missed"));
    proxy.recover();
    await expect(canvasHeading(page)).toHaveText("missed", { timeout: 20_000 });

    await connected();
    hub.writeFile("live-502", "index.html", html("after"));
    await expect(canvasHeading(page)).toHaveText("after");
    expect(await marked(page), "the shell did not reload").toBe(true);
  } finally {
    await proxy.stop();
  }
});
