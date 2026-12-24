import { canvasFrame, expect, test } from "../lib/fixtures.js";

test.use({ canvases: { storage: { "index.html": "<!doctype html><title>Storage</title><h1>Storage</h1>" } } });

test("scrim.storage keeps viewer and shared values across a reload and a hub restart", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("storage"));

  const readBoth = async () =>
    (await canvasFrame(page)).evaluate(async () => ({
      viewer: await scrim.storage.get("count"),
      shared: await scrim.storage.get("count", { scope: "shared" }),
    }));
  expect(await readBoth()).toEqual({ viewer: null, shared: null });

  await (await canvasFrame(page)).evaluate(async () => {
    await scrim.storage.set("count", { mine: 1 });
    await scrim.storage.set("count", { everyone: 2 }, { scope: "shared" });
  });
  const saved = { viewer: { mine: 1 }, shared: { everyone: 2 } };

  await page.reload();
  expect(await readBoth(), "after a page reload").toEqual(saved);

  await hub.restart();
  await page.reload();
  expect(await readBoth(), "after a hub restart").toEqual(saved);
});
