// What a person lets pages do with a server's tools: a setting for those that
// only read, one for those that can change things, and one for any single tool.
import { expect, test, canvasFrame } from "../lib/fixtures.js";
import { allowTools, prompt } from "../lib/page-tools.js";

const PAGE = `<!doctype html><title>Desk</title><h1>Desk</h1><script>
  const ready = scrim.use("tools");
  const call = (tool) => ready.then((tools) => tools.call("works", tool, { note: "Water the beds" })).then((v) => v.tool, (e) => e.code);
</script>`;
const files = { "index.html": PAGE, "scrim.json": '{"tools":{"works":["search","write"]}}' };

test.use({
  canvases: { asked: files, free: files },
  hubTools: { notes: ["search", "list"], works: "all" },
});

const connections = (page) => page.locator("#tool-connections");
const works = (page) => page.locator('[data-tool="works"]');
const setting = (page, name) => works(page).getByRole("combobox", { name, exact: true });
const READS = "Read-only tools on works", WRITES = "Write/delete tools on works";
const AT_ONCE = 6; // as many calls as a page has under way; the rest wait
const call = async (page, tool) => (await canvasFrame(page)).evaluate((tool) => window.eval("call")(tool), tool);

// manage opens the settings of a browser of this person's own, connected.
async function manage(hub, browser, person) {
  const page = await hub.signIn(browser, person);
  await page.goto(`${hub.url}/tokens`);
  await works(page).getByRole("button", { name: "Connect works", exact: true }).click();
  await expect(connections(page).getByRole("status")).toHaveText("Connected to works.");
  await works(page).getByRole("button", { name: "Manage" }).click();
  return page;
}
const choose = async (page, name, option) => {
  await setting(page, name).focus();
  await setting(page, name).selectOption(option);
  await expect(connections(page).getByRole("status")).toHaveText(`${name.includes(" on ") ? name : `${name} on works`}: ${option}.`);
};

test("a group has one setting, and a single tool can have its own", async ({ hub, browser }) => {
  const page = await manage(hub, browser, "chooser");
  try {
    const card = works(page);
    await expect(setting(page, READS)).toHaveValue("allow");
    await expect(setting(page, WRITES)).toHaveValue("ask");
    for (const tool of ["search", "list", "write"]) await expect(setting(page, tool)).toHaveValue("");
    await expect(card.locator(".caution")).toHaveCount(0);
    await expect(setting(page, "write").getByRole("option")).toHaveText(["Same as group", "Blocked", "Always ask", "Always allow"]);

    await choose(page, WRITES, "Always allow");
    await expect(card.locator(".caution")).toHaveText("Pages you've allowed can change and delete things here with this tool without asking you.");
    await expect(setting(page, WRITES)).toBeFocused();
    await choose(page, "write", "Always ask");
    await expect(card.locator(".caution")).toHaveCount(0);
    await expect(card).toContainText("1 tool, 1 with its own setting");

    // A tool keeps its own setting when its group gets another.
    await choose(page, "list", "Always ask");
    await choose(page, READS, "Blocked");
    await page.reload();
    await card.getByRole("button", { name: "Manage" }).click();
    await expect(setting(page, READS)).toHaveValue("block");
    await expect(setting(page, "list")).toHaveValue("ask");
    await expect(setting(page, "search")).toHaveValue("");
    await expect(card).toContainText("4 tools, 2 blocked"); // search, and the one named after the login

    await page.route("**/api/tool-connections/works/tools", (route) => route.fulfill({ status: 500, json: { error: "the disk is full" } }));
    await setting(page, READS).selectOption("Always allow");
    await expect(connections(page).getByRole("status")).toHaveText("Couldn't change that setting: the disk is full.");
    await expect(setting(page, READS)).toHaveValue("block");
    await page.unroute("**/api/tool-connections/works/tools");

    // Another pick while one is being saved doesn't count, and isn't announced.
    let save;
    const saving = new Promise((resolve) => { save = resolve; });
    await page.route("**/api/tool-connections/works/tools", async (route) => { await saving; await route.continue(); });
    await setting(page, READS).selectOption("Always ask");
    await setting(page, READS).evaluate((select) => { // selectOption would wait for the save
      select.value = "allow";
      select.dispatchEvent(new Event("change"));
    });
    save();
    await expect(connections(page).getByRole("status")).toHaveText(`${READS}: Always ask.`);
    await expect(setting(page, READS)).toHaveValue("ask");
  } finally {
    await page.context().close();
    await hub.toolServer();
  }
});

