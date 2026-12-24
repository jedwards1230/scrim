import { canvasHeading, expect, test } from "../lib/fixtures.js";

const files = { "index.html": "<!doctype html><title>Review</title><h1>Original</h1>" };

test.use({
  canvases: { thread: files, roles: files, inbox: files, draft: files, conflict: files, phone: files },
  hubRoles: { roles: "commenter", inbox: "editor", draft: "editor" },
});

async function openComments(page, hub, id) {
  await page.goto(hub.canvasURL(id));
  await page.getByRole("button", { name: "Comments", exact: true }).click();
  const panel = page.getByRole("complementary", { name: "Comments" });
  await expect(panel).toBeVisible();
  return panel;
}

async function post(panel, text) {
  await panel.getByRole("textbox").fill(text);
  await panel.getByRole("button", { name: /^Post (comment|reply)$/ }).click();
  await expect(panel.getByRole("article").getByText(text, { exact: true })).toBeVisible();
}

// Sign in a distinct device for each test. Its API calls carry no browser
// cookies, even though the device and the human belong to the same account.
async function device(page, hub, name) {
  await page.goto(`${hub.url}/tokens`);
  await page.locator("#mint-name").fill(name);
  await page.getByRole("button", { name: "Sign in again & create" }).click();
  const token = await page.locator("#secret-value").inputValue();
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

test("thread replies survive resolution, reopening and removal of the original", async ({ hubPage: page, hub }) => {
  const panel = await openComments(page, hub, "thread");
  const thread = panel.getByRole("article");
  const literal = '<img alt="draft"> <b>Keep this literal</b>';
  await post(panel, literal);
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
  await post(panel, "Human reply");
  await expect(thread.getByRole("button", { name: "Delete" })).toHaveCount(1);

  await hub.grantPerson("roles", "editor");
  await openComments(page, hub, "roles");
  await expect(page.getByTitle("Your access")).toHaveText("Editor");
  await expect(page.locator("#bar-share")).toHaveCount(0);
  await expect(thread.getByRole("button", { name: "Delete" })).toHaveCount(2);
  await expect(thread.getByRole("button", { name: "Resolve" })).toBeEnabled();
  await expect(thread.getByLabel("Send thread to agent")).toBeVisible();

  // A refresh must also remove stale capabilities in an already open drawer.
  await hub.grantPerson("roles", "viewer");
  await panel.getByRole("button", { name: "Refresh" }).click();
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
  const panel = await openComments(page, hub, "inbox");
  await post(panel, "Check the title");
  const send = panel.getByRole("button", { name: "Send to agent" });
  await expect(send).toBeDisabled();
  const picker = panel.getByLabel("Send thread to agent");
  const recipient = picker.locator("option").filter({ hasText: "Device: proofreader" });
  await picker.selectOption({ label: await recipient.textContent() });
  await send.click();
  await expect(panel.getByText(/Sent to .*proofreader.*Unread/)).toBeVisible();
  const inbox = async (client) => (await (await client("/api/comment-inbox")).json()).items;
  expect(await inbox(other)).toEqual([]);
  const items = await inbox(agent);
  expect(items).toMatchObject([{ canvas_id: "inbox", acknowledged: false, preview: "Check the title" }]);
  const { thread_id, delivery_id, version } = items[0];
  const path = "/api/canvases/inbox/comments";
  const publish = (url, data) => agent(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
  await publish(`${path}/${thread_id}/ack`, { delivery_id });
  await publish(path, { thread_id, version, body: "Title checked" });
  await panel.getByRole("button", { name: "Refresh" }).click();
  await expect(panel.getByText(/Sent to .*proofreader.*Acknowledged/)).toBeVisible();
  const thread = panel.getByRole("article");
  await expect(thread.locator("p")).toHaveText(["Check the title", "Title checked"]);
  await expect(thread.locator(".comment-by strong")).toHaveText([/^Human · /, /^Agent · Device: proofreader for /]);
  await thread.getByRole("button", { name: "Reply" }).click();
  await post(panel, "One more question");
  await expect(panel.getByText(/Sent to .*proofreader.*Unread/)).toBeVisible();
  const [redelivered] = await inbox(agent);
  expect(redelivered).toMatchObject({ acknowledged: false, preview: "One more question" });
  expect(redelivered.delivery_id).not.toBe(delivery_id);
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
  const stream = page.waitForResponse((r) => r.url().includes("/__events") && r.ok());
  const panel = await openComments(page, hub, "draft");
  await expect(canvasHeading(page)).toHaveText("Original");
  await stream;
  await post(panel, "Old title");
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
  await expect(panel.getByText(/Stale · earlier version/)).toBeVisible();
  await expect(draft).toHaveValue("My reply");
  await expect(panel.getByRole("button", { name: "Post reply" })).toBeDisabled();
  await panel.getByRole("button", { name: "I reviewed the latest version" }).click();
  await panel.getByRole("button", { name: "Post reply" }).click();
  await expect(panel.getByRole("article").locator("p")).toHaveText(["Old title", "My reply"]);
  await expect(panel.getByRole("article").getByText(/^Current version /)).toBeVisible();
  await panel.getByRole("button", { name: "Resume new thread" }).click();
  await expect(draft).toHaveValue("Separate topic");
  await expect(panel.getByRole("button", { name: "Post comment" })).toBeDisabled();
});

test("an edit racing submission returns a real 409 and does not silently rebase the draft", async ({ hubPage: page, hub }) => {
  const agent = await device(page, hub, "race-editor");
  const stream = page.waitForResponse((r) => r.url().includes("/__events") && r.ok());
  const panel = await openComments(page, hub, "conflict");
  await stream;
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

test("a long comment and device name fit a phone drawer without hiding the composer", async ({ hubPage: page, hub }) => {
  await device(page, hub, "phone-reviewer-with-a-long-device-name");
  await page.setViewportSize({ width: 360, height: 720 });
  const panel = await openComments(page, hub, "phone");
  await post(panel, "unbroken".repeat(80));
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
