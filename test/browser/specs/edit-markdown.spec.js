import { readFileSync } from "node:fs";
import path from "node:path";

import { canvasHeading, expect, mark, marked, test, trackErrors, VIEWPORTS, waitForLiveStream } from "../lib/fixtures.js";
import { FlakyProxy } from "../lib/servers.js";

const PLAN = "# Plan\n\nFirst part.\n\n* one\n* two\n\nLast part.\n";
const FRONT = "---\ntitle: Plan\r\n---\r\n\r\n# Plan  \r\n\r\nFirst part.\r\n\r\n| a | b |\r\n|---|:-:|\r\n| 1 | 2 |\r\n\r\nLast part.\r\n";
// Forms the editor would write another way, each in a paragraph that gets edited.
const FORMS = ["See [[Some Page]] now", "> [!WARNING]\n> Careful", "Math $a_1 * b_2$ here", "Set $\\{a\\}$ and $x \\\\ y$ end", "A&nbsp;b &copy; c", "At https://example.com/a_b?x=1&y=2 today", "H~2~O"];
const SPELLING = `# Plan\n\nFirst part.\n\n${FORMS.join("\n\n")}\n\n| Step | Who |\n|---|:-:|\n| Order the parts | Sam |\n`;
// Longer than a page of any book, and written in ways the editor wouldn't.
const LONG = PLAN + Array.from({ length: 2500 }, (_, i) => `\nPart ${i}\n---\n\nSee [[Page ${i}]] and *order* the parts for number ${i}.\n\n+ one\n+ two\n`).join("");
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
    latedraft: { "plan.md": PLAN },
    spelling: { "plan.md": SPELLING },
    midword: { "plan.md": PLAN },
    above: { "plan.md": PLAN },
    aboveitem: { "plan.md": PLAN },
    moved: { "plan.md": PLAN },
    front: { "plan.md": "---\ntitle: Plan\ntags: a\n---\n\n# Plan\n\nFirst part.\n" },
    onlyfront: { "plan.md": "---\ntitle: Plan\n---" },
    gone: { "plan.md": PLAN },
    noanswer: { "plan.md": PLAN },
    expired: { "plan.md": PLAN },
    finishing: { "plan.md": PLAN },
    signedout: { "plan.md": PLAN },
    phone: { "plan.md": PLAN },
    look: { "plan.md": PLAN },
    long: { "plan.md": LONG },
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

