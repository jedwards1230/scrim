import { canvasFrame, expect, test } from "../lib/fixtures.js";

const page = (title) => `<!doctype html><title>${title}</title><h1>${title}</h1>`;
// Records every message its window gets, to show one meant for the page before
// it never arrives.
const EAVESDROPPER = `<!doctype html><h1>Next</h1><script>window.heard = []; addEventListener("message", (e) => heard.push(e.data));</script>`;
const ALLOW = [
  { method: "GET", path: "/v1/items/{id}" },
  { method: "POST", path: "/v1/items/{id}/reserve" },
];

test.use({
  canvases: {
    connected: { "index.html": page("Connected"), "next.html": EAVESDROPPER },
    second: { "index.html": page("Second") },
    unconnected: { "index.html": page("Unconnected") },
    granted: { "index.html": page("Granted") },
  },
  hubRoles: { granted: "viewer" },
  connections: {
    connected: { name: "parts", allow: ALLOW },
    second: { name: "tools", allow: ALLOW },
    granted: { name: "parts", allow: ALLOW },
  },
});

test.beforeEach(({ hub }) => {
  hub.service.requests.length = 0;
  hub.service.answer = (req, res) => json(res, 200, { url: req.url });
});

function json(res, status, value, headers = {}) {
  res.writeHead(status, { "Content-Type": "application/json", ...headers }).end(JSON.stringify(value));
}

async function open(tab, hub, id) {
  await tab.goto(hub.canvasURL(id));
  return canvasFrame(tab);
}

// request makes one call in the frame and returns its result, or the code of
// the error it rejected with.
const request = (frame, name, options) =>
  frame.evaluate(
    ([n, o]) => scrim.connections.request(n, o).catch((err) => ({ code: err.code, isError: err instanceof Error })),
    [name, options],
  );
const refusal = (code) => ({ code, isError: true });

test("a canvas reaches its connection through its owner's page", async ({ hubPage, hub }) => {
  const frame = await open(hubPage, hub, "connected");
  expect(await frame.evaluate(() => scrim.connections.list())).toEqual(["parts"]);

  hub.service.answer = (req, res) => json(res, 200, { url: req.url }, { ETag: '"v1"' });
  expect(await request(frame, "parts", { path: "/v1/items/42", query: { q: "a b&c", n: 2, skip: undefined } })).toEqual({
    status: 200,
    contentType: "application/json",
    etag: '"v1"',
    retryAfter: null,
    body: { url: "/v1/items/42?n=2&q=a+b%26c" },
  });

  hub.service.answer = (req, res) => res.writeHead(304, { ETag: '"v1"' }).end();
  const unchanged = await request(frame, "parts", { path: "/v1/items/42", etag: '"v1"' });
  expect(unchanged).toMatchObject({ status: 304, etag: '"v1"', body: null });

  hub.service.answer = (req, res) => json(res, 409, { error: "stale" }, { "Retry-After": "3" });
  const conflict = await request(frame, "parts", { method: "POST", path: "/v1/items/42/reserve", body: { rev: 7 } });
  expect(conflict, "the service's own refusals resolve").toMatchObject({ status: 409, retryAfter: 3, body: { error: "stale" } });

  const [first, second, third] = hub.service.requests;
  expect(first.headers.authorization).toBe(`Bearer ${hub.service.token}`);
  expect(Object.keys(first.headers).sort(), "no cookie, referer or browser header reaches the service").toEqual(
    ["accept", "accept-encoding", "authorization", "connection", "host", "user-agent"].filter((h) => h in first.headers),
  );
  expect(second.headers["if-none-match"]).toBe('"v1"');
  expect([third.method, third.url, third.body]).toEqual(["POST", "/v1/items/42/reserve", '{"rev":7}']);

  // Nothing in the page or the frame holds the token or the service's address.
  for (const html of [await hubPage.content(), await frame.content()]) {
    expect(html).not.toContain(hub.service.token);
    expect(html).not.toContain(hub.service.url);
  }
  expect(hub.scrim.output).not.toContain(hub.service.token);
});

