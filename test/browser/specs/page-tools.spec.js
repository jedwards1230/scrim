// scrim.use("tools"): the prompts, what the page is told, and whose data it gets.
// Every check behind a call is in internal/server/pagetools_test.go.
import { readFile } from "node:fs/promises";

import { expect, test, canvasFrame, mark, marked, waitForLiveStream, VIEWPORTS } from "../lib/fixtures.js";
import { allowTools, prompt } from "../lib/page-tools.js";

const PAGE = `<!doctype html><title>Beds</title><h1>Beds</h1><p id="notes"></p><script>
  var PAGE_RAN = true;
  const seen = [];
  const ready = scrim.use("tools").then((tools) => {
    tools.onStatus("notes", async (status) => {
      seen.push(status);
      notes.className = status === "ready" ? "" : "scrim-placeholder";
      notes.textContent = status === "ready" ? (await tools.call("notes", "search", { q: "beds" })).person : status;
    });
    return tools;
  });
  const call = (...args) => ready.then((tools) => tools.call(...args)).then((v) => v.person, (e) => e.code);
</script>`;
const files = { "index.html": PAGE, "scrim.json": '{"tools":{"notes":["search"]}}' };

// Each worker has a hub of its own. Tests that share a canvas here must still
// pass alone and in any order, since they may run in different workers.
test.describe.configure({ mode: "parallel" });
test.use({
  canvases: {
    ...Object.fromEntries(["flow", "later", "shared", "edits", "down", "kept", "saves", "denied", "blip", "again", "stays", "doubted", "lost", "mended", "ended", "refused", "hiccup", "files", "names", "sheet", "late", "older"].map((id) => [id, files])),
    action: {
      ...files,
      "index.html": `<!doctype html><title>Tools</title><button>Ask</button><button data-long>Ask with details</button><p id="notes"></p><script>
        document.querySelectorAll("button").forEach((button) => button.onclick = async () => {
          const tools = await scrim.use("tools");
          const args = { q: "<img data-fake>", tag: "sample\\u034f", "مثال": 500 };
          if (button.hasAttribute("data-long")) args.records = Array.from({ length: 70 }, (_, i) => "Fixture note " + (i + 1));
          try { notes.textContent = (await tools.call("notes", "search", args)).person; }
          catch (err) { notes.textContent = err.code; }
        });
      </script>`,
    },
    plain: { "index.html": PAGE },
  },
  hubTools: { notes: ["search", "list"] },
  hubAuthors: ["cleo", "dee", "eve"],
});

const notes = (page) => page.frameLocator("#canvas-frame").locator("#notes");
const button = (page, name) => prompt(page).getByRole("button", { name, exact: true });
const inFrame = async (page, expression) => (await canvasFrame(page)).evaluate(expression);

// grant shares a canvas from its owner's browser, and returns the answer.
const grant = async (page, id, to) => {
  const [status, body] = await page.evaluate(
    ([id, body]) => fetch(`/api/canvases/${id}/grants`, { method: "POST", body }).then(async (r) => [r.status, await r.json()]),
    [id, JSON.stringify(to)],
  );
  expect(status).toBe(201);
  return body;
};
const person = (name, role) => ({ kind: "user", target: `${name}@browser.example`, role });

// edit writes a file of a canvas with a person's device, and waits for the live
// reload, as post does: a page loaded before that went out would be loaded again
// under the test.
const edit = async (hub, token, id, name, body) => {
  const auth = { Authorization: `Bearer ${token}` };
  const file = `${hub.url}/api/canvases/${id}/files`;
  const version = (await fetch(file, { headers: auth })).headers.get("ETag");
  const resp = await fetch(`${file}/${name}`, { method: "PUT", headers: { ...auth, "If-Match": version }, body });
  expect(resp.ok, await resp.text()).toBe(true);
  await hub.reloadSent(id);
};
const tools = (page) => page.getByRole("button", { name: "Tools", exact: true });

// editor returns the device token of someone who may edit this canvas.
const editor = async (hub, browser, page, id, name) => {
  // First of all, or nobody is known by that address yet, which ends approvals.
  const theirs = await hub.signIn(browser, name);
  await grant(page, id, person(name, "editor"));
  const token = await hub.mintToken(theirs, "CLI");
  await theirs.context().close();
  await hub.toolServer();
  return token;
};

test("a page reads once its viewer connected and allowed it, until they stop it", async ({ hub, browser }) => {
  // A session of its own has connected nothing, whatever ran here before.
  const page = await hub.signIn(browser, "person");
  await page.goto(hub.canvasURL("flow"));
  await expect(prompt(page)).toContainText("Connect notes?");
  await expect(prompt(page)).toContainText("“flow”, your page");
  // The page is out of sight and out of reach meanwhile.
  await expect(page.locator("#canvas-frame")).toBeHidden();
  expect(await page.locator("#canvas-frame").evaluate((frame) => frame.inert)).toBe(true);
  // Script has no real click to give.
  await page.waitForTimeout(700);
  await button(page, "Connect notes").evaluate((b) => b.click());
  await expect(button(page, "Connect notes")).toBeVisible();

  await button(page, "Connect notes").click();
  await expect(prompt(page).getByRole("heading")).toHaveText("Let “flow” read from notes?");
  expect(page.url()).toBe(hub.canvasURL("flow"));
  await expect(prompt(page).locator(".tools-cards bdi")).toHaveText(["notes", "Search"]);
  await expect(prompt(page)).toContainText("Allow it only if you trust everyone who can edit it.");
  await button(page, "Allow").evaluate((b) => b.click());
  await button(page, "Allow").click();
  await expect(notes(page)).toHaveText("browser-person");
  expect(await inFrame(page, "seen")).toEqual(["approve", "ready"]);
  expect(await inFrame(page, 'call("notes", "list")')).toBe("not_listed");

  await hub.restart();
  await page.goto(hub.canvasURL("flow"));
  await expect(notes(page)).toHaveText("browser-person");

  await tools(page).click();
  await expect(prompt(page)).toContainText("You allowed this page to read");
  await button(page, "Stop allowing").click();
  await expect(notes(page)).toHaveText("declined");
  await expect(prompt(page)).toBeHidden();
  expect(await inFrame(page, 'call("notes", "search")')).toBe("declined");
  await page.reload();
  await expect(notes(page)).toHaveText("declined");
  await tools(page).click();
  await button(page, "Review").click();
  await button(page, "Allow").click();
  await expect(notes(page)).toHaveText("browser-person");
  await page.context().close();
});

