import { readFileSync } from "node:fs";
import path from "node:path";

import { canvasHeading, expect, mark, marked, test, trackErrors, VIEWPORTS, waitForLiveStream } from "../lib/fixtures.js";
import { FlakyProxy } from "../lib/servers.js";

const PLAN = "# Plan\n\nFirst part.\n\n* one\n* two\n\nLast part.\n";
const FRONT = "---\ntitle: Plan\r\n---\r\n\r\n# Plan  \r\n\r\nFirst part.\r\n\r\n| a | b |\r\n|---|:-:|\r\n| 1 | 2 |\r\n\r\nLast part.\r\n";
// A canvas's own scripts, trying to get a save out of the page around it.
const HOSTILE = `# Plan

<script>
const bytes = new TextEncoder().encode("owned").buffer;
const payloads = [{ scrim: "editor" }, { scrim: "edit", base: "https://example.com/" }, { op: "save", id: 1, version: "A", bytes }];
setInterval(() => {
  for (const to of [parent, ...Array.from({ length: parent.length }, (_, i) => parent[i])]) {
    for (const payload of payloads) {
      const { port1, port2 } = new MessageChannel();
      port1.onmessage = () => { document.title = "got an answer"; };
      to.postMessage(payload, "*", [port2]);
    }
  }
}, 20);
addEventListener("message", (e) => { if (e.ports.length && e.source !== window) document.title = "got a port"; });
</script>

First part.
`;

test.describe.configure({ mode: "parallel" });
test.use({
  canvases: {
    typing: { "plan.md": PLAN },
    keeps: { "plan.md": FRONT },
    merge: { "plan.md": PLAN },
    mine: { "plan.md": PLAN },
    theirs: { "plan.md": PLAN },
    offline: { "plan.md": PLAN },
    leaving: { "plan.md": PLAN },
    midsave: { "plan.md": PLAN },
    finishing: { "plan.md": PLAN },
    signedout: { "plan.md": PLAN },
    phone: { "plan.md": PLAN },
    look: { "plan.md": PLAN },
    hostile: { "plan.md": HOSTILE },
    readonly: { "plan.md": PLAN },
    html: { "index.html": "<h1>Plan</h1>" },
  },
  hubRoles: { readonly: "commenter" },
});

const onDisk = (hub, id) => readFileSync(path.join(hub.dataDir, "canvases", id, "plan.md"), "utf8");
const editor = (page) => page.frameLocator("#edit-frame");
const text = (page) => editor(page).getByRole("textbox", { name: "Document" });
const status = (page) => page.locator("#edit-status");
const edit = (page) => page.getByRole("button", { name: "Edit", exact: true });
const done = (page) => page.getByRole("button", { name: "Done", exact: true });

async function openEditor(page, url) {
  await page.goto(url);
  await expect(canvasHeading(page)).toHaveText("Plan");
  await waitForLiveStream(page);
  await edit(page).click();
  await expect(text(page)).toContainText("First part.");
}

// append types at the end of the paragraph that holds this text.
async function append(page, paragraph, typed) {
  await text(page).getByText(paragraph).click();
  await page.keyboard.press("End");
  await page.keyboard.type(typed);
}

// write changes the file as an agent would.
async function write(hub, id, change) {
  const url = `${hub.url}/api/canvases/${id}/files/plan.md`;
  const read = await fetch(url, { headers: hub.auth() });
  const body = change(await read.text());
  const resp = await fetch(url, { method: "PUT", headers: { ...hub.auth(), "If-Match": read.headers.get("ETag") }, body });
  expect(resp.status).toBe(204);
}

test("typing is saved by itself, and Done shows the page as it is now", async ({ hubPage: page, hub }) => {
  const errors = trackErrors(page);
  await openEditor(page, hub.canvasURL("typing"));
  await mark(page);
  await expect(page.locator("#canvas-frame")).toBeHidden();
  await append(page, "First part.", " And more.");
  await expect(status(page)).toHaveText("Saved");
  expect(onDisk(hub, "typing")).toBe(PLAN.replace("First part.", "First part. And more."));

  // Leaving at once loses nothing.
  await append(page, "Last part.", " The end.");
  await done(page).click();
  await expect(page.frameLocator("#canvas-frame").getByText("Last part. The end.")).toBeVisible();
  await expect(page.locator("#edit-frame")).toHaveCount(0);
  await expect(edit(page)).toBeFocused();
  expect(onDisk(hub, "typing")).toContain("First part. And more.\n\n* one\n* two\n\nLast part. The end.\n");
  expect(await marked(page), "the page never reloaded").toBe(true);

  // Both edits are one step in the history.
  await page.locator("#menu-btn").click();
  await page.getByRole("button", { name: "Version history" }).click();
  await expect(page.locator("#version-list a")).toHaveText([/^Version 1 — Before edits in the browser/]);
  expect(errors).toEqual([]);
});

