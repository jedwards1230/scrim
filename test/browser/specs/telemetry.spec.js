import { readFileSync } from "node:fs";
import path from "node:path";

import { test as base } from "@playwright/test";

import { canvasFrame, expect } from "../lib/fixtures.js";
import { Collector, Hub } from "../lib/servers.js";

const PLAN = "# Plan\n\nFirst part.\n";
// Just under what the editor saves as its page closes.
const LONG = PLAN + "\n" + "Some more words.\n\n".repeat(3320);

// A hub of its own for each test: what it measured is sent when it stops.
const test = base.extend({
  signals: ["metrics,traces,browser", { option: true }],
  collector: async ({}, use) => {
    const collector = new Collector();
    await collector.start();
    await use(collector);
    await collector.stop();
  },
  hub: async ({ browser, collector, signals }, use) => {
    const hub = new Hub({ plan: { "plan.md": PLAN }, long: { "plan.md": LONG } });
    hub.env = { SCRIM_HUB_TELEMETRY: signals, OTEL_EXPORTER_OTLP_ENDPOINT: collector.url };
    try {
      await hub.start(browser);
      await use(hub);
    } finally {
      await hub.stop();
    }
  },
  page: async ({ browser, hub }, use) => {
    const context = await browser.newContext({ storageState: hub.storageState });
    await use(await context.newPage());
    await context.close();
  },
});

const onDisk = (hub, id = "plan") => readFileSync(path.join(hub.dataDir, "canvases", id, "plan.md"), "utf8");

async function edit(page, hub) {
  await page.goto(hub.canvasURL("plan"));
  await canvasFrame(page);
  await page.getByRole("button", { name: "Edit" }).click();
  await expect(page.locator("#edit-status")).toHaveText("");
  const text = page.frameLocator("#edit-frame").getByRole("textbox", { name: "Document" });
  await text.getByText("First part.").click();
  await page.keyboard.press("End");
  await page.keyboard.type(" And more.", { delay: 150 });
  await expect(page.locator("#edit-status")).toHaveText("Saved");
}

// leave closes the page the way a person does and waits for what it sends.
async function leave(page) {
  const sent = page.waitForResponse((resp) => resp.url().endsWith("/__telemetry"));
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent("pagehide")));
  expect((await sent).status()).toBe(204);
}

test("a hub that was asked to measures the page, the editor and the time spent", async ({ page, hub, collector }) => {
  await edit(page, hub);
  await page.waitForTimeout(1500); // two ticks of its clock
  await page.getByRole("button", { name: "Done" }).click();
  await expect(page.locator("#edit-frame")).toHaveCount(0);
  await leave(page);
  const { series, spans } = await collector.finish(hub);

  const active = Object.fromEntries(series("scrim.browser.active.time").map((s) => [s["scrim.activity"], s]));
  expect(active.edit.sum).toBeGreaterThan(1);
  expect(active.edit.sum).toBeLessThan(30);
  expect(active.edit["scrim.device"]).toBe("desktop");
  const [session] = series("scrim.browser.editor.session.active.time");
  expect(session.count).toBe(1);
  expect(session.sum).toBeCloseTo(active.edit.sum, 3);

  const [opened] = series("scrim.browser.editor.open.duration");
  expect(opened).toMatchObject({ count: 1, "scrim.outcome": "ok", "scrim.file.size": "10KB" });
  const [keys] = series("scrim.browser.editor.key.delay");
  expect(keys.count).toBeGreaterThanOrEqual(1);
  expect(keys.count).toBeLessThan(5); // of the eleven that were pressed
  expect(keys.sum).toBeLessThan(5);
  expect(series("scrim.browser.page.open.duration")[0].count).toBe(1);
  expect(series("scrim.browser.errors")).toEqual([]);

  // Each piece of work is one trace, from the browser through to the hub.
  const the = (from, name) => spans.filter((s) => s.from === from && s.name === name);
  const [open] = the("scrim-hub-browser", "open canvas");
  const shown = the("scrim-hub", "GET /c/{id}/").find((s) => s.spanId === open.parentSpanId);
  expect(shown.traceId).toBe(open.traceId);
  const [editor] = the("scrim-hub-browser", "open editor");
  expect(the("scrim-hub", "GET /api/canvases/{id}/files/{path...}").map((s) => s.parentSpanId)).toContain(editor.spanId);
  const saves = the("scrim-hub-browser", "save");
  expect(series("scrim.browser.editor.save.duration").reduce((n, s) => n + s.count, 0)).toBe(saves.length);
  expect(saves.length).toBeGreaterThan(0);
  for (const save of saves) {
    const [put] = the("scrim-hub", "PUT /api/canvases/{id}/files/{path...}").filter((s) => s.parentSpanId === save.spanId);
    expect(put.traceId).toBe(save.traceId);
    expect(Math.abs(Number(BigInt(put.startTimeUnixNano) - BigInt(save.startTimeUnixNano)) / 1e6)).toBeLessThan(1000);
  }
  expect(JSON.stringify([collector.metrics, spans])).not.toMatch(/plan|more|browser\.example/i);
});

