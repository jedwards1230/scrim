import { expect, test, VIEWPORTS } from "../lib/fixtures.js";

const workshop = {
  roadmap: { title: "Launch roadmap", description: "Milestones for the next service release.", tone: "#dce9df", result: "4 milestones", labels: ["Planning", "Review"] },
  release: { title: "Release checklist", description: "Checklist for staging and production.", tone: "#f1e4d8", result: "6 of 8 checks complete", labels: ["Review"] },
  access: { title: "Access audit", description: "Accounts waiting for a quarterly review.", tone: "#deebf2", result: "2 accounts to review", labels: ["Operations", "review"] },
  notes: { title: "Workshop notes", description: "Decisions and owners from the kickoff.", tone: "#eee3ef", result: "3 decisions recorded", labels: [] },
  private: { title: "Private budget", description: "A canvas shared only by its link.", tone: "#f1edda", result: "Draft estimates", labels: ["Finance only"] },
};

const pages = Object.fromEntries(Object.entries(workshop).map(([id, data]) => [id, {
  "index.html": `<!doctype html><meta charset="utf-8"><title>${data.title}</title>
  <style>
    body { background:${data.tone}; color:#263328; padding:24px; font:16px system-ui,sans-serif; }
    small { text-transform:uppercase; letter-spacing:.14em; }
    h1 { font-size:clamp(26px,6vw,42px); line-height:1.1; margin:14px 0; }
    p { padding:12px; background:#ffffffa0; border-radius:6px; }
  </style>
  <small>Workshop · Workspace</small><h1>${data.title}</h1><p>${data.result}</p>`,
}]));

const card = (page, id) => page.locator("article.card-wrap").filter({ has: page.locator(`.card[data-id="${id}"]`) });
const actions = (page, id) => card(page, id).getByRole("button", { name: `Actions for ${workshop[id].title}` });
const visibleTitles = (page) => page.locator("article.card-wrap:not([hidden]) h2");
const labelFilter = (page) => page.getByRole("combobox", { name: "Label", exact: true });

async function hubRequest(hub, route, method, body) {
  const response = await fetch(`${hub.url}/api/canvases${route}`, {
    method, headers: { ...hub.auth(), "Content-Type": "application/json" }, body: JSON.stringify(body),
  });
  if (!response.ok) throw new Error(`${method} ${route}: HTTP ${response.status} ${await response.text()}`);
  return response;
}

function patchLabels(hub, id, change) {
  return hubRequest(hub, `/${id}/labels`, "PATCH", change);
}

async function editLabels(page, id) {
  await actions(page, id).click();
  await card(page, id).getByRole("button", { name: "Edit labels…" }).click();
  const dialog = page.getByRole("dialog", { name: "Edit labels" });
  await expect(dialog).toBeVisible();
  return dialog;
}

async function capture(page, info, name) {
  if (process.env.SCRIM_CAPTURE_GALLERY_LABELS === "1") {
    await page.screenshot({ path: info.outputPath(`${name}.png`) });
  }
}

test.use({
  canvases: pages,
  hubRoles: { release: "editor", access: "viewer", notes: "commenter", private: "viewer" },
  // Avoid trace snapshot scripts in the scriptless previews.
  trace: { mode: "retain-on-failure", snapshots: false },
});