test("not now leaves placeholders, and can be taken back", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL("later"));
  // It asks to connect, or only to allow when another test here has connected.
  await expect(prompt(page)).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(notes(page)).toHaveText("declined");
  await expect(prompt(page)).toBeHidden();
  await expect(notes(page)).toHaveCSS("border-top-style", "dashed");
  await page.reload();
  await expect(notes(page)).toHaveText("declined");
  await expect(prompt(page)).toBeHidden();

  await tools(page).click();
  await button(page, "Review").click();
  await allowTools(page, hub, "later");
  await expect(notes(page)).toHaveText("browser-person");
});

test("each person sees their own data on a shared page, and a link shows none", async ({ hub, hubPage: page, browser }) => {
  await allowTools(page, hub, "shared");
  await grant(page, "shared", person("ana", "viewer"));
  const link = await grant(page, "shared", { kind: "link" });

  const ana = await hub.signIn(browser, "ana");
  await ana.goto(hub.canvasURL("shared"));
  await expect(prompt(ana)).toContainText("a page by person@browser.example");
  await expect(prompt(ana).locator("bdi", { hasText: "person@browser.example" })).toBeVisible();
  await allowTools(ana, hub, "shared");
  await expect(notes(ana)).toHaveText("ana");
  await expect(notes(page)).toHaveText("browser-person");
  expect(await inFrame(page, 'call("notes", "search")')).toBe("browser-person");

  // Someone with only the link: signed in, and not.
  const address = `${hub.canvasURL("shared")}?k=${link.link_secret}`;
  const visitors = [await hub.signIn(browser, "bo"), await (await browser.newContext()).newPage()];
  for (const visitor of visitors) {
    await visitor.goto(address);
    await expect(notes(visitor)).toHaveText("no_access");
    await expect(prompt(visitor)).toBeHidden();
  }
  expect(await inFrame(visitors[0], 'call("notes", "search")')).toBe("no_access");
  expect(await inFrame(visitors[1], 'call("notes", "search")')).toBe("login_required");
  for (const other of [ana, ...visitors]) await other.context().close();
});

test("an edit doesn't ask again, until the page wants another tool", async ({ hub, hubPage: page, browser }) => {
  await allowTools(page, hub, "edits");
  await waitForLiveStream(page);
  const cleo = await editor(hub, browser, page, "edits", "cleo");
  const own = await page.context().newPage();
  const token = await hub.mintToken(own, "CLI");
  await own.close();

  const edited = (words) => PAGE.replace("<h1>Beds", `<h1>${words}`);
  await edit(hub, token, "edits", "index.html", edited("My beds"));
  await expect(page.frameLocator("#canvas-frame").locator("h1")).toHaveText("My beds");
  await expect(notes(page)).toHaveText("browser-person");
  await expect(prompt(page)).toBeHidden();

  // Nor does one by an author the hub trusts.
  await edit(hub, cleo, "edits", "index.html", edited("Cleo's beds"));
  await expect(page.frameLocator("#canvas-frame").locator("h1")).toHaveText("Cleo's beds");
  await expect(notes(page)).toHaveText("browser-person");
  await expect(prompt(page)).toBeHidden();

  await edit(hub, cleo, "edits", "scrim.json", '{"tools":{"notes":["search","list"]}}');
  await expect(prompt(page)).toContainText("Something about this page or its tools changed since you allowed it.");
  await expect(prompt(page).locator(".tools-cards bdi")).toHaveText(["notes", "List", "Search"]);
  await button(page, "Not now").click();
  await expect(notes(page)).toHaveText("declined");
});

// The document in the frame has no say in when it goes: it may be the one that
// somebody just replaced.
test("an edit replaces a page that ignores it", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "stays");
  await expect(notes(page)).toHaveText("browser-person");
  await waitForLiveStream(page);
  await mark(page);
  await inFrame(page, `addEventListener("message", (e) => {
    if (e.data.scrim !== "reload") return;
    e.stopImmediatePropagation();
    parent.postMessage({ scrim: "ready" }, "*");
  }, true)`);
  const own = await page.context().newPage();
  const token = await hub.mintToken(own, "CLI");
  await own.close();
  await edit(hub, token, "stays", "index.html", PAGE.replace("<h1>Beds", "<h1>New beds"));
  await expect(page.frameLocator("#canvas-frame").locator("h1")).toHaveText("New beds");
  await expect(notes(page)).toHaveText("browser-person");
  expect(await marked(page)).toBe(false);
});

// An open dialog holds an edit's reload back, but this one has begun already.
test("Tools, opened while the page is being loaded again, stays open", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "stays");
  await expect(notes(page)).toHaveText("browser-person");
  await mark(page);
  await page.evaluate(() => {
    // What an edit does, just before the button gets the click.
    addEventListener("click", () => dispatchEvent(new Event("scrim-reload-frame")), { capture: true, once: true });
    addEventListener("click", () => (sessionStorage.opened = document.getElementById("tools-dialog").open), { once: true });
  });
  await tools(page).click();
  await expect.poll(() => marked(page).catch(() => true)).toBe(false);
  expect(await page.evaluate(() => sessionStorage.opened)).toBe("true");
  await expect(prompt(page)).toContainText("You allowed this page to read");

  // Closed, it stays closed.
  await button(page, "Close").click();
  await page.reload();
  await expect(notes(page)).toHaveText("browser-person");
  await expect(prompt(page)).toBeHidden();
});

