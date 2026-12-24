import {
  expect,
  mark,
  marked,
  openComments,
  postComment,
  test,
  trackErrors,
  VIEWPORTS,
  waitForLiveStream,
} from "../lib/fixtures.js";

const LONG_LINE = `const long = "${"0123456789 ".repeat(40)}end";`;
const NOTES = `# Notes

A [link](https://example.com/${"path-without-a-break-".repeat(12)}) and https://example.com/${"x".repeat(200)}

${`| ${"a wide column | ".repeat(12)}\n|${"---|".repeat(12)}\n| ${"cell | ".repeat(12)}`}

\`\`\`js
${LONG_LINE}
\`\`\`
`;
const CODE = `${LONG_LINE}\n${Array.from({ length: 199 }, (_, i) => `const v${i + 2} = ${i + 2};`).join("\n")}\n`;
const LOG = `start\n\x1b[31mfailed\x1b[0m\n${"unbroken".repeat(80)}\n`;

test.use({ canvases: { plain: { "index.html": "<!doctype html><title>Plain</title><h1>Plain</h1>" } } });

// The same test against the local daemon and against a hub.
function inBothModes(name, body) {
  test(`${name} (local)`, ({ page, daemon, browserName }) => body(page, daemon, browserName));
  test(`${name} (hub)`, ({ hubPage, postingHub, browserName }) => body(hubPage, postingHub, browserName));
}

const canvas = (page) => page.frameLocator("#canvas-frame");
const frameOf = async (page) => (await page.locator("#canvas-frame").elementHandle()).contentFrame();

const color = (locator) => locator.evaluate((el) => getComputedStyle(el).color);
const scrollsSideways = (el) => el.scrollWidth > el.clientWidth;
const root = (frame) => frame.locator("html");

// A line's number is drawn left of its anchor, which has no width of its own.
async function clickLineNumber(page, number) {
  const line = await canvas(page).locator(`#L${number}`).boundingBox();
  await page.mouse.click(line.x - 25, line.y + line.height / 2);
}

const FILES = {
  "notes.md": {
    content: NOTES,
    check: async (frame) => {
      await expect(frame.getByRole("heading", { name: "Notes" })).toBeVisible();
      await expect(frame.getByRole("cell").first()).toBeVisible();
      await expect(frame.getByRole("button", { name: "Copy" })).toBeVisible();
      const keyword = frame.locator("pre .k").first();
      expect(await color(keyword), "code is highlighted").not.toBe(await color(frame.locator("pre")));
      expect(await root(frame).evaluate(scrollsSideways), "the page scrolls sideways").toBe(false);
      expect(await frame.locator("pre").evaluate(scrollsSideways), "the code block scrolls").toBe(true);
    },
  },
  "main.js": {
    content: CODE,
    check: async (frame, viewport) => {
      const keyword = frame.locator("pre .k").first();
      await expect(keyword).toBeVisible();
      expect(await color(keyword), "code is highlighted").not.toBe(await color(frame.locator("pre")));
      // This page is the code block: it scrolls, and the header stays put.
      expect(await root(frame).evaluate(scrollsSideways), "a long line is not wrapped").toBe(true);
      await root(frame).evaluate((el) => el.scrollTo(el.scrollWidth, 0));
      expect(await root(frame).evaluate((el) => el.scrollLeft)).toBeGreaterThan(0);
      for (const part of [frame.getByText("main.js"), frame.getByRole("link", { name: "Raw" })]) {
        const box = await part.boundingBox();
        expect(box.x, "the header is on screen").toBeGreaterThanOrEqual(0);
        expect(box.x + box.width, "the header is on screen").toBeLessThanOrEqual(viewport.width);
      }
      await frame.getByLabel("Wrap").check();
      expect(await root(frame).evaluate(scrollsSideways), "wrapped, the page scrolls sideways").toBe(false);
    },
  },
  "build.log": {
    content: LOG,
    check: async (frame) => {
      const failed = frame.getByText("failed", { exact: true });
      await expect(failed).toBeVisible();
      expect(await color(failed), "terminal colors are kept").not.toBe(await color(frame.locator("pre")));
      expect(await root(frame).evaluate(scrollsSideways), "the page scrolls sideways").toBe(false);
    },
  },
};