test("only what was edited changes in the file", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("keeps"));
  await expect(editor(page).getByText("Front matter")).toBeVisible();
  await append(page, "Last part.", "!");
  await expect(status(page)).toHaveText("Saved");
  expect(onDisk(hub, "keeps")).toBe(FRONT.replace("Last part.", "Last part.!"));

  await editor(page).getByText("Front matter").click();
  await editor(page).getByRole("textbox", { name: "Front matter" }).fill("title: Better plan");
  await done(page).click();
  await expect(edit(page)).toBeEnabled();
  expect(onDisk(hub, "keeps")).toBe(FRONT.replace("Last part.", "Last part.!").replace("title: Plan", "title: Better plan"));
});

test("a change by an agent appears while typing goes on", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("merge"));
  await append(page, "First part.", " Mine");
  await write(hub, "merge", (now) => now.replace("Last part.", "Last part, by an agent.").replace("# Plan", "# Plan\n\nA line above."));
  await expect(text(page)).toContainText("Last part, by an agent.");
  // The cursor is still where the typing was.
  await page.keyboard.type(" goes on.");
  await expect(status(page)).toHaveText("Saved");
  await expect.poll(() => onDisk(hub, "merge")).toBe("# Plan\n\nA line above.\n\nFirst part. Mine goes on.\n\n* one\n* two\n\nLast part, by an agent.\n");

  // Undo takes back the person's typing, not the agent's change.
  await page.keyboard.press("ControlOrMeta+z");
  await expect(text(page)).not.toContainText("goes on.");
  await expect(text(page)).toContainText("Last part, by an agent.");
});

for (const [id, button, kept] of [
  ["mine", "Keep mine", "First part. Mine."],
  ["theirs", "Use theirs", "First part. Theirs."],
]) {
  test(`the same line changed twice asks which to keep: ${button}`, async ({ hubPage: page, hub }) => {
    await openEditor(page, hub.canvasURL(id));
    // Hold the page's own saves back until the agent has written.
    await page.route("**/files/plan.md", (route) => (route.request().method() === "PUT" ? route.abort() : route.continue()));
    await append(page, "First part.", " Mine.");
    await write(hub, id, (now) => now.replace("First part.", "First part. Theirs."));
    const notice = editor(page).getByRole("alert");
    await expect(notice).toContainText("Someone else changed the same lines.");
    await expect(notice.locator("pre")).toHaveText(["First part. Mine.", "First part. Theirs."]);
    await expect(status(page)).toHaveText("Not saved");
    await page.unroute("**/files/plan.md");

    // Done doesn't throw the choice away.
    await done(page).click();
    await expect(done(page)).toBeEnabled();
    await expect(notice).toBeVisible();

    await notice.getByRole("button", { name: button }).click();
    await expect(notice).toBeHidden();
    await expect(status(page)).toHaveText("Saved");
    expect(onDisk(hub, id)).toBe(PLAN.replace("First part.", kept));
    await expect(text(page)).toContainText(kept);
  });
}

test("typing while the hub is away is saved when it is back", async ({ hubPage: page, hub }) => {
  const proxy = new FlakyProxy(hub.url);
  await proxy.start();
  try {
    await openEditor(page, `${proxy.url}/c/offline/`);
    await mark(page);
    proxy.fail();
    await append(page, "First part.", " Offline.");
    await expect(status(page)).toHaveText("Not saved. Trying again…");
    await page.keyboard.type(" Still.");
    proxy.recover();
    await expect(status(page)).toHaveText("Saved", { timeout: 20_000 });
    expect(onDisk(hub, "offline")).toBe(PLAN.replace("First part.", "First part. Offline. Still."));
    expect(await marked(page), "the page never reloaded").toBe(true);
  } finally {
    await proxy.stop();
  }
});

test("closing the page right after typing still saves", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("leaving"));
  await append(page, "First part.", " Quick.");
  await page.waitForTimeout(300); // less than the pause before a save
  page.on("dialog", (dialog) => dialog.accept()); // "Leave site?"
  await page.goto(hub.url);
  await expect.poll(() => onDisk(hub, "leaving")).toContain("First part. Quick.");
});

test("closing the page just after a save still saves what came during it", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("midsave"));
  let saves = 0;
  await page.route("**/files/plan.md", async (route) => {
    // Never answered: after its own save the editor is still reading when the page closes.
    if (route.request().method() === "GET") return;
    if (!saves++) await new Promise((resolve) => setTimeout(resolve, 600));
    await route.continue();
  });
  const saving = page.waitForRequest((req) => req.method() === "PUT");
  const saved = page.waitForResponse((resp) => resp.request().method() === "PUT");
  await append(page, "First part.", " One.");
  await saving;
  await page.keyboard.type(" Two.");
  await saved;
  await page.waitForTimeout(300);
  expect(onDisk(hub, "midsave")).not.toContain("Two.");
  page.on("dialog", (dialog) => dialog.accept());
  await page.goto(hub.url);
  await expect.poll(() => onDisk(hub, "midsave")).toContain("First part. One. Two.");
});