// The new session has its own logins and frames, but the approval is the person's.
test("signing in again cuts off an open page, which asks to connect only", async ({ hub, browser }) => {
  const page = await hub.signIn(browser, "person");
  await allowTools(page, hub, "again");
  await expect(notes(page)).toHaveText("browser-person");

  const other = await page.context().newPage();
  await other.goto(`${hub.url}/auth/login`);
  await other.locator("#account-btn").waitFor();
  // With that answer the shell loads the page again, which could take the answer
  // along before it is read here. So that waits until it was.
  await mark(page);
  await page.evaluate(() => {
    const dispatch = window.dispatchEvent.bind(window);
    window.waiting = [];
    window.dispatchEvent = (e) => (e.type === "scrim-reload-frame" ? waiting.push(() => dispatch(e)) : dispatch(e));
  });
  expect(await inFrame(page, 'call("notes", "search")')).toBe("changed");
  expect(await page.evaluate(() => waiting.length)).toBe(1);
  await page.evaluate(() => void setTimeout(waiting[0]));
  await expect.poll(() => marked(page).catch(() => true)).toBe(false);
  await expect(prompt(page)).toContainText("Connect notes?");
  await button(page, "Connect notes").click();
  await expect(notes(page)).toHaveText("browser-person");
  await expect(prompt(page)).toBeHidden(); // allowed already
});

test("a tool server that is down shows, and comes back", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "down");
  await expect(notes(page)).toHaveText("browser-person");
  await hub.toolServer({ down: true });
  expect(await inFrame(page, 'call("notes", "search")')).toBe("down");
  await expect(notes(page)).toHaveText("down");
  await hub.toolServer();
  expect(await inFrame(page, 'call("notes", "search")')).toBe("browser-person");
  await expect(notes(page)).toHaveText("browser-person");
});

test("a server that failed several calls at once is tried again after one wait", async ({ hub, hubPage: page }) => {
  await page.clock.install();
  await allowTools(page, hub, "blip");
  await expect(notes(page)).toHaveText("browser-person");
  await hub.toolServer({ down: true });
  expect(await inFrame(page, 'Promise.all([1, 2, 3, 4].map(() => call("notes", "search")))')).toEqual(Array(4).fill("down"));
  await hub.toolServer();
  await expect(notes(page)).toHaveText("down");
  await page.clock.runFor(31_000);
  await expect(notes(page)).toHaveText("browser-person");
});

test("tools come back after the hub couldn't say how they are", async ({ hub, hubPage: page }) => {
  await page.clock.install();
  await allowTools(page, hub, "blip");
  let broken = true;
  await page.route("**/api/canvases/blip/tools", (route) => (broken ? route.fulfill({ status: 503 }) : route.continue()));
  await page.reload();
  await expect(notes(page)).toHaveText("down");
  await page.clock.runFor(31_000);
  await expect(notes(page)).toHaveText("down");
  broken = false;
  await page.clock.runFor(61_000);
  await expect(notes(page)).toHaveText("browser-person");
  // Or as soon as the person looks.
  broken = true;
  await page.reload();
  await expect(notes(page)).toHaveText("down");
  broken = false;
  await tools(page).click();
  await expect(notes(page)).toHaveText("browser-person");
});

