import { canvasHeading, expect, test, VIEWPORTS, waitForLiveStream } from "../lib/fixtures.js";

const OUTSIDE_IMAGE = "https://preview-assets.invalid/chart.svg";
const IMAGE = '<svg xmlns="http://www.w3.org/2000/svg" width="7" height="7"><rect width="7" height="7" fill="teal"/></svg>';

const REPORT = `<!doctype html>
<title>Workshop totals</title>
<link rel="stylesheet" href="style.css">
<h1>Workshop totals</h1>
<img src="${OUTSIDE_IMAGE}" alt="External chart">
<img src="chart.svg" alt="Local chart">
<button type="button">Show total</button>
<output>Pending</output>
<script>
  const output = document.querySelector('output');
  output.textContent = 'Ready';
  document.querySelector('button').onclick = () => { output.textContent = '17 samples'; };
</script>`;

test.use({
  canvases: {
    report: { "index.html": REPORT, "style.css": "h1 { color: rgb(12, 34, 56); }", "chart.svg": IMAGE },
    notes: { "index.md": "# Workshop notes\n\n*Label samples before counting.*\n" },
    output: { "build.log": "Samples processed: 17\n" },
    empty: {},
  },
  hubRoles: { notes: "viewer" },
});

 const card = (page, id) => page.locator("article.card-wrap").filter({ has: page.locator(`.card[data-id="${id}"]`) });

async function preview(page, id) {
  const entry = card(page, id);
  const iframe = entry.locator("iframe");
  // Loading is lazy: bring each card into view before looking into its frame.
  await iframe.scrollIntoViewIfNeeded();
  await expect(iframe).toHaveAttribute("loading", "lazy");
  await expect(iframe).toHaveAttribute("sandbox", "");
  await expect(iframe).toHaveAttribute("title", /\S/);
  await expect(iframe).toHaveAttribute("inert", "");
  await expect(entry.locator("a iframe")).toHaveCount(0);
  return entry.frameLocator("iframe");
}

test("a gallery preview renders its own files without running the canvas or counting as a viewer", async ({ hubPage: page, hub }) => {
  let externalRequests = 0;
  await page.route(OUTSIDE_IMAGE, async (route) => {
    externalRequests++;
    await route.fulfill({ contentType: "image/svg+xml", body: IMAGE });
  });

  await page.goto(hub.url);
  const frame = await preview(page, "report");
   await expect(frame.locator("h1")).toHaveCSS("color", "rgb(12, 34, 56)");
  await expect(frame.getByAltText("Local chart")).toHaveJSProperty("naturalWidth", 7);
  await expect(frame.locator("output")).toHaveText("Pending");
  expect(externalRequests).toBe(0);

  const response = await page.request.get(`${hub.url}/api/canvases`, { failOnStatusCode: true });
  const canvases = await response.json();
  expect(canvases.find(({ id }) => id === "report").sse_clients).toBe(0);

  await card(page, "report").locator("a.card").click();
  await expect(page).toHaveURL(hub.canvasURL("report"));
  await expect(canvasHeading(page)).toHaveText("Workshop totals");
  const live = page.frameLocator("#canvas-frame");
  await expect(live.locator("output")).toHaveText("Ready");
  await live.getByRole("button", { name: "Show total" }).click();
  await expect(live.locator("output")).toHaveText("17 samples");
  await expect(live.getByAltText("External chart")).toHaveJSProperty("naturalWidth", 7);
  expect(externalRequests).toBe(1);
  await waitForLiveStream(page);
});

test("on a phone the gallery previews shared Markdown, a posted log, and an empty canvas", async ({ hubPage: page, hub }) => {
  await page.setViewportSize(VIEWPORTS.phone);
  await page.goto(hub.url);

  await expect(card(page, "notes").getByText("Viewer", { exact: true })).toBeVisible();
  const notes = await preview(page, "notes");
   await expect(notes.locator("h1")).toHaveText("Workshop notes");
  await expect(notes.locator("em")).toHaveText("Label samples before counting.");

  const output = await preview(page, "output");
  await expect(output.getByText("Samples processed: 17", { exact: true })).toBeVisible();

  const empty = await preview(page, "empty");
   await expect(empty.locator("h1")).toHaveText("Waiting for your agent");
});
