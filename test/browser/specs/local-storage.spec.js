import { canvasFrame, expect, test, trackErrors } from "../lib/fixtures.js";

// Pages written for an ordinary website: they use localStorage as it is, in
// their first script, with no scrim API.
const counter = `<!doctype html><title>Counter</title><h1></h1><script>
  localStorage.visits = Number(localStorage.getItem("visits") || 0) + 1;
  document.querySelector("h1").textContent = localStorage.visits;
</script>`;
const hop = `<!doctype html><title>Hop</title><h1></h1><script>
  const seen = JSON.parse(localStorage.getItem("seen") || "[]");
  document.querySelector("h1").textContent = seen.join(",") || "none";
  window.go = (n) => { localStorage.setItem("seen", JSON.stringify([...seen, n])); location.href = "?" + n; };
</script>`;
const plain = { "index.html": "<!doctype html><title>Plain</title><h1>Plain</h1>" };
test.use({
  canvases: { counter: { "index.html": counter }, hop: { "index.html": hop }, api: plain, big: plain, retry: plain, refused: plain, off: plain, tabs: plain, closing: plain },
});

const heading = (page) => page.frameLocator("#canvas-frame").locator("h1");
const isSave = (url) => url.endsWith("/data/local");
// saved waits for the next save the hub accepts.
const saved = (page) => page.waitForResponse((r) => isSave(r.url()) && r.status() === 204);
const store = async (page, fn, arg) => (await canvasFrame(page)).evaluate(fn, arg);

test("an ordinary page keeps its localStorage across reloads, a hub restart and devices", async ({ hub, hubPage: page, browser }) => {
  const errors = trackErrors(page);
  const visit = async (go, n) => {
    const done = saved(page);
    await go();
    await expect(heading(page)).toHaveText(String(n));
    await done;
  };
  await visit(() => page.goto(hub.canvasURL("counter")), 1);
  expect(errors).toEqual([]);
  await visit(() => page.reload(), 2);
  await hub.restart();
  await visit(() => page.reload(), 3);
  const phone = await browser.newContext({ storageState: hub.storageState });
  const other = await phone.newPage();
  await other.goto(hub.canvasURL("counter"));
  await expect(heading(other)).toHaveText("4");
  await phone.close();
});

test("a write is there on the next page of the frame, before the hub has it", async ({ hub, hubPage: page }) => {
  let release;
  const held = new Promise((r) => (release = r));
  await page.route("**/data/local", async (route) => {
    await held;
    await route.continue();
  });
  await page.goto(hub.canvasURL("hop"));
  for (const [n, want] of [["a", "a"], ["b", "a,b"], ["c", "a,b,c"]]) {
    await store(page, (n) => { window.name = "mine"; setTimeout(() => window.go(n)); }, n);
    await expect(heading(page)).toHaveText(want);
    expect(await store(page, () => window.name), "the page's own window.name").toBe("mine");
  }
  // Two saves: the one held, then everything after it as one.
  const both = saved(page).then(() => saved(page));
  release();
  await both;
  await page.reload();
  await expect(heading(page)).toHaveText("a,b,c");
});

test("it behaves like the browser's own localStorage", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("api"));
  const script = () => {
    const s = localStorage, out = {};
    s.setItem("a", 1);
    s.b = { toString: () => "two" };
    s["any key / \u2028 é😀 </script>"] = "\u0000\n\"\\\ud800";
    s.setItem("getItem", "shadow");
    s.setItem("__proto__", "p");
    out.values = [s.getItem("a"), s.b, s.missing, s.getItem("missing"), s.getItem("getItem"), typeof s.getItem, s.getItem("__proto__")];
    out.length = s.length;
    out.has = ["a" in s, "zz" in s, Object.hasOwn(s, "a"), s instanceof Storage];
    delete s.a;
    s.removeItem("b");
    out.keys = [Array.from({ length: s.length }, (_, i) => s.key(i)).sort(), s.key(99)];
    s.removeItem("getItem");
    // Browsers disagree on whether Object.keys lists __proto__.
    out.own = Object.keys(s).filter((k) => k !== "__proto__");
    try { s.setItem("only one"); } catch (e) { out.arity = e.name; }
    return out;
  };
  const odd = "any key / \u2028 é😀 </script>";
  const done = saved(page);
  const got = await store(page, script);
  expect(got).toEqual({
    values: ["1", "two", undefined, null, "shadow", "function", "p"],
    length: 5,
    has: [true, false, true, true],
    keys: [["__proto__", odd, "getItem"].sort(), null],
    own: [odd],
    arity: "TypeError",
  });
  // The same script gives the same answers on the real one.
  const real = await page.context().newPage();
  await real.route("http://real.test/", (route) => route.fulfill({ contentType: "text/html", body: "<h1>real</h1>" }));
  await real.goto("http://real.test/");
  expect(await real.evaluate(script), "the browser's own").toEqual(got);
  await real.close();

  await done;
  await page.reload();
  expect(await store(page, (odd) => [localStorage.length, localStorage.getItem(odd).split("").map((c) => c.charCodeAt(0)), localStorage.getItem("a"), localStorage.getItem("__proto__")], odd))
    .toEqual([2, [0, 10, 34, 92, 0xd800], null, "p"]);
  const cleared = saved(page);
  await store(page, () => { localStorage.clear(); localStorage.after = "clear"; });
  await cleared;
  await page.reload();
  expect(await store(page, () => JSON.stringify(localStorage))).toBe('{"after":"clear"}');
});

