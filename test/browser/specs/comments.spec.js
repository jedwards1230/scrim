import { devices } from "@playwright/test";
import { canvasFrame, canvasHeading, expect, openComments, postComment, test, waitForLiveStream } from "../lib/fixtures.js";
import { FlakyProxy } from "../lib/servers.js";

const files = { "index.html": "<!doctype html><title>Review</title><h1>Original</h1>" };

test.use({
  canvases: {
    thread: files, roles: files, inbox: files, draft: files, conflict: files, phone: files,
    live: files, reconnect: files, stalled: files,
    touch: files,
    tablet: { "index.html": files["index.html"] + '<a href="details.html">Details</a>', "details.html": "<h1>Details page</h1>" },
    anchors: {
      "index.html": files["index.html"] + '<a href="details%3Fv.html?tab=metrics#demo">Details</a>',
      "details?v.html": '<!doctype html><h1>Details</h1><main><a href="index.html">Export report</a></main>',
    },
    unnamed: {
      "index.html": '<!doctype html><body style="margin:0;height:100vh"><h1>Drawing</h1><svg width="200" height="60"><foreignObject width="200" height="60"><p>Inside the drawing</p></foreignObject></svg><a href="reports">Reports</a></body>',
      "reports/index.html": "<!doctype html><h1>Reports</h1>",
    },
    nonhtml: { "index.md": "# Rendered markdown" },
  },
  hubRoles: { roles: "commenter", inbox: "editor", draft: "editor" },
});

// Sign in a distinct device for each test. Its API calls carry no browser
// cookies, even though the device and the human belong to the same account.
// The device is made in a tab of its own. Now and then WebKit never shows the
// page that follows one with a Cross-Origin-Opener-Policy, as the token's has:
// https://bugs.webkit.org/show_bug.cgi?id=325840
async function device(page, hub, name) {
  const own = await page.context().newPage();
  const token = await hub.mintToken(own, name);
  await own.close();
  return async (path, { method = "GET", body, headers } = {}) => {
    const response = await fetch(hub.url + path, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...headers },
      body,
      redirect: "error",
    });
    expect(response.ok, `${method} ${path}: HTTP ${response.status}`).toBe(true);
    return response;
  };
}

function publishReview(agent, path, data) {
  return agent(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

test("thread replies survive resolution, reopening and removal of the original", async ({ hubPage: page, hub }) => {
  const panel = await openComments(page, hub, "thread");
  const thread = panel.getByRole("article");
  const literal = '<img alt="draft"> <b>Keep this literal</b>';
  await postComment(panel, literal);
  await expect(thread.locator("p")).toHaveText(literal);
  await expect(thread.locator("p img, p b")).toHaveCount(0);
  await thread.getByRole("button", { name: "Reply" }).click();
  await panel.getByRole("textbox").fill("This belongs to the thread");
  await panel.getByRole("textbox").press("Control+Enter");
  await expect(thread.locator("p")).toHaveText([literal, "This belongs to the thread"]);

  await thread.getByRole("button", { name: "Resolve" }).click();
  await expect(thread.getByRole("heading")).toHaveText("Resolved");
  await expect(thread.getByRole("button", { name: "Reply" })).toHaveCount(0);
  await expect(panel.getByText("This thread is resolved.")).toBeVisible();
  await openComments(page, hub, "thread");
  await thread.getByRole("button", { name: "Reopen" }).click();
  await expect(thread.getByRole("heading")).toHaveText("Open");
  await expect(thread.getByRole("button", { name: "Reply" })).toBeEnabled();
  page.once("dialog", (dialog) => dialog.accept());
  await thread.getByRole("button", { name: "Delete" }).first().click();
  await expect(thread.locator("p")).toHaveText(["[Comment deleted]", "This belongs to the thread"]);
  await expect(thread.getByRole("button", { name: "Delete" })).toHaveCount(1);
});

test("a grantee can moderate a device's thread only as Editor, never as Commenter or Viewer", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "role-reviewer");
  const path = "/api/canvases/roles/comments";
  const { version } = await (await agent(path)).json();
  await agent(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ body: "From the device", version }),
  });
  const panel = await openComments(page, hub, "roles");
  const thread = panel.getByRole("article");
  const moderation = thread.getByRole("button", { name: /^(Resolve|Delete|Send to agent)$/ });
  await expect(page.getByTitle("Your access")).toHaveText("Commenter");
  await expect(thread.getByText("From the device")).toBeVisible();
  await expect(moderation).toHaveCount(0);
  await thread.getByRole("button", { name: "Reply" }).click();
  await postComment(panel, "Human reply");
  await expect(thread.getByRole("button", { name: "Delete" })).toHaveCount(1);

  await hub.grantPerson("roles", "editor");
  await openComments(page, hub, "roles");
  await expect(page.getByTitle("Your access")).toHaveText("Editor");
  await expect(page.locator("#bar-share")).toHaveCount(0);
  await expect(thread.getByRole("button", { name: "Delete" })).toHaveCount(2);
  await expect(thread.getByRole("button", { name: "Resolve" })).toBeEnabled();
  await expect(thread.getByLabel("Send thread to agent")).toBeVisible();

  // Returning to the tab also rechecks permissions in the open drawer.
  await hub.grantPerson("roles", "viewer");
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(panel.getByText("Read only", { exact: true })).toBeVisible();
  await expect(thread.getByRole("button")).toHaveCount(0);
  await expect(panel.getByRole("textbox")).toHaveCount(0);
  await openComments(page, hub, "roles");
  await expect(page.getByTitle("Your access")).toHaveText("Viewer");
  await expect(thread.locator("p")).toHaveText(["From the device", "Human reply"]);
  await expect(thread.getByRole("button")).toHaveCount(0);
});

