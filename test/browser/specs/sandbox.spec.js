import { canvasFrame, canvasHeading, expect, test } from "../lib/fixtures.js";

const FILES = {
  "index.html": '<!doctype html><title>Sandboxed</title><h1>Sandboxed</h1><img src="pic.svg" alt="">',
  "pic.svg": '<svg xmlns="http://www.w3.org/2000/svg" width="7" height="7"></svg>',
  "data.json": '{"answer":42}',
};
test.use({ canvases: { sandbox: FILES } });

// attempt runs in the frame and reports the name of what was thrown, or the
// value if nothing was.
const attempt = (expression) => `(() => { try { return ["value", ${expression}]; } catch (e) { return ["threw", e.name]; } })()`;

async function expectSandboxed(page, blocked) {
  const frame = await canvasFrame(page);
  expect.soft(await frame.evaluate(() => self.origin), "the frame's origin is opaque").toBe("null");
  for (const expression of ["parent.document.title", "document.cookie", ...blocked]) {
    expect.soft(await frame.evaluate(attempt(expression)), expression).toEqual(["threw", "SecurityError"]);
  }
}

async function expectOwnFilesWork(page) {
  const frame = await canvasFrame(page);
  await expect
    .poll(() => frame.evaluate(() => document.querySelector("img").naturalWidth), "the relative image loads")
    .toBe(7);
  expect(await frame.evaluate(() => fetch("data.json").then((r) => r.json()))).toEqual({ answer: 42 });
}

test("a local canvas is isolated from its shell but can load its own files", async ({ page, daemon }) => {
  await page.goto(daemon.canvasURL("sandbox"));
  await expectSandboxed(page, ["localStorage.length", "sessionStorage.length"]);
  await expectOwnFilesWork(page);
});

test("a deeper page of a local canvas opens in the shell, isolated too", async ({ page, daemon }) => {
  await page.goto(daemon.canvasURL("sandbox")); // signs the browser in
  daemon.writeFile("sandbox", "page2.html", "<!doctype html><title>Two</title><h1>Page two</h1>");
  await page.goto(`${new URL(page.url()).origin}/c/sandbox/page2.html`);
  expect(new URL(page.url()).search).toBe("?page=page2.html");
  await expect(canvasHeading(page)).toHaveText("Page two");
  await expectSandboxed(page, ["localStorage.length", "sessionStorage.length"]);
});

test("a hub canvas is isolated from its shell but can load its own files", async ({ hubPage, hub }) => {
  await hubPage.goto(hub.canvasURL("sandbox"));
  // The hub stands in for localStorage: see local-storage.spec.js.
  await expectSandboxed(hubPage, ["sessionStorage.length"]);
  await expectOwnFilesWork(hubPage);
});

test("a hub canvas can't use the hub's API as the viewer", async ({ hubPage, hub }) => {
  await hubPage.goto(hub.canvasURL("sandbox"));
  const frame = await canvasFrame(hubPage);

  const read = (url) =>
    fetch(url, { credentials: "include" }).then(
      (resp) => resp.status,
      (err) => err.name,
    );
  const canvases = `${hub.url}/api/canvases`;
  // The shell's own request proves the session is good, so the frame's failure
  // means the sandbox and nothing else.
  expect(await hubPage.evaluate(read, canvases)).toBe(200);
  expect(await frame.evaluate(read, canvases)).toBe("TypeError");

  // no-cors sends the write even though the reply can't be read, so check what
  // the hub did with it.
  const share = (url) =>
    fetch(url, {
      method: "POST",
      mode: "no-cors",
      credentials: "include",
      body: JSON.stringify({ kind: "everyone" }),
    }).then(() => "sent");
  const grants = `${canvases}/sandbox/grants`;
  const listGrants = () => hubPage.evaluate((url) => fetch(url).then((r) => r.json()).then((b) => b.grants ?? []), grants);
  expect(await frame.evaluate(share, grants)).toBe("sent");
  expect(await listGrants()).toEqual([]);
  // The same request from the shell does share the canvas.
  expect(await hubPage.evaluate(share, grants)).toBe("sent");
  expect(await listGrants()).toHaveLength(1);
});