test("it holds far more than a browser does, and says so when it is full", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("big"));
  const done = saved(page);
  await store(page, () => { for (let i = 0; i < 4; i++) localStorage["part" + i] = String(i).repeat(5 * 1024 * 1024); });
  await done;
  await page.reload();
  const parts = () => store(page, () => [0, 1, 2, 3].map((i) => [localStorage["part" + i].length / 1024 / 1024, localStorage["part" + i][9]]));
  expect(await parts()).toEqual([[5, "0"], [5, "1"], [5, "2"], [5, "3"]]);
  expect(await store(page, () => {
    try {
      localStorage.setItem("part0", "x".repeat(64 * 1024 * 1024));
    } catch (e) {
      return [e.name, e instanceof DOMException];
    }
  })).toEqual(["QuotaExceededError", true]);
  expect(await parts(), "a refused write changes nothing").toEqual([[5, "0"], [5, "1"], [5, "2"], [5, "3"]]);
});

test("saving is retried until the hub answers, keeping only the newest value", async ({ hub, hubPage: page }) => {
  const bodies = [];
  await page.route("**/data/local", (route) => {
    bodies.push(route.request().postData());
    if (bodies.length === 1) return route.abort();
    if (bodies.length === 2) return route.fulfill({ status: 503 });
    return route.continue();
  });
  await page.goto(hub.canvasURL("retry"));
  const done = saved(page);
  await store(page, () => { localStorage.a = "old"; localStorage.b = "gone"; });
  await expect.poll(() => bodies.length).toBe(1);
  await store(page, () => { localStorage.a = "new"; localStorage.removeItem("b"); });
  await done;
  expect(bodies.at(-1)).toBe('["a","new"]\n["b"]\n');
  await page.reload();
  expect(await store(page, () => JSON.stringify(localStorage))).toBe('{"a":"new"}');
});

test("a save the hub refuses is reported and not retried", async ({ hub, hubPage: page }) => {
  let tries = 0;
  await page.route("**/data/local", (route) => { tries++; return route.fulfill({ status: 413, json: { code: "quota_exceeded", error: "full up" } }); });
  await page.goto(hub.canvasURL("refused"));
  const warning = page.waitForEvent("console", (m) => m.type() === "warning");
  await store(page, () => { localStorage.a = "1"; });
  expect((await warning).text()).toContain("not saved: full up");
  await page.waitForTimeout(1500);
  expect(tries).toBe(1);
  expect(await store(page, () => localStorage.a)).toBe("1");
});

test("a change made just before the tab leaves is saved", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("closing"));
  const first = saved(page);
  await store(page, () => { localStorage.first = "1"; });
  await first;
  // Inside the pause between saves, so only leaving sends it.
  await store(page, () => { localStorage.last = "2"; });
  await page.goto("about:blank");
  await expect.poll(async () => {
    await page.goto(hub.canvasURL("closing"));
    return store(page, () => localStorage.last);
  }).toBe("2");
});

test("two tabs changing different keys keep both", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("tabs"));
  const other = await page.context().newPage();
  await other.goto(hub.canvasURL("tabs"));
  await Promise.all([page, other].map(async (p, i) => {
    const done = saved(p);
    await store(p, (i) => { localStorage["tab" + i] = "x"; }, i);
    await done;
  }));
  await page.reload();
  expect(await store(page, () => Object.keys(localStorage).sort())).toEqual(["tab0", "tab1"]);
});

test("with nowhere to save, it still works until the tab is reloaded", async ({ hub, hubPage: page }) => {
  await hub.restart(() => hub.args.push("--disable-capabilities", "storage.viewer@off"));
  const posts = [];
  page.on("request", (r) => isSave(r.url()) && posts.push(r.url()));
  await page.goto(hub.canvasURL("off"));
  await store(page, () => { localStorage.a = "1"; setTimeout(() => (location.href = "?again")); });
  await expect.poll(() => store(page, () => location.search).catch(() => "")).toBe("?again");
  expect(await store(page, () => localStorage.a)).toBe("1");
  await page.reload();
  expect(await store(page, () => localStorage.length)).toBe(0);
  expect(posts).toEqual([]);
});
