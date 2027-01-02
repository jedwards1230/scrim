import { canvasFrame, expect, test } from "../lib/fixtures.js";

const files = { "index.html": "<!doctype html><h1>Board</h1>" };
test.use({ canvases: { board: files, readonly: files }, hubRoles: { readonly: "editor" } });

test("scope binding and guarded writes survive overlapping editors without dropping a peer's work", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("board"));
  const result = await (await canvasFrame(page)).evaluate(async () => {
    const shared = await scrim.use("storage.shared");
    const mine = await scrim.use("storage.viewer");
    const code = (promise) => promise.then(() => "accepted", (e) => e.code);
    await mine.set("a", "private", { scope: "shared" });
    const absent = await shared.read("a");
    await shared.set("a", null, { expectedVersion: null });
    const record = await shared.read("a");
    const create = await code(shared.set("a", 0, { expectedVersion: null }));
    const reviewed = { expectedVersion: record.version };
    const outcomes = await Promise.all([1, 2].map((n) => code(shared.set("a", n, reviewed))));
    const remove = await code(shared.delete("a", reviewed));
    const stale = await code(shared.set("a", 3, { expectedVersion: undefined }));
    const winner = await shared.read("a");
    await shared.delete("a", { expectedVersion: winner.version });
    return { absent, stored: record.value, create, outcomes, remove, stale, winner: winner.value,
      removed: await shared.get("a"), mine: await mine.get("a"), unknown: await code(scrim.use("comments")) };
  });
  expect(result.outcomes.slice().sort()).toEqual(["accepted", "precondition_failed"]);
  expect(result).toMatchObject({ absent: null, stored: null, create: "precondition_failed", remove: "precondition_failed",
    stale: "invalid_precondition", winner: result.outcomes.indexOf("accepted") + 1, removed: null, mine: "private", unknown: "unavailable" });
});

test("policy narrows both discovery and legacy operations without disabling neighboring canvases", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("board"));
  const before = await (await canvasFrame(page)).evaluate(async () => {
    const shared = await scrim.use("storage.shared");
    await shared.set("draft", "saved");
    return shared.read("draft");
  });
  await hub.restart(() => hub.args.push("--disable-capabilities", "storage.viewer@readonly,comments@readonly"));
  await page.goto(hub.canvasURL("readonly"));
  await expect(page.locator("#comments-toggle")).toHaveCount(0);
  const result = await (await canvasFrame(page)).evaluate(async () => {
    const code = (promise) => promise.then(() => "accepted", (e) => e.code);
    return { available: await scrim.capabilities(), handle: await code(scrim.use("storage.viewer")),
      legacy: await code(scrim.storage.set("key", true)), shared: await code((await scrim.use("storage.shared")).set("key", true)) };
  });
  expect(result).toEqual({ available: { "storage.shared": { write: false }, "collections.shared": { write: true } },
    handle: "unavailable", legacy: "capability_disabled", shared: "forbidden" });
  await page.goto(hub.canvasURL("board"));
  await expect(page.locator("#comments-toggle")).toBeVisible();
  expect(await (await canvasFrame(page)).evaluate(async (version) => {
    const shared = await scrim.use("storage.shared");
    const code = await shared.set("draft", "stale", { expectedVersion: version }).then(() => "accepted", (e) => e.code);
    return [code, await shared.get("draft")];
  }, before.version)).toEqual(["precondition_failed", "saved"]);
  expect(await (await canvasFrame(page)).evaluate(() => scrim.capabilities())).toEqual({
    "storage.viewer": { write: true }, "storage.shared": { write: true }, "collections.shared": { write: true },
  });
});