test("what a page read can't be kept where its author finds it", async ({ hub, hubPage: page, browser }) => {
  await allowTools(page, hub, "kept");
  const save = (scope) =>
    `scrim.use("storage.${scope}").then((s) => s.set("note", "secret")).then(() => "saved", (e) => e.code)`;
  expect(await inFrame(page, save("shared"))).toBe("forbidden");
  expect(await inFrame(page, save("viewer"))).toBe("saved");
  await inFrame(page, 'window.name = "secret"');
  // Nor by asking scrim to put it in the address, or on a comment.
  const url = page.url();
  await inFrame(page, 'parent.postMessage({ scrim: "line", hash: "#L1234" }, "*")');
  await page.getByRole("button", { name: "Comments", exact: true }).click();
  await expect(page.getByRole("complementary", { name: "Comments" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Pick element" })).toBeHidden();
  expect(page.url()).toBe(url);

  // An editor takes the tools out again, to have the page run without the block.
  const token = await editor(hub, browser, page, "kept", "dee");
  await mark(page);
  await edit(hub, token, "kept", "scrim.json", "{}");
  // The page loads itself again after the edit and after a restart, and either would
  // cut off a goto. So wait for the first, and be off the page for the second.
  await expect.poll(() => marked(page).catch(() => true)).toBe(false);
  await page.waitForLoadState();
  await page.goto("about:blank");
  await hub.restart();
  await page.goto(hub.canvasURL("kept"));
  expect(await inFrame(page, "[typeof RTCPeerConnection, window.name]")).toEqual(["undefined", ""]);
  expect(await inFrame(page, `fetch("/c/other/?secret").then(() => "sent", () => "stopped")`)).toBe("stopped");
  expect(await inFrame(page, 'scrim.use("storage.viewer").then((s) => s.get("note"))')).toBe("secret");
});

test("what a page saves while the hub restarts is kept", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "saves");
  const saved = page.waitForResponse((r) => r.url().endsWith("/data/local"));
  await hub.restart(() => inFrame(page, 'localStorage.setItem("note", "kept")'));
  expect((await saved).status()).toBe(204);
  await page.goto(hub.canvasURL("saves"));
  expect(await inFrame(page, 'localStorage.getItem("note")')).toBe("kept");
});

test("a sign-in that went wrong is explained in the prompt", async ({ hub, hubPage: page }) => {
  await page.goto(`${hub.canvasURL("denied")}?result=denied&tool=notes`);
  await expect(prompt(page)).toContainText("notes did not allow the sign-in. Nothing was connected.");
  expect(new URL(page.url()).search).toBe("");
});

test("a browser without Trusted Types doesn't run the page", async ({ hub, hubPage: page }) => {
  await page.addInitScript(() => Object.defineProperty(window, "trustedTypes", { value: undefined }));
  await page.goto(hub.canvasURL("later"));
  await expect(page.frameLocator("#canvas-frame").getByText("This page needs a newer browser.")).toBeVisible();
  const frame = await (await page.locator("#canvas-frame").elementHandle()).contentFrame();
  expect(await frame.evaluate("[typeof scrim, typeof PAGE_RAN, document.querySelectorAll('h1, script').length]")).toEqual(["undefined", "undefined", 0]);
  await expect(prompt(page)).toBeHidden();
});

test("a tab from before the block is cut off, and loads again with it", async ({ hub, hubPage: page, browser }) => {
  await page.goto(hub.canvasURL("plain"));
  expect(await inFrame(page, "typeof RTCPeerConnection")).toBe("function");
  await waitForLiveStream(page);
  await mark(page);
  const token = await editor(hub, browser, page, "plain", "eve");
  await edit(hub, token, "plain", "scrim.json", files["scrim.json"]);
  await expect.poll(() => marked(page).catch(() => true), { timeout: 15_000 }).toBe(false);
  await button(page, "Not now").click();
  await expect(notes(page)).toHaveText("declined");
  // The edit's own reload may still replace the frame.
  await expect.poll(() => inFrame(page, "typeof RTCPeerConnection").catch(() => "")).toBe("undefined");
});

test("a page that somebody else may have written asks nobody, and tells its owner why", async ({ postingHub: hub, hubPage: page, browser }) => {
  await page.goto(hub.url);
  await grant(page, "doubted", person("fay", "viewer"));
  const gil = await editor(hub, browser, page, "doubted", "gil"); // not a trusted author
  const fay = await hub.signIn(browser, "fay");
  await hub.toolServer();

  // Neither a viewer nor the owner is asked for anything.
  for (const viewer of [fay, page]) {
    await viewer.goto(hub.canvasURL("doubted"));
    await expect(notes(viewer)).toHaveText("not_trusted");
    await expect(notes(viewer)).toHaveCSS("border-top-style", "dashed");
    await expect(prompt(viewer)).toBeHidden();
    expect(await inFrame(viewer, 'call("notes", "search")')).toBe("not_trusted");
    await tools(viewer).click();
    await expect(prompt(viewer)).toContainText("This page can’t read your tools");
    await expect(prompt(viewer).getByRole("button")).toHaveText(["Close"]);
  }
  await expect(prompt(fay)).toContainText("a page by person@browser.example");
  await expect(prompt(fay)).toContainText("hasn’t listed as a trusted author");
  await expect(prompt(fay)).not.toContainText("gil");
  await expect(prompt(page)).toContainText("Others can edit it: gil@browser.example");
  await expect(prompt(page)).not.toContainText("Someone else may have written part of it");

  // What gil wrote stays after gil has gone, until the owner replaces it all.
  await edit(hub, gil, "doubted", "extra.js", "// gil's");
  expect(
    await page.evaluate(() => fetch("/api/canvases/doubted/grants/gil%40browser.example", { method: "DELETE" }).then((r) => r.status)),
  ).toBe(204);
  await page.reload(); // which opens it again
  await expect(prompt(page)).toContainText("Someone else may have written part of it");
  await expect(prompt(page)).not.toContainText("Others can edit it");
  await hub.push("doubted", files);
  await allowTools(page, hub, "doubted");
  await expect(notes(page)).toHaveText("browser-person");
  await hub.toolServer({ name: "fay" });
  await allowTools(fay, hub, "doubted");
  await expect(notes(fay)).toHaveText("fay");
  await hub.toolServer();
  await fay.context().close();
});

test("a page that stops being trusted loses its data", async ({ hub, hubPage: page, browser }) => {
  await page.goto(hub.url);
  await grant(page, "lost", person("hal", "viewer"));
  const hal = await hub.signIn(browser, "hal");
  await allowTools(hal, hub, "lost");
  await expect(notes(hal)).toHaveText("hal");
  await hub.toolServer();
  await grant(page, "lost", person("ida", "editor"));
  expect(await inFrame(hal, 'call("notes", "search")')).toBe("not_trusted");
  await expect(notes(hal)).toHaveText("not_trusted");
  await expect(prompt(hal)).toBeHidden();
  await hal.context().close();
});

// questions has each question that canvas id's page asks the hub about its tools
// wait for its answer, and returns what waits for the next one.
const questions = async (page, id) => {
  const asked = [];
  await page.route(`**/api/canvases/${id}/tools`, (route) => void asked.push(route));
  return async () => {
    await expect.poll(() => asked.length).toBe(1);
    return asked.pop();
  };
};
const UNASKED = {
  servers: [{ name: "notes", host: "notes.example", state: "connected", tools: ["search"] }],
  approved: false, asked_before: false, question: "q", owner: "person@browser.example", owned: true, needs_sign_in: false,
};

test("the Tools button stays hidden until the hub reports tools", async ({ hub, hubPage: page }) => {
  const next = await questions(page, "hiccup");
  await page.goto(hub.canvasURL("hiccup"));
  const status = await next();
  for (const viewport of Object.values(VIEWPORTS)) {
    await page.setViewportSize(viewport);
    // Use the DOM selector: an element with hidden is absent from role queries
    // even when an author display rule still makes it visible.
    await expect(page.locator("#tools-toggle")).toBeHidden();
  }
  await status.fulfill({ json: { ...UNASKED, approved: true } });
  await expect(tools(page)).toBeVisible();
  await page.setViewportSize(VIEWPORTS.desktop);
  await expect(tools(page)).toBeVisible();
});

for (const scenario of ["dismissed", "confirmed", "confirmed on a short screen", "reported unknown", "interrupted", "in flight during a live reload"]) {
  test(`the outer shell handles a tool action that is ${scenario}`, async ({ hub, hubPage: page }) => {
    const run = scenario !== "dismissed", short = scenario.endsWith("short screen");
    const duringReload = scenario === "in flight during a live reload";
    let confirmSent;
    const dispatched = new Promise(resolve => { confirmSent = resolve; });
    if (short) await page.setViewportSize({ width: 380, height: 288 });
    await page.clock.install();
    const endpoint = "https://notes.example/mcp/notes";
    let needsApproval = false;
    await page.route("**/api/canvases/action/tools", (route) => route.fulfill({
      json: { ...UNASKED, approved: !needsApproval, question: needsApproval ? "updated-question" : UNASKED.question,
        servers: [{ ...UNASKED.servers[0], writes: ["search"], confirm: ["search"] }] },
    }));
    const requests = [];
    await page.route("**/api/canvases/action/tools/notes/search", (route) => {
      const body = route.request().postDataJSON();
      requests.push(body);
      if (body.confirmation && scenario === "reported unknown") {
        return route.fulfill({ status: 424, json: { code: "action_outcome_unknown", error: "the action may have run" } });
      }
      if (body.confirmation && scenario === "interrupted") return route.abort("connectionreset");
      if (body.confirmation && duringReload) { confirmSent(); return; }
      return body.confirmation
        ? route.fulfill({ json: { person: "ran once" } })
        : route.fulfill({
            status: 409,
            json: { code: "confirmation_required", token: "action-token", endpoint, arguments: JSON.stringify(body.arguments), expires_ms: 45_000 },
          });
    });
    await page.goto(hub.canvasURL("action"));
    await page.frameLocator("#canvas-frame").getByRole("button", { name: run ? "Ask with details" : "Ask", exact: true }).click();
    const dialog = page.locator("#action-dialog");
    const main = dialog.getByRole("button", { name: "Run once" });
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText(endpoint);
    await expect(dialog).toContainText("Tool: search");
    await expect(dialog.locator("pre")).toContainText('"q": "<img data-fake>"');
    await expect(dialog.locator("pre")).toContainText('"tag": "sample\\u034f"');
    await expect(dialog.locator("pre bdi").filter({hasText: '"مثال"'})).toBeVisible();
    await expect(dialog.locator("pre")).toContainText('"مثال": 500');
    await expect(dialog.locator("[data-fake]")).toHaveCount(0);
    await expect(page.locator("#canvas-frame")).toBeHidden();
    await page.clock.runFor(700);
    if (run) {
      await expect(dialog.locator("pre")).toContainText('"Fixture note 70"');
      await expect(short ? dialog : dialog.getByRole("region")).toBeFocused();
      await expect(main).toBeDisabled();
      await page.keyboard.press("End");
      await expect(main).toBeEnabled();
      await page.keyboard.press("Home");
    } else await expect(dialog.getByRole("button", { name: "Don’t run" })).toBeFocused();
    await expect(main).toBeEnabled();
    await main.evaluate((b) => b.click());
    await expect(dialog).toBeVisible();
    expect(requests).toHaveLength(1);
    expect(requests[0]).not.toHaveProperty("confirmation");

    if (run) await main.click();
    else await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    if (duringReload) {
      await dispatched;
      await page.evaluate(() => dispatchEvent(new Event("scrim-reload-frame")));
    }
    if (scenario === "reported unknown" || scenario === "interrupted" || duringReload) {
      const warning = page.getByRole("alertdialog", { name: "Action outcome unknown" });
      await expect(warning).toContainText("Check the service before trying again.");
      await expect(page.locator("#canvas-frame")).toBeHidden();
      if (scenario === "reported unknown") {
        needsApproval = true;
        const refreshed = page.waitForResponse("**/api/canvases/action/tools");
        await page.evaluate(() => dispatchEvent(new Event("scrim-content-change")));
        await refreshed;
        await expect(page.locator("#tools-toggle")).toHaveAttribute("data-asks", "");
      }
      const reloaded = duringReload && page.waitForEvent("domcontentloaded");
      await warning.getByRole("button", { name: "Dismiss" }).click();
      if (reloaded) { await page.clock.runFor(1200); await reloaded; }
      await expect(warning).toBeHidden();
      if (scenario === "reported unknown") await expect(button(page, "Allow")).toBeVisible();
      else await expect(page.locator("#canvas-frame")).toBeVisible();
    } else await expect(notes(page)).toHaveText(run ? "ran once" : "declined");
    expect(requests).toHaveLength(run ? 2 : 1);
    if (run) expect(requests[1]).toEqual({ ...requests[0], confirmation: "action-token" });
  });
}

// The approval covers these names and hosts, so the words and the fold hide none of it,
// and no list is long enough to push what matters away from Allow.
for (const [name, viewport] of Object.entries({ ...VIEWPORTS, low: { width: 320, height: 256 } })) {
  test(`the prompt tells all of a long question on a ${name} screen`, async ({ hub, hubPage: page }) => {
    const tools = ["read_note", "listNotebooks", "getHTTPServer", "listURLs", "getOAuthToken", "notes/search", "read_the_whole_history_of_a_single_note", "__"];
    const long = "a-rather-long-name.of-a-tool-server.example.com";
    const servers = [
      { name: "notes", host: "tools.example.com", state: "connected", tools },
      ...["workshop", "calendar", "recipes"].map((name) => ({ name, host: long, state: "no_sign_in", tools })),
    ];
    await page.route("**/api/canvases/hiccup/tools", (route) =>
      route.fulfill({ json: { ...UNASKED, servers, owned: false, asked_before: true, owner: "Ana <b>Reyes</b> (ana@example.com)" } }),
    );
    await page.setViewportSize(viewport);
    await page.goto(hub.canvasURL("hiccup"));
    const dialog = prompt(page);
    await expect(dialog).toHaveAccessibleName("Let “hiccup” read from notes, workshop, calendar and recipes?");
    // What a screen reader says by itself is the whole story too.
    for (const said of [
      "a page by Ana <b>Reyes</b> (ana@example.com)", "Something about this page or its tools changed since you allowed it.",
      "As you", "It can’t change anything there.", "tools.example.com", long, "Read note", "could try to send it elsewhere",
      "Allow it only if you trust Ana <b>Reyes</b> (ana@example.com) and everyone who can edit it.",
    ]) await expect(dialog).toHaveAccessibleDescription(new RegExp(said.replace(/[.()]/g, "\\$&")));
    await expect(dialog.locator(".tools-names").first().getByRole("listitem")).toHaveText(
      ["Read note", "List notebooks", "Get HTTP server", "List URLs", "Get OAuth token", "Notes search", "Read the whole history of a single note", "__"],
    );

    await expect(button(page, "Allow")).toBeEnabled();
    await expect(dialog.getByRole("heading")).toBeInViewport(); // it is read from its start
    if (name !== "low") {
      for (const seen of [dialog.getByText("Read-only"), dialog.getByText("Allow it only if you trust"), button(page, "Not now"), button(page, "Allow")]) {
        await expect(seen).toBeInViewport({ ratio: 1 });
      }
      await expect(dialog).toHaveClass(/tools-more/);
    }
    for (const b of ["Not now", "Allow"]) expect(Math.round((await button(page, b).boundingBox()).height)).toBeGreaterThanOrEqual(44);

    const exact = dialog.locator("details");
    await expect(exact.getByText("read_note").first()).toBeHidden();
    await exact.locator("summary").click();
    await expect(exact.getByRole("list").first().getByRole("listitem")).toHaveText(tools);
    await expect(exact.getByRole("paragraph")).toHaveText(["notes at tools.example.com", ...["workshop", "calendar", "recipes"].map((name) => `${name} at ${long}`)]);
    await exact.getByRole("listitem").last().scrollIntoViewIfNeeded();
    await expect(exact.getByRole("listitem").last()).toBeInViewport();
    await expect(dialog).not.toHaveClass(/tools-more/);
    expect(await dialog.evaluate((d) => [d, ...d.querySelectorAll("*")].filter((e) => e.scrollWidth > e.clientWidth && e.clientWidth && getComputedStyle(e).display !== "inline").map((e) => e.className))).toEqual([]);
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
  });
}

test("Tools shows how a page stands now, and asks nothing by itself", async ({ hub, hubPage: page, browser }) => {
  await page.goto(hub.url);
  await editor(hub, browser, page, "mended", "jo"); // not a trusted author
  await page.goto(hub.canvasURL("mended"));
  await expect(notes(page)).toHaveText("not_trusted");
  const next = await questions(page, "mended");

  // Nothing tells an open page about a new editor. What it knew is there at once.
  await grant(page, "mended", person("max", "editor"));
  await tools(page).click();
  const slow = await next();
  await expect(prompt(page)).toContainText("Others can edit it: jo@browser.example");
  await expect(prompt(page)).not.toContainText("max");
  await slow.continue();
  await expect(prompt(page)).toContainText("Others can edit it: jo@browser.example, max@browser.example");
  await button(page, "Close").click();

  // An answer that comes once it is closed opens nothing, though there is now
  // something to ask.
  await tools(page).click();
  const late = await next();
  await button(page, "Close").click();
  await late.fulfill({ json: UNASKED });
  await expect(notes(page)).toHaveText("approve");
  await expect(prompt(page)).toBeHidden();

  // Nor does the one after a failure, which it shows.
  await page.clock.install();
  await tools(page).click();
  await (await next()).fulfill({ status: 503 });
  await expect(prompt(page)).toContainText("Tools can’t be used right now.");
  await button(page, "Close").click();
  await expect(notes(page)).toHaveText("down");
  await page.clock.runFor(31_000);
  await (await next()).fulfill({ json: UNASKED });
  await expect(notes(page)).toHaveText("approve");
  await expect(prompt(page)).toBeHidden();
});

test("Tools that is drawn again stays where its reader is", async ({ hub, hubPage: page }) => {
  const next = await questions(page, "mended");
  await page.setViewportSize(VIEWPORTS.phone);
  await page.goto(hub.canvasURL("mended"));
  const server = { ...UNASKED.servers[0], tools: Array.from({ length: 40 }, (_, i) => `tool_${i}`) };
  const json = { ...UNASKED, approved: true, servers: [server] };
  await (await next()).fulfill({ json });
  await tools(page).click();
  await (await next()).fulfill({ json });
  const last = prompt(page).locator("details").getByText("tool_39");
  await prompt(page).locator("summary").click();
  await last.scrollIntoViewIfNeeded();
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await (await next()).fulfill({ json: { ...json, approved: false } });
  await expect(prompt(page)).toContainText("This page wants to read, as you:");
  await expect(last).toBeInViewport();
  // Opened anew, it starts at its start.
  await button(page, "Close").click();
  await tools(page).click();
  await (await next()).fulfill({ json });
  await expect(prompt(page).getByRole("heading")).toBeInViewport();
  await expect(last).toBeHidden();
});

test("allowing a page that just stopped being trusted says why it can't be", async ({ hub, hubPage: page, browser }) => {
  await page.goto(hub.url);
  await grant(page, "ended", person("kim", "viewer"));
  const kim = await hub.signIn(browser, "kim");
  await kim.goto(hub.canvasURL("ended"));
  await button(kim, "Connect notes").click();
  await expect(prompt(kim)).toContainText("read from notes?");
  await hub.toolServer();
  await grant(page, "ended", person("lee", "editor"));

  await button(kim, "Allow").click();
  await expect(prompt(kim)).toContainText("This page can’t read your tools, so it shows none of your data.");
  await expect(prompt(kim).getByRole("alert")).toBeHidden();
  await expect(prompt(kim).getByRole("button")).toHaveText(["Close"]);
  await expect(notes(kim)).toHaveText("not_trusted");
  await kim.context().close();
});

test("a refusal that comes after its prompt was closed shows nowhere", async ({ hub, hubPage: page }) => {
  const next = await questions(page, "refused");
  await page.goto(hub.canvasURL("refused"));
  await (await next()).fulfill({ json: UNASKED });
  let approval;
  await page.route("**/api/canvases/refused/tools/approval", (route) => { approval = route; }, { times: 1 });
  await button(page, "Allow").click();
  await expect.poll(() => !!approval).toBe(true);
  await page.keyboard.press("Escape");
  await expect(prompt(page)).toBeHidden();
  await expect(page.locator("#canvas-frame")).toHaveJSProperty("inert", false);
  await tools(page).click();
  await (await next()).fulfill({ json: UNASKED });
  await expect(prompt(page)).toContainText("This page wants to read, as you:");

  // Only the refresh after the refusal gets this new tool. Its appearance
  // proves the shell handled the late response before we look for an alert.
  await approval.fulfill({ status: 403 });
  const servers = [{ ...UNASKED.servers[0], tools: ["search", "list"] }];
  await (await next()).fulfill({ json: { ...UNASKED, servers } });
  await expect(prompt(page).getByText("List", { exact: true })).toBeVisible();
  await expect(prompt(page)).toContainText("This page wants to read, as you:");
  await expect(prompt(page).getByRole("alert")).toBeHidden();
});

test("a prompt that a failing hub took away comes back, unless it was answered", async ({ hub, hubPage: page }) => {
  await page.clock.install();
  const next = await questions(page, "hiccup");
  const fails = async () => (await next()).fulfill({ status: 502 });
  const recovers = async () => {
    await expect(notes(page)).toHaveText("down");
    await page.clock.runFor(61_000);
    await (await next()).fulfill({ json: UNASKED });
  };
  const looksAgain = () => page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  const asks = async () => {
    await expect(prompt(page)).toBeVisible(); // closed, it keeps its text
    await expect(prompt(page)).toContainText("read from notes?");
  };

  // Down from the start, and then with the prompt open.
  await page.goto(`${hub.canvasURL("hiccup")}?result=denied&tool=notes`);
  await fails();
  await recovers();
  await asks();
  await expect(prompt(page).getByRole("alert")).toHaveText("notes did not allow the sign-in. Nothing was connected.");
  await looksAgain();
  await fails();
  await expect(prompt(page)).toBeHidden();
  await recovers();
  await asks();

  // Not now is an answer.
  await page.keyboard.press("Escape");
  await expect(notes(page)).toHaveText("declined");
  await looksAgain();
  await fails();
  await recovers();
  await expect(notes(page)).toHaveText("declined");
  await expect(prompt(page)).toBeHidden();

  // What the person opened stays, and once they close it, that is that.
  await tools(page).click();
  await fails();
  await expect(prompt(page)).toContainText("Tools can’t be used right now.");
  await recovers();
  await expect(prompt(page)).toContainText("This page wants to read, as you:");
  await looksAgain();
  await fails();
  await expect(prompt(page)).toContainText("Tools can’t be used right now.");
  await button(page, "Close").click();
  await recovers();
  await expect(notes(page)).toHaveText("declined");
  await expect(prompt(page)).toBeHidden();
});

test("a page can offer a file, and only the viewer saves it", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "files");
  await expect(notes(page)).toHaveText("browser-person");
  const dialog = page.locator("#save-dialog");
  const save = dialog.getByRole("button", { name: "Save", exact: true });
  // offer puts code behind a button of the page, clicks that, and keeps what came of it.
  const offer = async (code) => {
    await inFrame(page, `ready.then((tools) => {
      window.got = [];
      const note = (p) => p.then((v) => got.push(v), (e) => got.push(e.code));
      let b = document.getElementById("go");
      if (!b) { b = document.createElement("button"); b.id = "go"; b.textContent = "Go"; document.body.append(b); }
      b.onclick = () => { ${code} };
    })`);
    await page.frameLocator("#canvas-frame").locator("#go").click();
  };
  const got = () => inFrame(page, "got");
  const downloads = [];
  page.on("download", (d) => downloads.push(d));

  // Nothing without a click, and the page's own way stays shut.
  // An evaluate counts as a click for five seconds, so the page does this later.
  await inFrame(page, 'ready.then((t) => { setTimeout(() => t.save("a.txt", "a").catch((e) => { window.early = e.code; }), 5500); })');
  await page.waitForTimeout(6000);
  expect(await inFrame(page, "window.early")).toBe("needs_click");
  await offer(`const a = document.createElement("a"); a.href = URL.createObjectURL(new Blob(["x"])); a.download = "x.txt"; a.click()`);

  // Save starts disabled, for less time than can pass between two looks of an
  // assertion. So the page notes it, as the prompt opens.
  await page.evaluate(() => {
    const el = document.getElementById("save-dialog");
    new MutationObserver((_, observer) => {
      if (!el.open) return;
      observer.disconnect();
      window.saveStartedDisabled = el.querySelector(".btn-main").disabled;
    }).observe(el, { attributeFilter: ["open"] });
  });

  // Data that takes longer than a click counts for.
  await offer(`note(tools.save("beds.stl", new Promise((done) => setTimeout(() => done(new Uint8Array(2500000).fill(7)), 6000))))`);
  await expect(dialog).toContainText("beds.stl");
  await expect(dialog).toContainText("2.5 MB");
  await expect(dialog).toContainText("“files”, your page, offers it.");
  await expect(page.locator("#canvas-frame")).toBeHidden();
  expect(await page.evaluate(() => window.saveStartedDisabled)).toBe(true);
  await expect(save).toBeEnabled();
  await save.evaluate((b) => b.click());
  await expect(dialog).toBeVisible();
  expect(downloads).toHaveLength(0);
  const started = page.waitForEvent("download");
  await save.click();
  const file = await started;
  expect(file.suggestedFilename()).toBe("beds.stl");
  const bytes = await readFile(await file.path());
  expect(bytes.equals(Buffer.alloc(2500000, 7))).toBe(true);
  await expect(dialog).toBeHidden();
  await expect(page.locator("#canvas-frame")).toBeVisible();
  await expect.poll(got).toEqual([true]);

  // A no is one for everything that waits, and for asking again right away.
  await offer(`note(tools.save("one.txt", "1")); note(tools.save("two.txt", new Promise(() => {}))); note(tools.save("bad.txt", { a: 1 }))`);
  await expect(dialog).toContainText("1 byte");
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();
  await expect.poll(async () => (await got()).sort()).toEqual([false, false, "invalid_request"].sort());
  await offer(`note(tools.save("one.txt", "1"))`);
  await expect.poll(got).toEqual(["needs_click"]);
  await page.waitForTimeout(6000);

  await offer(`note(tools.save("big.bin", new Blob(Array(11).fill(new Uint8Array(10 * 1024 * 1024)))))`);
  await expect.poll(got).toEqual(["file_too_large"]);
  expect(downloads).toHaveLength(1);

  // A file that is ready meanwhile comes next, before the browser says that the last
  // prompt closed.
  await offer(`const first = tools.save("first.txt", "1"); note(first); note(tools.save("next.txt", "22"))`);
  await expect(dialog).toContainText("first.txt");
  await save.click();
  await expect(dialog).toContainText("next.txt");
  await expect(page.locator("#canvas-frame")).toBeHidden();
  await save.click();
  await expect(dialog).toBeHidden();
  await expect.poll(got).toEqual([true, true]);
  await expect.poll(() => downloads.length).toBe(3);

  // One that comes while another dialog is open waits for that.
  await offer(`note(tools.save("last.txt", new Promise((done) => setTimeout(() => done("1"), 1500))))`);
  await tools(page).click();
  await expect(prompt(page)).toBeVisible();
  await page.waitForTimeout(2000);
  await expect(dialog).toBeHidden();
  await button(page, "Close").click();
  await expect(dialog).toBeVisible();
  await expect(save).toBeEnabled();
  await expect(page.locator("#canvas-frame")).toBeHidden();
  await dialog.getByRole("button", { name: "Don’t save" }).click();
  await expect(dialog).toBeHidden();
  await expect.poll(got).toEqual([false]);
});