async function openEditor(page, url, options) {
  await page.goto(url);
  await expect(canvasHeading(page)).toHaveText("Plan");
  await waitForLiveStream(page);
  await edit(page).click();
  await expect(text(page)).toContainText("First part.", options);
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

test("a long file is edited like a short one", async ({ hubPage: page, hub }) => {
  test.slow();
  // Opening it and showing a change each take a CI machine about 10 seconds.
  const patiently = { timeout: 40_000 };
  await openEditor(page, hub.canvasURL("long"), patiently);
  await append(page, "First part.", " Yes.");
  await page.keyboard.press("Control+End");
  await page.keyboard.type("The end.");
  const want = LONG.replace("First part.", "First part. Yes.") + "\nThe end.\n";
  await expect.poll(() => onDisk(hub, "long") === want, { timeout: 15000 }).toBe(true);
  await write(hub, "long", (now) => now.replace("number 7.", "number seven."));
  await expect(text(page)).toContainText("number seven.", patiently);
  await done(page).click();
  await expect(edit(page)).toBeVisible();
  expect(onDisk(hub, "long") === want.replace("number 7.", "number seven.")).toBe(true);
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

test("editing a paragraph or a table cell leaves the rest of it as it was", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("spelling"));
  for (const last of ["now", "Careful", "here", "end", " c", "today", "O"]) {
    const paragraph = text(page).locator("p").filter({ hasText: new RegExp(`${last}$`) }).last();
    await paragraph.evaluate((el) => {
      getSelection().selectAllChildren(el);
      getSelection().collapseToEnd();
    });
    await page.keyboard.type("!");
  }
  // One click puts the cursor in a cell; it doesn't select what is there.
  await text(page).getByText("Order the parts").click();
  await page.keyboard.press("End");
  await page.keyboard.type("!");
  await done(page).click();
  await expect(edit(page)).toBeEnabled();
  let want = SPELLING.replace("Order the parts", "Order the parts!");
  for (const form of FORMS) want = want.replace(form, `${form}!`);
  expect(onDisk(hub, "spelling")).toBe(want);
});

test("a change by an agent leaves alone what is being typed", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("midword"));
  let n = 0;
  const change = async () => {
    await write(hub, "midword", (now) => now.replace(/^# .*/, `# Plan ${++n}`));
    await expect(text(page)).toContainText(`Plan ${n}`);
  };
  // Markdown has no way to write a space at the end, or a new empty paragraph.
  await append(page, "First part.", " One ");
  await change();
  await page.keyboard.type("two");
  await append(page, "Last part.", "");
  await page.keyboard.press("Enter");
  await change();
  await page.keyboard.type("New");
  await page.keyboard.press("Shift+Enter");
  await change();
  await page.keyboard.type("line");
  await done(page).click();
  await expect(edit(page)).toBeEnabled();
  expect(onDisk(hub, "midword")).toMatch(/^# Plan 3\n\nFirst part\. One two\n\n\* one\n\* two\n\nLast part\.\n\nNew(\\|  )\nline\n$/);
});

// Each types a space, waits, and goes on after an agent's change right there.
for (const [name, id, at, change, want] of [
  ["a paragraph added above", "above", "Last part.", (now) => now.replace("Last part.", "Agent text.\n\nLast part."), "# Plan\n\nFirst part.\n\n* one\n* two\n\nAgent text.\n\nLast part. I was typing\n"],
  ["a list item added above", "aboveitem", "two", (now) => now.replace("* two", "* Agent text.\n* two"), "# Plan\n\nFirst part.\n\n* one\n* Agent text.\n* two I was typing\n\nLast part.\n"],
  ["the paragraph moved", "moved", "Last part.", (now) => now.replace(/\n\n(Last part.*)\n$/, "\n").replace("First part.", "Last part. I was\n\nAgent text."), "# Plan\n\nLast part. I was typing\n\nAgent text.\n\n* one\n* two\n"],
]) {
  test(`typing goes on in its own line: ${name}`, async ({ hubPage: page, hub }) => {
    await openEditor(page, hub.canvasURL(id));
    await append(page, at, " I was ");
    await expect(status(page)).toHaveText("Saved");
    await expect.poll(() => onDisk(hub, id)).toContain("I was");
    await write(hub, id, change);
    await expect(text(page)).toContainText("Agent text.");
    await page.keyboard.type("typing");
    await done(page).click();
    await expect(edit(page)).toBeEnabled();
    expect(onDisk(hub, id)).toBe(want);
  });
}

test("front matter can be typed while an agent changes it", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("front"));
  await editor(page).getByText("Front matter").click();
  const settings = editor(page).getByRole("textbox", { name: "Front matter" });
  await settings.evaluate((el) => {
    el.focus();
    el.setSelectionRange("title: Plan".length, "title: Plan".length);
  });
  await page.keyboard.type(" B");
  await write(hub, "front", (now) => now.replace("tags: a", "tags: a, b"));
  await expect(settings).toHaveValue(/tags: a, b/);
  await page.keyboard.type("2");
  await expect(settings).toHaveValue("title: Plan B2\ntags: a, b");
  await expect(status(page)).toHaveText("Saved");
  // Emptied, it is still the front matter.
  await settings.fill("");
  await expect(status(page)).toHaveText("Saved");
  await write(hub, "front", (now) => now.replace("First part.", "First part, by an agent."));
  await expect(text(page)).toContainText("by an agent.");
  await settings.pressSequentially("title: C");
  await done(page).click();
  await expect(edit(page)).toBeEnabled();
  expect(onDisk(hub, "front")).toBe("---\ntitle: C\n---\n\n# Plan\n\nFirst part, by an agent.\n");
});