test("nothing can be typed after Done, while the page is brought up to date", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("finishing"));
  await append(page, "First part.", " Kept.");
  let reload;
  const held = new Promise((resolve) => (reload = resolve));
  await page.route("**/__raw/**", async (route) => {
    await held;
    await route.continue();
  });
  const box = await text(page).getByText("First part.").boundingBox();
  await done(page).click();
  await expect.poll(() => onDisk(hub, "finishing")).toContain("Kept.");
  await page.mouse.click(box.x + 5, box.y + 5);
  await page.keyboard.type("lost");
  await expect(text(page)).not.toContainText("lost");
  reload();
  await expect(page.locator("#edit-frame")).toHaveCount(0);
  expect(onDisk(hub, "finishing")).toBe(PLAN.replace("First part.", "First part. Kept."));
});

test("someone signed out is told, and nothing they wrote goes away", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("signedout"));
  await page.context().clearCookies();
  await append(page, "First part.", " Later.");
  await expect(editor(page).getByRole("alert")).toContainText("You're signed out");
  await expect(status(page)).toHaveText("Not saved");
  await expect(text(page)).toContainText("First part. Later.");
  await page.context().addCookies(hub.storageState.cookies);
  await page.keyboard.type(" Now.");
  await expect(status(page)).toHaveText("Saved");
  expect(onDisk(hub, "signedout")).toContain("First part. Later. Now.");
});

test("Edit is only there for someone who can edit a markdown file", async ({ hubPage: page, hub }) => {
  for (const id of ["readonly", "html"]) {
    await page.goto(hub.canvasURL(id));
    await expect(canvasHeading(page)).toHaveText("Plan");
    await expect(edit(page)).toHaveCount(0);
  }
});

test("a script in the document can't write, and doesn't run in the editor", async ({ hubPage: page, hub }) => {
  const saves = [];
  page.on("request", (req) => req.method() === "PUT" && saves.push(req.url()));
  const errors = trackErrors(page);
  await openEditor(page, hub.canvasURL("hostile"));
  await expect(text(page)).toContainText("setInterval("); // shown as text
  await page.waitForTimeout(500);
  expect(saves).toEqual([]);
  const reader = await (await page.locator("#canvas-frame").elementHandle()).contentFrame();
  expect(await reader.title()).not.toMatch(/^got/);

  await append(page, "First part.", " Mine.");
  await expect(status(page)).toHaveText("Saved");
  expect(onDisk(hub, "hostile")).toBe(HOSTILE.replace("First part.", "First part. Mine."));

  // The editor's frame can reach neither the hub nor the page around it.
  const frame = await (await page.locator("#edit-frame").elementHandle()).contentFrame();
  expect(await frame.evaluate(async () => {
    const tries = [() => parent.document.title, () => document.cookie, () => localStorage.length, () => fetch("/api/whoami")];
    return Promise.all(tries.map(async (attempt) => {
      try {
        await attempt();
        return "allowed";
      } catch {
        return "refused";
      }
    }));
  })).toEqual(["refused", "refused", "refused", "refused"]);
  expect(errors.filter((error) => !/Content Security Policy|Failed to fetch|api\/whoami/.test(error))).toEqual([]);
});

test("editing fits a phone, with comments out of the way", async ({ hubPage: page, hub }) => {
  await page.setViewportSize(VIEWPORTS.phone);
  await openEditor(page, hub.canvasURL("phone"));
  await append(page, "First part.", " On a phone.");
  await expect(status(page)).toHaveText("Saved");
  for (const box of [page.locator("html"), editor(page).locator("html")]) {
    expect(await box.evaluate((el) => el.scrollWidth <= el.clientWidth), "nothing is wider than the screen").toBe(true);
  }
  await expect(done(page)).toBeInViewport({ ratio: 1 });
  await expect(page.locator("#comments-toggle")).toBeHidden();
  await done(page).click();
  await expect(page.locator("#comments-toggle")).toBeVisible();
});

test("the text stays where it was between reading and editing", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("look"));
  const place = (frame) => frame.getByText("First part.").evaluate((el) => {
    const style = getComputedStyle(el);
    return { x: el.getBoundingClientRect().x, size: style.fontSize, color: style.color, page: getComputedStyle(document.body).backgroundColor };
  });
  for (const theme of ["light", "dark"]) {
    await page.emulateMedia({ colorScheme: theme });
    const reading = await place(page.frameLocator("#canvas-frame"));
    await edit(page).click();
    await expect(text(page)).toContainText("First part.");
    expect(await place(editor(page))).toEqual(reading);
    await done(page).click();
    await expect(edit(page)).toBeEnabled();
  }
});
