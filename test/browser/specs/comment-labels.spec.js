import { expect, openComments, test, VIEWPORTS, waitForLiveStream } from "../lib/fixtures.js";

const report = `<!doctype html><html lang="en"><meta charset="utf-8"><title>Accessibility review</title>
  <style>body{margin:3rem auto;max-width:30rem;padding:0 1.25rem;font:1rem/1.5 system-ui;background:#f1f5f9;color:#0f172a} main{background:white;border-radius:1rem;padding:1.5rem} h1{line-height:1.15}</style>
  <main><p>DESIGN SYSTEM / WIP</p><h1>Accessibility review</h1><p>Walk through contrast, keyboard navigation, and mobile layouts before the component library is published.</p></main></html>`;

test.use({ canvases: { "accessibility-review": { "index.html": report } }, hubRoles: { "accessibility-review": "commenter" } });

test("a Commenter suggests a label and an Editor applies it without changing the discussion", async ({ hubPage: page, hub }, info) => {
  const id = "accessibility-review";
  const name = "Needs accessibility review";
  await page.setViewportSize(VIEWPORTS.phone);
  const panel = await openComments(page, hub, id);
  await panel.getByRole("textbox", { name: "New thread" }).fill("Please track accessibility before publishing.");
  await panel.getByText("Suggest a label", { exact: true }).click();
  await panel.getByLabel("Label name (optional)").fill(name);
  if (process.env.SCRIM_LABELS_PROOF) await page.screenshot({ path: info.outputPath("comment-suggestion-phone.png") });
  await panel.getByRole("button", { name: "Post comment" }).click();
  const message = panel.getByRole("article");
  await expect(message.getByText(name, { exact: true })).toBeVisible();
  await expect(message.getByRole("button", { name: "Apply label" })).toHaveCount(0);
  await expect(page.locator("#canvas-menu-labels li")).toHaveCount(0);

  await page.setViewportSize(VIEWPORTS.desktop);
  await hub.grantPerson(id, "editor");
  await openComments(page, hub, id);
  const apply = message.getByRole("button", { name: "Apply label" });
  await expect(apply).toBeVisible();
  if (process.env.SCRIM_LABELS_PROOF) await page.screenshot({ path: info.outputPath("comment-apply-desktop.png") });
  await apply.click();
  await expect(message.getByText("· Applied", { exact: true })).toBeVisible();
  await expect(message.getByText("Please track accessibility before publishing.", { exact: true })).toBeVisible();

  // A second editor or agent can undo it while this discussion is open.
  await waitForLiveStream(page);
  const removed = await fetch(`${hub.url}/api/canvases/${id}/labels`, {
    method: "PATCH",
    headers: { ...hub.auth(), "Content-Type": "application/json" },
    body: JSON.stringify({ remove: [name] }),
  });
  expect(removed.ok).toBe(true);
  await expect(apply).toBeVisible();
  await expect(page.locator("#canvas-menu-labels li")).toHaveCount(0);
  await apply.click();
  await expect(message.getByText("· Applied", { exact: true })).toBeVisible();

  await hub.grantPerson(id, "viewer");
  await page.reload();
  await page.locator("#menu-btn").click();
  await expect(page.getByRole("list", { name: "Canvas labels" }).getByText(name, { exact: true })).toBeVisible();
});