test("Done closes the editor when the file is gone and nothing was typed", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("gone"));
  await page.route("**/files/plan.md", (route) => route.fulfill({ status: 404 }));
  await write(hub, "gone", (now) => `${now}\nMore.\n`);
  await expect(editor(page).getByRole("alert")).toContainText("isn't on the canvas any more");
  await done(page).click();
  await expect(page.locator("#edit-frame")).toHaveCount(0);
});

test("text goes on a line of its own after front matter", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("onlyfront"));
  await waitForLiveStream(page);
  await edit(page).click();
  await text(page).click();
  await page.keyboard.type("# "); // an empty heading
  await expect.poll(() => onDisk(hub, "onlyfront")).toMatch(/^---\ntitle: Plan\n---\n\n#\n?$/);
  await page.keyboard.type("Hello");
  await expect.poll(() => onDisk(hub, "onlyfront")).toContain("# Hello");
  await page.keyboard.type(" there");
  await write(hub, "onlyfront", (now) => now.replace("Plan", "Plan B"));
  await expect(editor(page).getByRole("textbox", { name: "Front matter", includeHidden: true })).toHaveValue("title: Plan B");
  await page.keyboard.type("!");
  await done(page).click();
  await expect(edit(page)).toBeEnabled();
  expect(onDisk(hub, "onlyfront")).toBe("---\ntitle: Plan B\n---\n\n# Hello there!\n");
});

test("the page is up to date when the editor didn't open", async ({ hubPage: page, hub }) => {
  await page.goto(hub.canvasURL("noanswer"));
  await waitForLiveStream(page);
  let answer;
  const held = new Promise((resolve) => (answer = resolve));
  await page.route("**/files/plan.md", async (route) => {
    await held;
    await route.fulfill({ status: 404 });
  });
  const asked = page.waitForRequest("**/files/plan.md");
  await edit(page).click();
  await asked;
  await write(hub, "noanswer", (now) => now.replace("First part.", "First part, by an agent."));
  await expect.poll(() => page.evaluate(() => window.scrimEditing.stale)).toBe(true);
  answer();
  await expect(page.locator("#edit-frame")).toHaveCount(0);
  await expect(page.frameLocator("#canvas-frame").getByText("First part, by an agent.")).toBeVisible();
  await expect(status(page)).toContainText("isn't on the canvas any more");
});