test("scrolling alone keeps the time going, in the canvas and in the editor", async ({ page, hub, collector }) => {
  await page.clock.install();
  // Playwright's own calls count as clicks here, and scrolling doesn't.
  await page.addInitScript(() => Object.defineProperty(navigator, "userActivation", { value: { isActive: false } }));
  await page.goto(hub.canvasURL("long"));
  const frame = await canvasFrame(page);
  await page.mouse.move(400, 400);
  const scrollIn = async (inside) => {
    await page.waitForTimeout(1100); // it is told once a second at most
    await page.mouse.wheel(0, 300);
    const scrolled = () => inside.evaluate(() => Math.max(...[...document.querySelectorAll("*")].map((e) => e.scrollTop)));
    await expect.poll(scrolled).toBeGreaterThan(0);
    await page.waitForTimeout(200);
  };
  await page.clock.runFor(290_000);
  await scrollIn(frame);
  await page.clock.runFor(290_000);
  await page.getByRole("button", { name: "Edit" }).click();
  await expect(page.locator("#edit-status")).toHaveText("");
  await page.mouse.move(400, 400);
  await page.clock.runFor(50_000);
  await scrollIn(await (await page.locator("#edit-frame").elementHandle()).contentFrame());
  await page.clock.runFor(50_000);
  await leave(page);
  const { series } = await collector.finish(hub);
  const active = Object.fromEntries(series("scrim.browser.active.time").map((s) => [s["scrim.activity"], s.sum]));
  expect(active.read).toBeGreaterThan(550); // 300 without the scroll
  expect(active.edit).toBeGreaterThan(90); // 60
});

test("a browser that asks not to be tracked sends nothing", async ({ page, hub }) => {
  await page.addInitScript(() => Object.defineProperty(navigator, "globalPrivacyControl", { value: true }));
  const sent = [];
  page.on("request", (req) => (req.url().endsWith("/__telemetry") || req.headers().traceparent) && sent.push(req.url()));
  await edit(page, hub);
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent("pagehide")));
  await page.waitForTimeout(300);
  expect(sent).toEqual([]);
});

test.describe("on a hub that measures every browser", () => {
  test.use({ signals: "metrics,every-browser" });
  test("one that asks not to be tracked is measured too", async ({ page, hub, collector }) => {
    await page.addInitScript(() => Object.defineProperty(navigator, "globalPrivacyControl", { value: true }));
    await page.goto(hub.canvasURL("plan"));
    await canvasFrame(page);
    await leave(page);
    const { series } = await collector.finish(hub);
    expect(series("scrim.browser.page.open.duration")[0].count).toBe(1);
  });
});

test("measuring that breaks doesn't get in the way of a save", async ({ page, hub }) => {
  await page.addInitScript(() => {
    crypto.getRandomValues = () => {
      throw new Error("broken");
    };
  });
  await edit(page, hub);
  expect(onDisk(hub)).toBe("# Plan\n\nFirst part. And more.\n");
  await leave(page);
});

test("a full batch doesn't take the place of the last save of a closing page", async ({ page, hub, collector }) => {
  await page.goto(hub.canvasURL("long"));
  await canvasFrame(page);
  await page.getByRole("button", { name: "Edit" }).click();
  await page.frameLocator("#edit-frame").getByRole("textbox", { name: "Document" }).getByText("First part.").click();
  await page.keyboard.press("End");
  await page.waitForTimeout(1200); // some time to report
  await page.evaluate(() => {
    for (let i = 0; i < 100; i++) window.scrimMeasure("key", 5);
  });
  await page.keyboard.type(" Quick.");
  await page.waitForTimeout(500); // the page has the text, and hasn't saved it yet
  page.on("dialog", (dialog) => dialog.accept()); // "Leave site?"
  await page.goto(hub.url);
  await expect.poll(() => onDisk(hub, "long")).toContain("First part. Quick.");
  // It arrives too, with some of the keys left out.
  const { series } = await collector.finish(hub);
  expect(series("scrim.browser.editor.session.active.time")[0].count).toBe(1);
  expect(series("scrim.browser.active.time").map((s) => s["scrim.activity"])).toContain("edit");
  expect(series("scrim.browser.editor.key.delay")[0].count).toBeLessThan(100);
});

test.describe("on a hub that keeps no traces", () => {
  test.use({ signals: "metrics,browser" });
  test("opening a page is timed without one", async ({ page, hub, collector }) => {
    await page.goto(hub.canvasURL("plan"));
    await canvasFrame(page);
    const sent = page.waitForRequest((req) => req.url().endsWith("/__telemetry"));
    await leave(page);
    expect((await sent).postDataJSON().timed).toMatchObject([{ name: "page.open", trace: "" }]);
    const { series } = await collector.finish(hub);
    expect(series("scrim.browser.page.open.duration")[0].count).toBe(1);
  });
});