test("one canvas uses its storage and its connection side by side", async ({ hubPage, hub }) => {
  hub.service.answer = (req, res) => json(res, 200, { id: Number(req.url.split("/").pop()) }, { ETag: '"v1"' });
  const frame = await open(hubPage, hub, "connected");
  const got = await frame.evaluate(async () => {
    const mine = await scrim.use("storage.viewer");
    const get = (id) => scrim.connections.request("parts", { path: `/v1/items/${id}` });
    // Both bridges at once: each has to answer its own calls and only those.
    const [items] = await Promise.all([
      Promise.all([1, 2, 3].map(get)),
      ...[1, 2, 3].map((id) => mine.set(`draft-${id}`, id)),
    ]);
    // What the service answered is saved, then replaced under its version.
    await mine.set("item", items[0].body, { expectedVersion: null });
    const { version } = await mine.read("item");
    const second = await get(2);
    await mine.set("item", second.body, { expectedVersion: version });
    const stale = await mine.set("item", 0, { expectedVersion: version }).catch((err) => err.code);
    return {
      items: items.map((item) => item.body.id),
      keys: (await mine.list()).map((entry) => entry.key).sort(),
      item: await scrim.storage.get("item"),
      stale,
      capabilities: Object.keys(await scrim.capabilities()).sort(),
      connections: await scrim.connections.list(),
    };
  });
  expect(got).toEqual({
    items: [1, 2, 3],
    keys: ["draft-1", "draft-2", "draft-3", "item"],
    item: { id: 2 },
    stale: "precondition_failed",
    capabilities: ["storage.shared", "storage.viewer"],
    connections: ["parts"],
  });
});

test("models arrive as ArrayBuffers, moved out of the shell, several at once", async ({ hubPage, hub }) => {
  const size = 8 * 1024 * 1024;
  hub.service.answer = (req, res) => {
    const id = Number(req.url.split("/").pop());
    res.writeHead(200, { "Content-Type": "model/gltf-binary" }).end(Buffer.alloc(size, id));
  };
  const frame = await open(hubPage, hub, "connected");
  // What the shell has left of each body once it has handed it over.
  await hubPage.evaluate(() => {
    window.leftBehind = [];
    const post = MessagePort.prototype.postMessage;
    MessagePort.prototype.postMessage = function (message, transfer) {
      post.call(this, message, transfer);
      window.leftBehind.push(message.result.body.byteLength);
    };
  });
  const got = await frame.evaluate(() =>
    Promise.all(
      [1, 2, 3, 4, 5, 6].map(async (id) => {
        const { status, contentType, body } = await scrim.connections.request("parts", { path: `/v1/items/${id}` });
        const bytes = new Uint8Array(body);
        return [status, contentType, body instanceof ArrayBuffer, bytes.length, bytes.every((b) => b === id)];
      }),
    ),
  );
  expect(got).toEqual(Array(6).fill([200, "model/gltf-binary", true, size, true]));
  expect(await hubPage.evaluate(() => window.leftBehind)).toEqual(Array(6).fill(0));
});

test("a request the bridge or the hub refuses rejects with a code and reaches nothing", async ({ hubPage, hub }) => {
  const frame = await open(hubPage, hub, "connected");
  const sent = [];
  hubPage.on("request", (req) => sent.push(new URL(req.url()).pathname));

  // These would name another of the hub's routes, or another path at the
  // service, once a URL parser had read them.
  for (const path of [
    "/../../data/shared",
    "/v1/items/..",
    "/v1/items/%2e%2e/%2e%2e",
    "/v1/items/.%2E",
    "/v1/items/a%2Fb",
    "/v1/items/a\\..\\b",
    "/v1/items/\t../x",
    "/v1/items/1?x=1",
    "/v1/items/1#x",
    "/v1//items/1",
    "/v1/items/1/",
    "/v1/items/1\n",
    "v1/items/1",
    "",
    undefined,
    7,
  ]) {
    expect.soft(await request(frame, "parts", { path }), `path ${path}`).toEqual(refusal("invalid_path"));
  }
  const ok = "/v1/items/1";
  expect(await request(frame, "../data", { path: ok })).toEqual(refusal("connection_not_found"));
  expect(await request(frame, "parts", { path: ok, method: "DELETE" })).toEqual(refusal("invalid_method"));
  expect(await request(frame, "parts", { path: ok, body: {} })).toEqual(refusal("invalid_body"));
  expect(await request(frame, "parts", { path: ok, etag: "v1\r\nX: 1" })).toEqual(refusal("invalid_etag"));
  expect(await request(frame, "parts", { path: ok, query: { a: ["b"] } })).toEqual(refusal("invalid_query"));
  expect(sent, "none of those left the page").toEqual([]);

  expect(await request(frame, "parts", { path: "/v1/other" })).toEqual(refusal("request_not_allowed"));
  // The same person's connection on another canvas, and one that isn't there.
  expect(await request(frame, "tools", { path: ok })).toEqual(refusal("connection_not_found"));
  expect(await request(frame, "nothing", { path: ok })).toEqual(refusal("connection_not_found"));
  expect(hub.service.requests).toEqual([]);

  hub.service.answer = (req, res) => json(res, 401, { error: "secret detail" });
  const refused = await frame.evaluate(() => scrim.connections.request("parts", { path: "/v1/items/1" }).catch((e) => [e.code, e.message]));
  expect(refused[0]).toBe("connection_error");
  expect(refused[1]).not.toContain("secret detail");
});