test("an Editor sends to one agent and sees its acknowledgement and reply", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "proofreader");
  const other = await device(page, hub, "another-device");
  await device(page, hub, "another-device");
  const panel = await openComments(page, hub, "inbox");
  await waitForLiveStream(page);
  await postComment(panel, "Check the title");
  const send = panel.getByRole("button", { name: "Send to agent" });
  await expect(send).toBeDisabled();
  const picker = panel.getByLabel("Send thread to agent");
  const duplicates = await picker.locator("option").filter({ hasText: /^another-device · [0-9a-f]{8}$/ }).allTextContents();
  expect(new Set(duplicates).size).toBe(2);
  await picker.selectOption({ label: "proofreader" });
  await send.click();
  await expect(panel.getByText(/Sent to .*proofreader.*Unread/)).toBeVisible();
  const inbox = async (client) => (await (await client("/api/comment-inbox")).json()).items;
  expect(await inbox(other)).toEqual([]);
  const items = await inbox(agent);
  expect(items).toMatchObject([{ canvas_id: "inbox", acknowledged: false, preview: "Check the title" }]);
  const { thread_id, delivery_id, version } = items[0];
  const path = "/api/canvases/inbox/comments";
  await publishReview(agent, `${path}/${thread_id}/ack`, { delivery_id });
  await publishReview(agent, path, { thread_id, version, body: "Title checked" });
  await expect(panel.getByText(/Sent to .*proofreader.*Acknowledged/)).toBeVisible();
  const thread = panel.getByRole("article");
  await expect(thread.locator("p")).toHaveText(["Check the title", "Title checked"]);
  await expect(thread.locator(".comment-by strong")).toHaveText([/^Human · /, /^Agent · Device: proofreader for /]);
  await thread.getByRole("button", { name: "Reply" }).click();
  await postComment(panel, "One more question");
  await expect(panel.getByText(/Sent to .*proofreader.*Unread/)).toBeVisible();
  const [redelivered] = await inbox(agent);
  expect(redelivered).toMatchObject({ acknowledged: false, preview: "One more question" });
  expect(redelivered.delivery_id).not.toBe(delivery_id);
  await publishReview(agent, `${path}/${thread_id}/resolve`, {});
  await expect(thread.getByRole("heading")).toHaveText("Resolved");
});