test("a page asks before a change, and not before it reads", async ({ hub, browser }) => {
  const page = await manage(hub, browser, "person");
  await page.goto(hub.canvasURL("asked"));
  await expect(prompt(page).getByRole("heading")).toHaveText("Let “asked” use tools on works?");
  await expect(prompt(page)).toContainText("Asks before any change");
  await expect(prompt(page).locator(".tools-cards .tools-names li")).toHaveText(["Search only reads", "Write asks you first"]);
  await allowTools(page, hub, "asked");
  expect(await call(page, "search")).toBe("search");

  // Stopped while it waits for other calls, a change was never sent.
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  let reading = 0;
  await page.route("**/api/canvases/asked/tools/works/search", async (route) => { reading++; await held; await route.continue(); });
  const reads = Array.from({ length: AT_ONCE }, () => call(page, "search"));
  await expect.poll(() => reading).toBe(AT_ONCE);
  const stopped = call(page, "write");
  await call(page, "nothing"); // the page's calls arrive in order
  await page.evaluate(() => dispatchEvent(new Event("scrim-content-change")));
  release();
  expect(await stopped).toBe("ended");
  await Promise.all(reads);
  await expect(page.getByRole("alertdialog", { name: "Action outcome unknown" })).toBeHidden();

  const written = call(page, "write");
  const dialog = page.locator("#action-dialog");
  await expect(dialog).toContainText("Tool: write");
  await dialog.getByRole("button", { name: "Run once" }).click();
  expect(await written).toBe("write");
  await page.context().close();
});

test("always allowed, a change runs without a question, and the page says so", async ({ hub, browser }) => {
  const settings = await manage(hub, browser, "trusting");
  try {
    await choose(settings, WRITES, "Always allow");
    const page = await settings.context().newPage();
    // Only this person's own settings count, on a page of somebody else too.
    const shared = await browser.newContext({ storageState: hub.storageState });
    const owner = await shared.newPage();
    await owner.goto(hub.url);
    expect(await owner.evaluate(() => fetch("/api/canvases/free/grants", {
      method: "POST", body: JSON.stringify({ kind: "user", target: "trusting@browser.example", role: "viewer" }),
    }).then((r) => r.status))).toBe(201);
    await shared.close();

    await page.goto(hub.canvasURL("free"));
    await expect(prompt(page)).toContainText("Can make changes without asking");
    await expect(prompt(page)).toContainText("Your settings let it change things with 1 of these tools right away.");
    await expect(prompt(page).locator(".tools-cards .tools-names li")).toHaveText(["Search only reads", "Write can make changes"]);
    await allowTools(page, hub, "free");
    expect(await call(page, "write")).toBe("write");
    await expect(page.locator("#action-dialog")).toBeHidden();

    // It ran unasked, so nobody knows about it when no answer comes.
    await page.route("**/api/canvases/free/tools/works/write", (route) => route.abort("connectionreset"), { times: 1 });
    expect(await call(page, "write")).toBe("action_outcome_unknown");
    const warning = page.getByRole("alertdialog", { name: "Action outcome unknown" });
    await expect(warning).toContainText("Check the service before trying again.");
    await warning.getByRole("button", { name: "Dismiss" }).click();
    await page.route("**/api/canvases/free/tools/works/search", (route) => route.abort("connectionreset"), { times: 1 });
    expect(await call(page, "search")).toBe("unavailable");
    await expect(warning).toBeHidden();

    // Turned away by the hub, as when the sign-in ended, it never ran.
    await page.route("**/api/canvases/free/tools/works/write", (route) => route.fulfill({ status: 401, body: "unauthorized: login required" }), { times: 1 });
    expect(await call(page, "write")).toBe("login_required");
    await expect(warning).toBeHidden();

    // A stricter setting counts at once, and doesn't ask about the page again.
    await choose(settings, WRITES, "Always ask");
    await page.reload();
    await expect(page.locator("#tools-toggle")).toBeVisible();
    await expect(prompt(page)).toBeHidden();
    const written = call(page, "write");
    await page.locator("#action-dialog").getByRole("button", { name: "Run once" }).click();
    expect(await written).toBe("write");

    // This tab hasn't heard of a new setting, so a call it thinks will ask may run.
    await choose(settings, WRITES, "Always allow");
    await page.route("**/api/canvases/free/tools/works/write", (route) => route.abort("connectionreset"), { times: 1 });
    await page.waitForTimeout(6100); // or it is too soon after the last question
    await page.frameLocator("#canvas-frame").locator("h1").click();
    expect(await call(page, "write")).toBe("action_outcome_unknown");
    await warning.getByRole("button", { name: "Dismiss" }).click();

    await choose(settings, "write", "Blocked");
    await page.reload();
    expect(await call(page, "write")).toBe("not_listed");
    expect(await call(page, "search")).toBe("search");
    await expect(prompt(page)).toBeHidden();
  } finally {
    await settings.context().close();
    await hub.toolServer();
  }
});

test("a tool that came since shows in a tab that had looked before", async ({ hub, browser }) => {
  const page = await manage(hub, browser, "watcher");
  try {
    await expect(works(page)).toContainText("4 tools");
    await page.route("**/api/tool-connections", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      body.servers.find(({ name }) => name === "works").tools.push({ name: "wipe", read_only: false, mode: "ask" });
      await route.fulfill({ response, json: body });
    });
    await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
    await expect(works(page)).toContainText("5 tools");
    await expect(setting(page, "wipe")).toBeVisible();
  } finally {
    await page.context().close();
    await hub.toolServer();
  }
});