for (const [name, { content, check }] of Object.entries(FILES)) {
  inBothModes(`a posted ${name} displays without errors on a desktop and a phone`, async (page, server) => {
    const id = `display-${name.split(".")[1]}`;
    await server.post(id, name, content);
    for (const [device, viewport] of Object.entries(VIEWPORTS)) {
      await test.step(device, async () => {
        const tab = await page.context().newPage();
        const errors = trackErrors(tab);
        await tab.setViewportSize(viewport);
        await tab.goto(server.canvasURL(id));
        await check(canvas(tab), viewport);
        expect(await tab.locator("html").evaluate(scrollsSideways), "the shell scrolls sideways").toBe(false);
        expect(errors).toEqual([]);
      });
    }
  });
}

inBothModes("line links open at their line and follow clicks", async (page, server) => {
  await server.post("lines", "main.js", CODE);
  const frame = canvas(page);
  const target = () => frame.locator(":target").evaluate((el) => el.id);

  await page.goto(`${server.canvasURL("lines")}#L150`);
  await expect(frame.locator("#L150")).toBeInViewport();
  expect(await target()).toBe("L150");
  await mark(page);

  await clickLineNumber(page, 155);
  await expect(page).toHaveURL(/#L155$/);
  expect(await target()).toBe("L155");
  expect(await marked(page), "the shell did not reload").toBe(true);

  await page.reload();
  await expect(frame.locator("#L155")).toBeInViewport();
  expect(await target()).toBe("L155");
});

inBothModes("the copy button copies its code block", async (page, server, browserName) => {
  await server.post("copy", "notes.md", "```js\nconst first = 1;\n\nrun(first);\n```\n\n```\nsecond <b>\n```\n");
  await page.goto(server.canvasURL("copy"));
  const copies = async (index, text) => {
    const button = canvas(page).locator(".scrim-copy button").nth(index);
    await button.click();
    await expect(button).toHaveText("Copied");
    // Paste it elsewhere to see what a person would get.
    const other = await page.context().newPage();
    await other.setContent("<textarea></textarea>");
    await other.locator("textarea").focus();
    await other.keyboard.press("ControlOrMeta+V");
    await expect(other.locator("textarea")).toHaveValue(text);
    await other.close();
  };
  // Headless Chromium refuses the clipboard API, as some browsers do in a
  // sandboxed frame, and the button copies another way. A person's Chrome
  // allows the API on a click.
  await copies(0, "const first = 1;\n\nrun(first);");
  if (browserName === "chromium") await page.context().grantPermissions(["clipboard-write"]);
  await copies(1, "second <b>");
});

inBothModes("posting a file again reloads its page and not the shell", async (page, server) => {
  await server.post("again", "build.log", "first\n");
  await page.goto(server.canvasURL("again"));
  await expect(canvas(page).locator("pre")).toHaveText("first\n");
  await waitForLiveStream(page);
  await mark(page);

  await server.post("again", "build.log", "second\n");
  await expect(canvas(page).locator("pre")).toHaveText("second\n");
  expect(await marked(page), "the shell did not reload").toBe(true);
});

inBothModes("an HTML canvas loads none of the file view's CSS or script", async (page, server) => {
  await server.post("assets-code", "main.js", CODE);
  await server.post("assets-notes", "notes.md", NOTES);
  // One string from each file-view asset.
  const parts = ["scrim-wrap-", "counter-increment:l", ".scrim-copy{", 'className = "scrim-copy"', ".k{color:", "L\\d+"];
  const partsIn = (text) => parts.filter((part) => text.includes(part));

  // Everything the browser got for a canvas, apart from the endless event stream.
  const load = async (id, ready) => {
    const bodies = [];
    const collect = (resp) => {
      if (!resp.url().includes("/__events") && resp.ok()) bodies.push(resp.text());
    };
    page.on("response", collect);
    await page.goto(server.canvasURL(id));
    await expect(canvas(page).locator(ready)).toBeVisible();
    page.off("response", collect);
    return (await Promise.all(bodies)).join("\n");
  };
  const views = (await load("assets-code", "pre")) + (await load("assets-notes", "pre"));
  expect(partsIn(views), "the file views have them all").toEqual(parts);
  expect(partsIn(await load("plain", "h1"))).toEqual([]);
});

inBothModes("HTML in a posted code or log file is text", async (page, server) => {
  const html = '</pre></script></style><script>window.ran = "script"</script><img src=x onerror="window.ran = 1">\n';
  const ran = async () => (await frameOf(page)).evaluate(() => window.ran);
  const open = async (id, name, content) => {
    await server.post(id, name, content);
    await page.goto(server.canvasURL(id), { waitUntil: "load" });
    await canvas(page).locator("pre").waitFor();
  };
  for (const [id, name] of Object.entries({ "html-code": "evil.js", "html-log": "evil.log" })) {
    await open(id, name, html);
    expect(await ran(), name).toBeUndefined();
    await expect(canvas(page).locator("pre"), name).toHaveText(html);
    await expect(canvas(page).locator("img"), name).toHaveCount(0);
  }
  await open("html-fence", "fence.md", `\`\`\`html\n${html}\`\`\`\n`);
  expect(await ran(), "a code block").toBeUndefined();

  // Markdown outside a code block may hold HTML, which runs as it would in any
  // canvas: in the sandbox. It also shows that this HTML does run where it can.
  await open("html-markdown", "evil.md", `<pre></pre>\n\n<script>\nwindow.ran = "script";\ntry { parent.document.title = "taken"; } catch (e) { window.blocked = e.name; }\n</script>\n`);
  expect(await ran()).toBe("script");
  expect(await (await frameOf(page)).evaluate(() => [self.origin, window.blocked])).toEqual(["null", "SecurityError"]);
});

// Only a hub has comments.
for (const [device, viewport] of Object.entries(VIEWPORTS)) {
  test(`a posted file and its discussion work side by side on a ${device}`, async ({ hubPage: page, postingHub: hub }) => {
    const id = `discussed-${device}`;
    const overlay = device === "phone"; // The panel covers the file there.
    await hub.post(id, "main.js", CODE);
    const errors = trackErrors(page);
    await page.setViewportSize(viewport);
    const panel = await openComments(page, hub, id);
    await waitForLiveStream(page);
    await mark(page);
    const file = page.locator("#canvas-frame");
    if (overlay) {
      await expect(file).toBeHidden();
    } else {
      const [left, right] = [await file.boundingBox(), await panel.boundingBox()];
      expect(left.x + left.width, "the panel is beside the file").toBeLessThanOrEqual(right.x);
      await clickLineNumber(page, 3);
      await expect(page).toHaveURL(/#L3$/);
    }
    await postComment(panel, "Rename v2");
    const thread = panel.getByRole("article");
    await expect(thread.getByText(/^Current version /)).toBeVisible();

    await hub.post(id, "main.js", CODE.replace("v2", "renamed"));
    await expect(canvas(page).locator("pre")).toContainText("const renamed = 2;");
    await expect(thread.getByText(/^Stale · earlier version /)).toBeVisible();
    await expect(thread.locator("p")).toHaveText(["Rename v2"]);
    await postComment(panel, "Looks right now");
    await expect(thread.nth(1).getByText(/^Current version /)).toBeVisible();
    expect(await page.locator("html").evaluate(scrollsSideways), "the shell scrolls sideways").toBe(false);

    await panel.getByRole("button", { name: "Close" }).click();
    await expect(file).toBeVisible();
    await clickLineNumber(page, 5);
    await expect(page).toHaveURL(/#L5$/);
    expect(await marked(page), "the shell did not reload").toBe(true);
    // The panel cancels a refresh when it starts a newer one.
    const cancelled = `request failed: ${hub.url}/api/canvases/${id}/comments (`;
    expect(errors.filter((error) => !error.startsWith(cancelled))).toEqual([]);
  });
}