test("a comment that arrives during a stale read still appears and keeps the draft", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "live-reviewer");
  const panel = await openComments(page, hub, "live");
  await waitForLiveStream(page);
  await expect(panel.getByText(/No comments yet/)).toBeVisible();
  const draft = panel.getByRole("textbox");
  await draft.fill("Keep this draft");
  const path = "/api/canvases/live/comments";
  const { version } = await (await agent(path)).json();
  const snapshotted = Promise.withResolvers();
  const release = Promise.withResolvers();
  let delayed = false;
  await page.route(`**${path}`, async (route) => {
    if (delayed) return route.continue();
    delayed = true;
    const response = await route.fetch();
    snapshotted.resolve();
    await release.promise;
    await route.fulfill({ response });
  });
  try {
    await publishReview(agent, path, { version, body: "First update" });
    await snapshotted.promise;
    // Wait until the browser has heard about the second write before
    // releasing the first response, which can't contain it.
    await page.evaluate(() => {
      window.sawCommentChange = false;
      window.addEventListener("scrim-comments-change", () => { window.sawCommentChange = true; }, { once: true });
    });
    await publishReview(agent, path, { version, body: "Second update" });
    await expect.poll(() => page.evaluate(() => window.sawCommentChange)).toBe(true);
    release.resolve();
    await expect(panel.getByRole("article").locator("p")).toHaveText(["First update", "Second update"]);
    await expect(draft).toHaveValue("Keep this draft");
  } finally {
    release.resolve();
  }
});

test("the open discussion catches up after a reconnect without reloading the canvas", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "reconnect-reviewer");
  const proxy = new FlakyProxy(hub.url);
  await proxy.start();
  try {
    await page.goto(`${proxy.url}/c/reconnect/`);
    await page.getByRole("button", { name: "Comments", exact: true }).click();
    const panel = page.getByRole("complementary", { name: "Comments" });
    await expect(panel.getByText(/No comments yet/)).toBeVisible();
    const draft = panel.getByRole("textbox");
    await draft.fill("Keep this draft through reconnect");
    await waitForLiveStream(page);
    const frame = await canvasFrame(page);
    await frame.evaluate(() => { window.viewerState = "keep me"; });

    proxy.fail();
    await expect.poll(() => proxy.refusedStreams).toBeGreaterThan(0);
    const path = "/api/canvases/reconnect/comments";
    const { version } = await (await agent(path)).json();
    await publishReview(agent, path, { version, body: "Arrived while offline" });
    proxy.recover();

    await expect(panel.getByRole("article").getByText("Arrived while offline")).toBeVisible();
    await expect(draft).toHaveValue("Keep this draft through reconnect");
    expect(await frame.evaluate(() => window.viewerState)).toBe("keep me");
  } finally {
    await proxy.stop();
  }
});

test("a request that is never answered doesn't block the discussion", async ({ hubPage: page, hub }) => {
  await page.clock.install();
  let stall = "GET";
  await page.route("**/api/canvases/stalled/comments", (route) => {
    // Neither answered nor failed: the page has to give up on its own.
    if (route.request().method() !== stall) return route.continue();
  });
  const panel = await openComments(page, hub, "stalled");
  await expect(panel.getByText("Loading comments…")).toBeVisible();
  await page.clock.runFor(16_000);
  await expect(panel.getByText(/took too long to load/)).toBeVisible();
  stall = "POST";
  await page.clock.runFor(15_000);
  await expect(panel.getByText(/No comments yet/)).toBeVisible();

  const draft = panel.getByRole("textbox");
  const post = panel.getByRole("button", { name: "Post comment" });
  await draft.fill("Keep this draft");
  await post.click();
  await expect(post).toBeDisabled();
  await page.clock.runFor(16_000);
  await expect(panel.getByText(/Couldn’t confirm the change/)).toBeVisible();
  await expect(draft).toHaveValue("Keep this draft");
  stall = "";
  await post.click();
  await expect(panel.getByRole("article").getByText("Keep this draft", { exact: true })).toBeVisible();
});

async function replaceHeading(agent, id) {
  const path = `/api/canvases/${id}/files/index.html`;
  const file = await agent(path);
  expect(await file.text()).toContain("Original");
  await agent(path, {
    method: "PUT",
    headers: { "If-Match": file.headers.get("etag"), "Content-Type": "text/html" },
    body: "<!doctype html><title>Review</title><h1>Revised</h1>",
  });
}