test("a file's name is cleaned before it is shown and saved", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "names");
  await expect(notes(page)).toHaveText("browser-person");
  const dialog = page.locator("#save-dialog");
  const names = {
    "../../etc/pass:wd": "-..-etc-pass-wd",
    "photo\u202Egnp.exe": "photognp.exe",
    "a\nb\u200B.txt. ": "a b.txt",
    "...": "file",
    [`${"x".repeat(300)}.pdf.exe`]: `${"x".repeat(100)}.exe`,
  };
  await inFrame(page, `ready.then((tools) => {
    const names = ${JSON.stringify(Object.keys(names))};
    const b = document.createElement("button"); b.id = "go"; b.textContent = "Go"; document.body.append(b);
    b.onclick = () => tools.save(names.shift(), "x");
  })`);
  for (const name of Object.values(names)) {
    await page.frameLocator("#canvas-frame").locator("#go").click();
    await expect(dialog.getByRole("listitem").locator("bdi")).toHaveText(name);
    const started = page.waitForEvent("download");
    await dialog.getByRole("button", { name: "Save", exact: true }).click();
    // The browser has the last word: some builds of WebKit put _ for a space.
    expect((await started).suggestedFilename().replaceAll("_", " ")).toBe(name);
    await expect(dialog).toBeHidden();
  }
});

