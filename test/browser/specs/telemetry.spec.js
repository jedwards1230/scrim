import { readFileSync } from "node:fs";
import path from "node:path";

import { test as base } from "@playwright/test";

import { canvasFrame, expect } from "../lib/fixtures.js";
import { Collector, Hub } from "../lib/servers.js";

const PLAN = "# Plan\n\nFirst part.\n";

// A hub of its own for each test: what it measured is sent when it stops.
const test = base.extend({
  collector: async ({}, use) => {
    const collector = new Collector();
    await collector.start();
    await use(collector);
    await collector.stop();
  },
  hub: async ({ browser, collector }, use) => {
    const hub = new Hub({ plan: { "plan.md": PLAN } });
    hub.env = { SCRIM_HUB_TELEMETRY: "metrics,traces,browser", OTEL_EXPORTER_OTLP_ENDPOINT: collector.url };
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

const onDisk = (hub) => readFileSync(path.join(hub.dataDir, "canvases", "plan", "plan.md"), "utf8");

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

test("a browser that asks not to be tracked sends nothing", async ({ page, hub }) => {
  await page.addInitScript(() => Object.defineProperty(navigator, "globalPrivacyControl", { value: true }));
  const sent = [];
  page.on("request", (req) => (req.url().endsWith("/__telemetry") || req.headers().traceparent) && sent.push(req.url()));
  await edit(page, hub);
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent("pagehide")));
  await page.waitForTimeout(300);
  expect(sent).toEqual([]);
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