test("live reload keeps reply and new-thread drafts tied to the version each reviewed", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "draft-editor");
  const panel = await openComments(page, hub, "draft");
  await expect(canvasHeading(page)).toHaveText("Original");
  await waitForLiveStream(page);
  await postComment(panel, "Old title");
  const draft = panel.getByRole("textbox");
  await draft.fill("Separate topic");
  await panel.getByRole("button", { name: "Reply" }).click();
  await draft.fill("My reply");
  await draft.press("Escape");
  await expect(panel).toBeHidden();
  await page.locator("#comments-toggle").click();
  await expect(draft).toHaveValue("My reply");
  await replaceHeading(agent, "draft");
  await expect(canvasHeading(page)).toHaveText("Revised");
  await expect(panel.getByText("Earlier version")).toBeVisible();
  await expect(draft).toHaveValue("My reply");
  await expect(panel.getByRole("button", { name: "Post reply" })).toBeDisabled();
  await panel.getByRole("button", { name: "I reviewed the latest version" }).click();
  await panel.getByRole("button", { name: "Post reply" }).click();
  await expect(panel.getByRole("article").locator("p")).toHaveText(["Old title", "My reply"]);
  await expect(panel.getByText("Earlier version")).toHaveCount(1);
  await panel.getByRole("button", { name: "Resume new thread" }).click();
  await expect(draft).toHaveValue("Separate topic");
  await expect(panel.getByRole("button", { name: "Post comment" })).toBeDisabled();
});

test("an edit racing submission returns a real 409 and does not silently rebase the draft", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "race-editor");
  const panel = await openComments(page, hub, "conflict");
  await waitForLiveStream(page);
  const text = "Check original wording";
  await panel.getByRole("textbox").fill(text);
  // Order two real hub writes, without synthesizing the response or mutating the page.
  await page.route("**/api/canvases/conflict/comments", async (route) => {
    if (route.request().method() === "POST") await replaceHeading(agent, "conflict");
    await route.continue();
  });
  const submit = panel.getByRole("button", { name: "Post comment" });
  const result = page.waitForResponse((r) => r.url().endsWith("/conflict/comments") && r.request().method() === "POST");
  await submit.click();
  expect((await result).status()).toBe(409);
  await expect(panel.getByText(/Canvas changed/)).toBeVisible();
  await expect(submit).toBeDisabled();
  await expect(panel.getByRole("textbox")).toHaveValue(text);
  await expect(panel.getByRole("article")).toHaveCount(0);
  await page.unroute("**/api/canvases/conflict/comments");
  await expect(canvasHeading(page)).toHaveText("Revised");
  await panel.getByRole("button", { name: "I reviewed the latest version" }).click();
  await submit.click();
  await expect(panel.getByRole("article").locator("p")).toHaveText([text]);
});