test("an iPad saves with its share sheet, which keeps the file's name", async ({ hub, hubPage: page }) => {
  // What such a browser says of itself, with a sheet that ends as the test wants.
  await page.addInitScript(() => {
    const set = (key, value) => Object.defineProperty(navigator, key, { configurable: true, value });
    set("platform", "MacIntel");
    set("maxTouchPoints", 5);
    set("canShare", (data) => data.files.length === 1);
    window.sheets = [];
    set("share", ({ files: [file] }) => new Promise((done, fail) => {
      file.text().then((text) => window.sheets.push({ name: file.name, text, done, fail: (name) => fail(new DOMException("", name)) }));
    }));
  });
  await allowTools(page, hub, "sheet");
  await expect(notes(page)).toHaveText("browser-person");
  const dialog = page.locator("#save-dialog");
  const save = dialog.getByRole("button", { name: "Save", exact: true });
  const downloads = [];
  page.on("download", (d) => downloads.push(d));
  await inFrame(page, `ready.then((tools) => {
    window.got = [];
    const b = document.createElement("button"); b.id = "go"; b.textContent = "Go"; document.body.append(b);
    b.onclick = () => tools.save("bed clip.stl", "solid").then((v) => got.push(v));
  })`);
  const offer = () => page.frameLocator("#canvas-frame").locator("#go").click();
  const sheets = () => page.evaluate(() => window.sheets.map(({ name, text }) => [name, text]));
  const got = () => inFrame(page, "got");
  const file = ["bed clip.stl", "solid"];

  // Closing the sheet is no answer: the prompt is still there, to try again.
  await offer();
  await expect(dialog).toContainText("Save to Files");
  await save.click();
  await expect.poll(sheets).toEqual([file]);
  await expect(save).toBeDisabled();
  await page.evaluate(() => window.sheets[0].fail("AbortError"));
  await expect(save).toBeEnabled();
  await save.click();
  await expect.poll(sheets).toEqual([file, file]);
  await page.evaluate(() => window.sheets[1].done());
  await expect(dialog).toBeHidden();
  await expect.poll(got).toEqual([true]);
  expect(downloads).toHaveLength(0);

  // A sheet that doesn't open leaves the plain download.
  await offer();
  await save.click();
  await expect.poll(sheets).toHaveLength(3);
  const started = page.waitForEvent("download");
  await page.evaluate(() => window.sheets[2].fail("NotAllowedError"));
  await started;
  await expect(dialog).toBeHidden();
  await expect.poll(got).toEqual([true, true]);
});