test("only as many requests run at once as the bridge allows", async ({ hubPage, hub }) => {
  let release;
  const released = new Promise((resolve) => (release = resolve));
  hub.service.answer = (req, res) => released.then(() => json(res, 200, {}));
  const frame = await open(hubPage, hub, "connected");
  await frame.evaluate(() => {
    const one = () => scrim.connections.request("parts", { path: "/v1/items/1" }).then((r) => r.status, (e) => e.code);
    window.results = Array.from({ length: 9 }, one);
  });
  expect(await frame.evaluate(() => window.results[8])).toBe("busy");
  release();
  expect(await frame.evaluate(() => Promise.all(window.results.slice(0, 8)))).toEqual(Array(8).fill(200));
});

test("other viewers and other canvases get nothing", async ({ hubPage, hub, page: signedOut }) => {
  const list = (frame) => frame.evaluate(() => scrim.connections.list().catch((err) => err.code));
  const unconnected = await open(hubPage, hub, "unconnected");
  expect(await list(unconnected)).toEqual([]);
  expect(await request(unconnected, "parts", { path: "/v1/items/1" })).toEqual(refusal("connection_not_found"));

  // The person the file names, but only a viewer of this canvas.
  const granted = await open(hubPage, hub, "granted");
  expect(await list(granted)).toBe("owner_only");
  expect(await request(granted, "parts", { path: "/v1/items/1" })).toEqual(refusal("owner_only"));

  const secret = await hubPage.evaluate(async () => {
    const resp = await fetch("/api/canvases/connected/grants", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ kind: "link" }),
    });
    return (await resp.json()).link_secret;
  });
  await signedOut.goto(`${hub.canvasURL("connected")}?k=${encodeURIComponent(secret)}`);
  expect(await list(await canvasFrame(signedOut))).toBe("login_required");
  expect(hub.service.requests).toEqual([]);
});

test("the bridge answers only the canvas's own document", async ({ hubPage, hub }) => {
  const frame = await open(hubPage, hub, "connected");
  const ask = ([target, nonce]) => {
    const { port1, port2 } = new MessageChannel();
    const heard = new Promise((resolve) => {
      port1.onmessage = () => resolve("answered");
      setTimeout(() => resolve("ignored"), 500);
    });
    const to = target === "top" ? window.top : window.parent;
    to.postMessage({ scrim: "connections", bridge: nonce, op: "request", name: "parts", method: "GET", path: "/v1/items/1", query: [] }, "*", [port2]);
    return heard;
  };
  const nonce = await frame.evaluate(() => document.documentElement.outerHTML.match(/var BRIDGE = "([^"]+)"/)[1]);
  expect(await frame.evaluate(ask, ["parent", nonce]), "the right nonce, to show this probe works").toBe("answered");
  expect(await frame.evaluate(ask, ["parent", "wrong"])).toBe("ignored");
  expect(await frame.evaluate(ask, ["parent", undefined])).toBe("ignored");

  // A page the canvas embeds, even one that learned the nonce.
  await frame.evaluate(() => {
    const embedded = document.createElement("iframe");
    embedded.srcdoc = "<h2>embedded</h2>";
    document.body.append(embedded);
  });
  await expect.poll(() => frame.childFrames().length).toBe(1);
  expect(await frame.childFrames()[0].evaluate(ask, ["top", nonce])).toBe("ignored");
  expect(hub.service.requests).toHaveLength(1);

  // The frame shows another document before the answer arrives.
  let held;
  hub.service.answer = (req, res) => (held = res);
  await frame.evaluate(() => void scrim.connections.request("parts", { path: "/v1/items/1" }));
  await expect.poll(() => held !== undefined).toBe(true);
  await frame.evaluate(() => void (location.href = "next.html"));
  await frame.waitForURL(/next\.html$/);
  const answered = hubPage.waitForEvent("requestfinished", (req) => req.url().includes("/connections/"));
  json(held, 200, { private: true });
  await answered;
  expect(await frame.evaluate(() => new Promise((resolve) => setTimeout(() => resolve(window.heard), 300)))).toEqual([]);
});

test("a local canvas has no connections", async ({ page: tab, daemon }) => {
  await tab.goto(daemon.canvasURL("connected"));
  const frame = await canvasFrame(tab);
  expect(await frame.evaluate(() => typeof window.scrim?.connections)).toBe("undefined");
});