test("pick a canvas link without activating it, and reopen its thread at the right page and version", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "element-reviewer");
  const panel = await openComments(page, hub, "anchors");
  const frame = page.frameLocator("#canvas-frame");
  await waitForLiveStream(page);
  await frame.getByRole("link", { name: "Details" }).click();
  const link = frame.getByRole("link", { name: "Export report" });
  await expect(link).toBeVisible();
  await panel.getByRole("button", { name: "Pick element" }).click();
  await expect(page.getByText(/Click or tap an element/)).toBeVisible();
  await link.hover();
  await expect(frame.locator("[data-scrim-element-outline]")).toBeVisible();
  await link.click();
  await expect(link).toBeVisible();
  await expect(panel.getByRole("textbox")).toBeFocused();
  await expect(panel.getByText("<a> · details?v.html", { exact: true })).toBeVisible();
  await postComment(panel, "Can we clarify what this exports?");
  const [{ anchor }] = (await (await agent("/api/canvases/anchors/comments")).json()).threads;
  expect(anchor).toEqual({ page: "details?v.html", selector: "body > main:nth-of-type(1) > a:nth-of-type(1)" });

  await page.reload();
  await page.getByRole("button", { name: "Comments", exact: true }).click();
  await expect(canvasHeading(page)).toHaveText("Original");
  await waitForLiveStream(page);
  const thread = panel.getByRole("article");
  await thread.getByRole("button", { name: "Show element" }).click();
  await expect(page.getByText("Element highlighted", { exact: true })).toBeVisible();
  await expect(link).toBeVisible();
  await expect(frame.locator("[data-scrim-element-outline]")).toBeVisible();
  await page.getByRole("button", { name: "Back to comments" }).click();
  await expect(frame.locator("[data-scrim-element-outline]")).toHaveCount(0);

  // Capture a second draft at the same element, this time using the keyboard.
  await panel.getByRole("button", { name: "Pick element" }).click();
  await expect(page.getByText(/Click or tap an element/)).toBeVisible();
  await link.press("Enter");
  const draft = panel.getByRole("textbox");
  await draft.fill("Rename the export link");
  await replaceHeading(agent, "anchors");
  await expect(thread.getByText("Earlier version", { exact: true })).toBeVisible();
  await expect(thread.getByRole("button", { name: "Show element" })).toHaveCount(0);
  await expect(draft).toHaveValue("Rename the export link");
  await expect(panel.getByRole("button", { name: "Post comment" })).toBeDisabled();
  await expect(panel.getByRole("button", { name: "I reviewed the latest version" })).toBeHidden();
  await panel.getByRole("button", { name: "Remove element" }).click();
  await panel.getByRole("button", { name: "I reviewed the latest version" }).click();
  await panel.getByRole("button", { name: "Post comment" }).click();
  await expect(panel.getByText("Rename the export link", { exact: true })).toBeVisible();
  const threads = (await (await agent("/api/canvases/anchors/comments")).json()).threads;
  expect(threads[0].anchor).toEqual(anchor);
  expect(threads[1]).not.toHaveProperty("anchor");
});

test("an element that can't be named picks its container, and the page background says so", async ({ hubPage: page, hub }) => {
  const panel = await openComments(page, hub, "unnamed");
  const frame = page.frameLocator("#canvas-frame");
  await panel.getByRole("button", { name: "Pick element" }).click();
  await expect(page.getByText(/Click or tap an element/)).toBeVisible();
  await frame.locator("body").click({ position: { x: 400, y: 500 } });
  await expect(page.getByText(/That’s the page background/)).toBeVisible();
  await frame.getByText("Inside the drawing").click();
  await expect(panel.getByText("<svg> · Canvas home", { exact: true })).toBeVisible();
});

test("a directory page's thread reopens with or without the trailing slash", async ({ hubPage: page, hub }) => {
  const panel = await openComments(page, hub, "unnamed");
  await page.frameLocator("#canvas-frame").getByRole("link", { name: "Reports" }).click();
  await expect(canvasHeading(page)).toHaveText("Reports");
  await panel.getByRole("button", { name: "Pick element" }).click();
  await expect(page.getByText(/Click or tap an element/)).toBeVisible();
  await canvasHeading(page).click();
  await expect(panel.getByText("<h1> · reports", { exact: true })).toBeVisible();
  await postComment(panel, "Reports heading");
  await page.goto(`${hub.canvasURL("unnamed")}?page=reports/`);
  await expect(canvasHeading(page)).toHaveText("Reports");
  await page.getByRole("button", { name: "Comments", exact: true }).click();
  await panel.getByRole("button", { name: "Show element" }).click();
  await expect(page.getByText("Element highlighted", { exact: true })).toBeVisible();
});