test("Done keeps a clash when the sign-in has run out", async ({ hubPage: page, hub }) => {
  await openEditor(page, hub.canvasURL("expired"));
  await page.route("**/files/plan.md", (route) => (route.request().method() === "PUT" ? route.abort() : route.continue()));
  await append(page, "First part.", " Mine.");
  await write(hub, "expired", (now) => now.replace("First part.", "First part. Theirs."));
  await expect(editor(page).getByRole("alert")).toContainText("Someone else changed the same lines.");
  await page.route("**/files/plan.md", (route) => route.fulfill({ status: 401 }));
  await write(hub, "expired", (now) => `${now}\nMore.\n`);
  await expect(editor(page).getByRole("alert")).not.toContainText("Someone else changed the same lines.");
  await done(page).click();
  await expect(done(page)).toBeEnabled();
  await expect(text(page)).toContainText("First part. Mine.");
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
    // And typing goes on where it was.
    await page.keyboard.type(" More");
    await expect(status(page)).toHaveText("Saved");
    await expect.poll(() => onDisk(hub, id)).toContain("More");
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

// watchDrafts keeps what the editor last gave the page to send when it is
// closed. How soon that comes depends on how fast the machine is.
async function watchDrafts(page) {
  await page.addInitScript(() => {
    if (window !== top) return;
    const { set } = Object.getOwnPropertyDescriptor(MessagePort.prototype, "onmessage");
    Object.defineProperty(MessagePort.prototype, "onmessage", {
      set(listener) {
        set.call(this, (event) => {
          listener(event);
          const { op, draft } = event.data;
          if (op === "draft") window.lastDraft = draft ? new TextDecoder().decode(draft.bytes) : "";
        });
      },
    });
  });
  return () => page.evaluate(() => window.lastDraft);
}

test("closing the page right after typing still saves", async ({ hubPage: page, hub }) => {
  const lastDraft = await watchDrafts(page);
  await openEditor(page, hub.canvasURL("leaving"));
  // The editor's own save gets no answer, so only closing the page can save.
  let closing = false;
  await page.route("**/files/plan.md", (route) => (closing || route.request().method() !== "PUT" ? route.continue() : undefined));
  await append(page, "First part.", " Quick.");
  await expect.poll(lastDraft).toContain("First part. Quick.");
  expect(onDisk(hub, "leaving")).toBe(PLAN);
  page.on("dialog", (dialog) => dialog.accept()); // "Leave site?"
  closing = true;
  await page.goto(hub.url);
  await expect.poll(() => onDisk(hub, "leaving")).toContain("First part. Quick.");
});

test("closing the page just after a save still saves what came during it", async ({ hubPage: page, hub }) => {
  // The page is closed before the editor hears that its save was made, so only
  // the page itself can know which version the rest goes over.
  await page.addInitScript(() => {
    const post = MessagePort.prototype.postMessage;
    let replies = 0;
    MessagePort.prototype.postMessage = function (message, ...rest) {
      // The read that opens the editor is answered.
      if (message?.op === "reply" && ++replies > 1) window.saveAnswered = true;
      else post.call(this, message, ...rest);
    };
  });
  const lastDraft = await watchDrafts(page);
  await openEditor(page, hub.canvasURL("midsave"));
  const typed = Promise.withResolvers();
  await page.route("**/files/plan.md", async (route) => {
    await typed.promise;
    await route.continue();
  });
  const saving = page.waitForRequest((req) => req.method() === "PUT");
  await append(page, "First part.", " One.");
  await saving;
  await page.keyboard.type(" Two.");
  await expect.poll(lastDraft).toContain("First part. One. Two.");
  typed.resolve();
  await page.waitForFunction(() => window.saveAnswered);
  expect(onDisk(hub, "midsave")).not.toContain("Two.");
  page.on("dialog", (dialog) => dialog.accept());
  await page.goto(hub.url);
  await expect.poll(() => onDisk(hub, "midsave")).toContain("First part. One. Two.");
});

test("closing the page saves words the editor sent before it heard of a save", async ({ hubPage: page, hub }) => {
  // What is typed during the save reaches the page only after the hub has
  // answered, still naming the version from before. The editor never hears.
  await page.addInitScript(() => {
    const post = MessagePort.prototype.postMessage;
    let replies = 0;
    MessagePort.prototype.postMessage = function (message, ...rest) {
      // The read that opens the editor is answered.
      if (message?.op === "reply" && ++replies > 1) window.saveAnswered = true;
      else post.call(this, message, ...rest);
    };
    if (window !== top) return;
    const { set } = Object.getOwnPropertyDescriptor(MessagePort.prototype, "onmessage");
    const late = [];
    Object.defineProperty(MessagePort.prototype, "onmessage", {
      set(listener) {
        set.call(this, (event) => (event.data.op === "draft" ? late.push(event) : listener(event)));
        window.deliverDrafts = () => {
          const drafts = late.splice(0);
          drafts.forEach(listener);
          const last = drafts.at(-1)?.data.draft;
          return last ? new TextDecoder().decode(last.bytes) : "";
        };
      },
    });
  });
  await openEditor(page, hub.canvasURL("latedraft"));
  let saves = 0;
  await page.route("**/files/plan.md", async (route) => {
    if (!saves++) await new Promise((resolve) => setTimeout(resolve, 600));
    await route.continue();
  });
  const saving = page.waitForRequest((req) => req.method() === "PUT");
  await append(page, "First part.", " One.");
  await saving;
  await page.keyboard.type(" Two.");
  await page.waitForFunction(() => window.saveAnswered);
  await expect.poll(() => page.evaluate(() => window.deliverDrafts())).toContain("First part. One. Two.");
  expect(onDisk(hub, "latedraft")).not.toContain("Two.");
  page.on("dialog", (dialog) => dialog.accept());
  await page.goto(hub.url);
  await expect.poll(() => onDisk(hub, "latedraft")).toContain("First part. One. Two.");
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