test("a file that comes right after Escape doesn't bring back the one before it", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "late");
  await expect(notes(page)).toHaveText("browser-person");
  await page.evaluate(() => {
    window.offers = [];
    window.addEventListener("message", (e) => { if (e.data && e.data.op === "offer") window.offers.push(e.data); });
  });
  await inFrame(page, `ready.then((tools) => {
    window.got = [];
    const b = document.createElement("button"); b.id = "go"; b.textContent = "Go"; document.body.append(b);
    b.onclick = () => {
      tools.save("first.txt", "1").then((v) => got.push(v));
      tools.save("late.txt", new Promise(() => {})).then((v) => got.push(v));
    };
  })`);
  await page.frameLocator("#canvas-frame").locator("#go").click();
  await expect(page.locator("#save-dialog")).toContainText("first.txt");
  // Closed as Escape does it, and the next file is there before the browser says so.
  expect(await page.evaluate(() => {
    const dialog = document.getElementById("save-dialog"), late = window.offers.find((d) => d.name === "late.txt");
    dialog.close();
    const message = new MessageEvent("message", { data: { ...late, op: "save", file: new Blob(["2"]) } });
    // Firefox takes no window of another origin as the constructor's source.
    Object.defineProperty(message, "source", { value: document.getElementById("canvas-frame").contentWindow });
    window.dispatchEvent(message);
    return dialog.open;
  })).toBe(false);
  await expect.poll(() => inFrame(page, "got")).toEqual([false, false]);
  await expect(page.locator("#save-dialog")).toBeHidden();
});

test("a browser that can't tell a click refuses the file, instead of leaving the page waiting", async ({ hub, hubPage: page }) => {
  await allowTools(page, hub, "older");
  await expect(notes(page)).toHaveText("browser-person");
  await page.evaluate(() => Object.defineProperty(navigator, "userActivation", { value: undefined }));
  await inFrame(page, `ready.then((tools) => {
    const b = document.createElement("button"); b.id = "go"; b.textContent = "Go"; document.body.append(b);
    b.onclick = () => tools.save("a.txt", "1").then((v) => { window.got = v; }, (e) => { window.got = e.code; });
  })`);
  await page.frameLocator("#canvas-frame").locator("#go").click();
  await expect.poll(() => inFrame(page, "window.got")).toBe("needs_click");
  await expect(page.locator("#save-dialog")).toBeHidden();
});