test("picking on a touch viewport makes space for the canvas and returns to the draft", async ({ browser, hub }) => {
  const context = await browser.newContext({ storageState: hub.storageState, hasTouch: true, viewport: { width: 390, height: 844 } });
  try {
    const page = await context.newPage();
    const panel = await openComments(page, hub, "touch");
    await panel.getByRole("textbox").fill("Keep this draft");
    const pick = panel.getByRole("button", { name: "Pick element" });
    await pick.tap();
    await expect(page.getByText(/Click or tap an element/)).toBeVisible();
    await expect(panel).toBeHidden();
    await page.getByRole("button", { name: "Cancel", exact: true }).tap();
    await expect(panel.getByRole("textbox")).toHaveValue("Keep this draft");
    await pick.tap();
    await expect(page.getByText(/Click or tap an element/)).toBeVisible();
    await canvasHeading(page).tap();
    await expect(panel.getByText("<h1> · Canvas home", { exact: true })).toBeVisible();
    await expect(panel.getByRole("textbox")).toHaveValue("Keep this draft");
    await panel.getByRole("button", { name: "Post comment" }).tap();
    await expect(panel.getByText("Keep this draft", { exact: true })).toBeVisible();
    await panel.getByRole("button", { name: "Show element" }).tap();
    await expect(page.getByText("Element highlighted", { exact: true })).toBeVisible();
    await expect(canvasHeading(page)).toBeInViewport();
    await page.getByRole("button", { name: "Back to comments" }).tap();
    await expect(panel.getByText("Keep this draft", { exact: true })).toBeVisible();
  } finally {
    await context.close();
  }
});

test("an iPad tap attaches a link without activating it, and posting waits for the pick", async ({ browser, hub }) => {
  const context = await browser.newContext({ viewport: devices["iPad Mini"].viewport, hasTouch: true, storageState: hub.storageState });
  try {
    const page = await context.newPage();
    const panel = await openComments(page, hub, "tablet");
    const draft = panel.getByRole("textbox");
    const post = panel.getByRole("button", { name: "Post comment" });
    const pick = panel.getByRole("button", { name: "Pick element" });
    await draft.fill("Ask about the details");
    await pick.tap();
    await expect(page.getByText(/Click or tap an element/)).toBeVisible();
    await expect(post).toBeDisabled();
    await page.getByRole("button", { name: "Cancel", exact: true }).tap();
    await expect(post).toBeEnabled();

    await pick.tap();
    await expect(page.getByText(/Click or tap an element/)).toBeVisible();
    const frame = page.frameLocator("#canvas-frame");
    await frame.getByRole("link", { name: "Details" }).tap();
    await expect(panel.getByText("<a> · Canvas home", { exact: true })).toBeVisible();
    await expect(canvasHeading(page)).toHaveText("Original");
    await expect(draft).toHaveValue("Ask about the details");
    await post.tap();
    await expect(panel.getByRole("article").getByText("Ask about the details")).toBeVisible();
    await panel.getByRole("button", { name: "Show element" }).tap();
    await expect(frame.locator("[data-scrim-element-outline]")).toBeVisible();
    await expect(canvasHeading(page)).toHaveText("Original");
  } finally {
    await context.close();
  }
});

test("file views keep general comments when element picking is unavailable", async ({ hubPage: page, hub }) => {
  const panel = await openComments(page, hub, "nonhtml");
  await panel.getByRole("button", { name: "Pick element" }).click();
  await expect(panel.getByRole("alert")).toHaveText("Element picking is available on canvas HTML pages.");
  await postComment(panel, "General feedback for a rendered file");
});

test("a long comment and device name fit a phone drawer without hiding the composer", async ({ hubPage: page, hub }) => {
  await device(page, hub, "phone-reviewer-with-a-long-device-name");
  await page.setViewportSize({ width: 360, height: 720 });
  const panel = await openComments(page, hub, "phone");
  await postComment(panel, "unbroken".repeat(80));
  await expect(page.locator("#canvas-frame")).toBeHidden();
  const picker = panel.getByLabel("Send thread to agent");
  const option = picker.locator("option").filter({ hasText: "phone-reviewer" });
  await picker.selectOption({ label: await option.textContent() });
  for (const el of [page.locator("body"), panel, panel.getByRole("region"), panel.locator("form")]) {
    expect(await el.evaluate((node) => node.scrollWidth <= node.clientWidth), "no horizontal scroll").toBe(true);
  }
  await expect(panel.getByRole("textbox")).toBeInViewport({ ratio: 1 });
  await expect(panel.getByRole("button", { name: "Post comment" })).toBeInViewport({ ratio: 1 });
  await panel.getByRole("button", { name: "Close" }).click();
  await expect(canvasHeading(page)).toHaveText("Original");
  await expect(page.locator("#canvas-frame")).toBeVisible();
});