test.describe("Accounts hub gallery labels", () => {
  test.beforeAll(async ({ hub }) => {
    const now = Date.now();
    await Promise.all(Object.entries(workshop).map(async ([id, { title, description, labels }], i) => {
      await hubRequest(hub, "", "POST", { id, title, description });
      if (labels.length) await patchLabels(hub, id, { add: labels });
      hub.age(id, new Date(now - (i + 1) * 3_600_000));
    }));
    await hubRequest(hub, "/private/grants/person%40browser.example?kind=user", "DELETE");
  });

  test("combines label and text filters, clears empty results, and sorts the full cards", async ({ hubPage: page, hub }, info) => {
    await page.setViewportSize(VIEWPORTS.desktop);
    await page.goto(hub.url);
    const sort = page.getByRole("combobox", { name: "Sort by" });
    const search = page.getByRole("searchbox", { name: "Search canvases" });
    const labels = labelFilter(page);
    const titles = ["Launch roadmap", "Release checklist", "Access audit", "Workshop notes"];
    await expect(sort).toHaveValue("recent");
    await expect(visibleTitles(page)).toHaveText(titles);
    await expect(labels.locator("option").filter({ hasText: "Finance only" })).toHaveCount(0);

    if (process.env.SCRIM_CAPTURE_GALLERY_LABELS === "1") {
      for (const id of ["roadmap", "release", "access", "notes"]) {
        await expect(card(page, id).frameLocator("iframe").locator("h1")).toHaveText(workshop[id].title);
      }
      await capture(page, info, "gallery-labels-desktop");
    }

    await sort.selectOption({ label: "Oldest updated" });
    await expect(visibleTitles(page)).toHaveText([...titles].reverse());
    await sort.selectOption({ label: "Title (A–Z)" });
    await expect(visibleTitles(page)).toHaveText(["Access audit", "Launch roadmap", "Release checklist", "Workshop notes"]);
    await labels.selectOption({ label: "Review" });
    await expect(visibleTitles(page)).toHaveText(["Launch roadmap", "Release checklist"]);
    await search.fill("STAGING production");
    await expect(visibleTitles(page)).toHaveText(["Release checklist"]);
    await search.fill("launch staging");
    const empty = page.getByRole("heading", { name: "No matching canvases" });
    await expect(empty).toBeVisible();
    await page.getByRole("button", { name: "Clear filters", exact: true }).click();
    await expect(search).toBeFocused();
    await expect(search).toHaveValue("");
    await expect(labels).toHaveValue("all");
    await expect(empty).toBeHidden();
    await labels.selectOption({ label: "Unlabelled" });
    await expect(visibleTitles(page)).toHaveText(["Workshop notes"]);
    await labels.selectOption({ label: "review" });
    await expect(visibleTitles(page)).toHaveText(["Access audit"]);
  });

  test("an owner can edit labels and an editor can combine browser edits with newer agent labels", async ({ hubPage: page, hub }, info) => {
    await page.setViewportSize(VIEWPORTS.phone);
    await page.goto(hub.url);
    await expect(page.getByRole("heading", { name: "Canvases" })).toBeVisible();
    for (const [id, role] of [["access", "Viewer"], ["notes", "Commenter"]]) {
      await expect(card(page, id).getByText(role, { exact: true })).toBeVisible();
      await expect(actions(page, id)).toHaveCount(0);
    }
    await expect(card(page, "access").getByText("Operations", { exact: true })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(VIEWPORTS.phone.width);
    await capture(page, info, "gallery-labels-phone");

    const ownerDialog = await editLabels(page, "roadmap");
    const draft = ownerDialog.getByRole("textbox", { name: "New label" });
    await expect(draft).toBeFocused();
    const existing = ownerDialog.getByRole("combobox", { name: "Existing label" });
    // A new share reaches the reuse catalog on the next poll, but the
    // gallery only renders its card after reload.
    await hub.grantPerson("private", "viewer");
    try {
      await expect(existing.locator("option").filter({ hasText: "Finance only" })).toHaveCount(1);
      await expect(card(page, "private")).toHaveCount(0);
      await expect(page.locator("#canvas-label-filter option").filter({ hasText: "Finance only" })).toHaveCount(0);
    } finally {
      await hubRequest(hub, "/private/grants/person%40browser.example?kind=user", "DELETE");
    }
    await existing.selectOption({ label: "Operations" });
    await ownerDialog.getByRole("button", { name: "Reuse label" }).click();
    await expect(ownerDialog.getByRole("button", { name: "Remove label: Operations" })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(ownerDialog).toBeHidden();
    await expect(actions(page, "roadmap")).toBeFocused();

    const literal = "Handoff <draft> ✨";
    const dialog = await editLabels(page, "release");
    await expect(card(page, "release").getByRole("button", { name: "Share…", includeHidden: true })).toHaveCount(0);
    await expect(dialog.getByRole("button", { name: "Remove label: Review" })).toBeVisible();
    const input = dialog.getByRole("textbox", { name: "New label" });
    await input.fill(`  ${literal}  `);
    // Another writer can add labels while this dialog holds an older view.
    await patchLabels(hub, "release", { add: ["Team handoff"] });
    await expect(dialog.getByRole("button", { name: "Remove label: Team handoff" })).toBeVisible();
    await expect(input).toHaveValue(`  ${literal}  `);
    await dialog.getByRole("button", { name: "Create label" }).click();
    await expect(dialog.getByRole("button", { name: `Remove label: ${literal}` })).toBeVisible();
    await expect(dialog.getByRole("status")).toHaveText("Labels saved.");
    await expect(input).toHaveValue("");
    const bounds = await dialog.boundingBox();
    expect(bounds.x).toBeGreaterThanOrEqual(0);
    expect(bounds.x + bounds.width).toBeLessThanOrEqual(VIEWPORTS.phone.width);
    await capture(page, info, "gallery-label-editor-phone");

    // An addition that lands just before the browser's removal must survive it,
    // even though the dialog did not yet know about it when the person clicked.
    await page.route(`${hub.url}/api/canvases/release/labels`, async (route) => {
      await patchLabels(hub, "release", { add: ["Release train"] });
      await route.continue();
    }, { times: 1 });
    await dialog.getByRole("button", { name: "Remove label: Review" }).click();
    await expect(dialog.getByRole("button", { name: "Remove label: Review" })).toHaveCount(0);
    await expect(dialog.getByRole("button", { name: "Remove label: Release train" })).toBeVisible();
    await dialog.getByRole("button", { name: "Close" }).click();
    await page.reload();
    const chips = card(page, "release").getByRole("list", { name: "Canvas labels" });
    await expect(chips.getByText(literal, { exact: true })).toBeVisible();
    await expect(chips.getByText("Team handoff", { exact: true })).toBeVisible();
    await expect(chips.getByText("Release train", { exact: true })).toBeVisible();
    await expect(chips.getByText("Review", { exact: true })).toHaveCount(0);
  });

  test("a share-link viewer sees labels but has no editing controls", async ({ page, hub }) => {
    const response = await hubRequest(hub, "/private/grants", "POST", { kind: "link" });
    const { link_secret: secret } = await response.json();
    await page.goto(`${hub.canvasURL("private")}?k=${encodeURIComponent(secret)}`);
    await page.getByRole("button", { name: "Private budget" }).click();
    await expect(page.getByRole("list", { name: "Canvas labels" }).getByText("Finance only")).toBeVisible();
    await expect(page.getByRole("button", { name: "Edit labels…", includeHidden: true })).toHaveCount(0);
  });
});

test("a populated local gallery has no hub label controls", async ({ page, daemon }) => {
  await page.goto(`${daemon.url}/?t=${daemon.token}`);
  await expect(page.getByRole("heading", { name: "roadmap" })).toBeVisible();
  await expect(page.getByRole("combobox", { name: "Label" })).toHaveCount(0);
  await expect(page.getByRole("combobox", { name: "Sort by" })).toHaveCount(0);
});
