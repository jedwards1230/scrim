import { VIEWPORTS, canvasFrame, expect, test, waitForLiveStream } from "../lib/fixtures.js";

const tracker = `<!doctype html><html lang="en"><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Trail maintenance tracker</title>
<style>
  * { box-sizing: border-box; }
  body { margin: 0; background: #eff3eb; color: #183526; font: 16px/1.5 system-ui, sans-serif; }
  main { margin: 2rem auto; width: min(46rem, calc(100% - 2rem)); }
  h1, h2 { line-height: 1.2; margin: 0 0 .6rem; }
  header p { margin-top: 0; color: #435a4d; }
  section { background: #fff; border: 1px solid #c9d4c8; border-radius: .8rem; margin: 1rem 0; padding: 1.2rem; }
  label, textarea { display: block; width: 100%; }
  textarea { font: inherit; border: 1px solid #95a99b; border-radius: .3rem; padding: .5rem; min-height: 4rem; resize: vertical; margin: .4rem 0 .7rem; }
  button { font: inherit; color: #fff; background: #27543a; border: 0; padding: .4rem .8rem; border-radius: .35rem; cursor: pointer; }
  li { margin: .35rem 0; }
  small, output { display: block; margin-top: .45rem; }
</style>
<main>
  <header><h1>Trail maintenance tracker</h1><p>North loop · Field notes and route surveys</p></header>
  <section>
    <h2>Field notes</h2><ul id="notes" aria-label="Shared field notes"></ul>
    <form><label for="draft">Draft note</label><textarea id="draft"></textarea>
    <button>Post note</button><small>Your draft stays on your canvas until you post.</small>
    <output id="note-status" aria-label="Note status"></output></form>
  </section>
  <section>
    <h2>Shared files</h2><ul id="files" aria-label="Shared files"></ul>
    <button id="upload">Share a file</button><output id="upload-status" aria-label="Upload status"></output>
  </section>
</main>
<script>
const $ = (selector) => document.querySelector(selector);
const notes = scrim.collections, files = scrim.uploads;
const draft = $('#draft'), form = $('form'), noteStatus = $('#note-status'), uploadStatus = $('#upload-status');
const empty = (description) => Object.assign(document.createElement('li'), { textContent: description });
const noteList = async () => {
  const page = await notes.list('notes').catch(error => {
    if (error.code === 'collection_not_found') return { records: [] };
    throw error;
  });
  $('#notes').replaceChildren(...(page.records.length ? page.records.map(({ value }) => empty(value.text)) : [empty('No shared notes yet.')]));
};
const fileList = async () => {
  const { files: shared } = await files.list();
  $('#files').replaceChildren(...(shared.length ? shared.map(file => {
    const row = document.createElement('li');
    const button = Object.assign(document.createElement('button'), { type: 'button', textContent: file.name });
    button.onclick = () => files.open(file.id).catch(error => { uploadStatus.textContent = error.code; });
    row.append(button);
    return row;
  }) : [empty('No shared files yet.')]));
};
draft.value = localStorage.getItem('field-draft') || '';
draft.oninput = () => localStorage.setItem('field-draft', draft.value);
form.onsubmit = async (event) => {
  event.preventDefault();
  try {
    await notes.set('notes', 'note-' + Date.now(), { text: draft.value }, { expectedVersion: null });
    draft.value = '';
    localStorage.removeItem('field-draft');
    noteStatus.textContent = 'Note shared';
  } catch (error) { noteStatus.textContent = error.code; }
};
$('#upload').onclick = async () => {
  uploadStatus.textContent = '';
  try {
    const file = await files.upload({ onProgress: ({ loaded, total }) => {
      uploadStatus.textContent = 'Uploading ' + loaded + ' of ' + total + ' bytes';
    } });
    uploadStatus.textContent = file.name + ' shared';
  } catch (error) { uploadStatus.textContent = error.code; }
};
const updateNotes = () => noteList().catch(error => { noteStatus.textContent = error.code; });
const updateFiles = () => fileList().catch(error => { uploadStatus.textContent = error.code; });
notes.subscribe('notes', updateNotes);
files.subscribe(updateFiles);
updateNotes();
updateFiles();
</script></html>`;

const id = "trail-tracker";
const liveID = "trail-tracker-live-edit";
const fullscreenID = "trail-tracker-fullscreen";
const author = "alex@browser.example";
const savedNote = "North footbridge needs two replacement boards.";
const parked = "Unsent: check the culvert after the next rain.";
const filename = "north-loop-survey.csv";
const survey = Buffer.from("marker,condition\nfootbridge,needs repair\n");

test.use({
  canvases: {
    [id]: { "index.html": tracker },
    [liveID]: { "index.html": tracker },
    [fullscreenID]: { "index.html": tracker },
  },
  // The fake provider's sign-in switch comes with its fixture tool server.
  // The tracker declares no tools and never calls that server.
  hubTools: { fixture: ["search"] },
  hubUploadScanner: true,
});

test("two members share tracker notes and attachments without replacing parked drafts", async ({ hub, hubPage: owner, browser }, info) => {
  const contributor = await hub.signIn(browser, "alex", { viewport: VIEWPORTS.phone });
  try {
    const home = hub.canvasURL(id);
    await owner.setViewportSize(VIEWPORTS.desktop);
    await owner.goto(home);
    const share = owner.locator("#share-dialog");
    const grantedRole = share.getByRole("combobox", { name: /^Access level for / });
    const openShare = () => owner.locator(`[data-share="${id}"]`).click();
    const closeShare = () => share.getByRole("button", { name: "Close" }).click();
    await openShare();
    await share.getByLabel("Email address").fill(author);
    await share.getByLabel("Access level", { exact: true }).selectOption("contributor");
    await share.getByRole("button", { name: "Add", exact: true }).click();
    await expect(grantedRole).toHaveValue("contributor");
    await owner.screenshot({ path: info.outputPath("tracker-contributor-grant.png") });
    const ownerFrame = await canvasFrame(owner);
    expect(await ownerFrame.evaluate(() => scrim.collections.configure("notes", { contributors: true }).catch(err => err.code))).toBe("busy");
    await expect(share).toBeVisible();
    await closeShare();
    const policy = owner.getByRole("dialog", { name: "Change contribution settings" });
    const allow = policy.getByRole("button", { name: "Allow contributions" });
    await owner.evaluate(() => {
      const dialog = document.getElementById("scrim-file-dialog");
      const observer = new MutationObserver(() => {
        if (!dialog.open) return;
        window.confirmationInitiallyDisabled = dialog.querySelectorAll("button")[1].disabled;
        observer.disconnect();
      });
      observer.observe(dialog, { attributes: true, attributeFilter: ["open"] });
    });
    const configuredCollection = ownerFrame.evaluate(() => scrim.collections.configure("notes", { contributors: true }));
    await expect(policy.getByText(/records in “notes”/)).toBeVisible();
    expect(await owner.evaluate(() => window.confirmationInitiallyDisabled)).toBe(true);
    await expect(allow).toBeEnabled();
    await owner.screenshot({ path: info.outputPath("tracker-contribution-consent.png") });
    await allow.click();
    await configuredCollection;

    const editorsOnly = ownerFrame.evaluate(() => scrim.collections.configure("maintenance-log", { contributors: false }));
    await expect(policy.getByText(/Scrim will create the collection if it doesn't exist/)).toBeVisible();
    const save = policy.getByRole("button", { name: "Save collection" });
    await expect(save).toBeEnabled();
    await owner.screenshot({ path: info.outputPath("tracker-editors-only-consent.png") });
    await save.click();
    await editorsOnly;
    await ownerFrame.evaluate(() => scrim.collections.set("maintenance-log", "created", { text: "Editors can write" }, { expectedVersion: null }));

    const configuredUploads = ownerFrame.evaluate(() => scrim.uploads.configure({ contributors: true }));
    await allow.click();
    expect(await configuredUploads).toEqual({ contributors: true });
    expect(await ownerFrame.evaluate(async () => {
      const { collections, uploads } = scrim;
      const inventory = await uploads.list();
      return [await collections.available(), await uploads.available(), inventory.scanner_ready];
    })).toEqual([true, true, true]);
    await waitForLiveStream(owner);
    await ownerFrame.evaluate(async () => {
      window.unrelatedCollectionRefreshes = 0;
      scrim.collections.subscribe("maintenance:history", () => window.unrelatedCollectionRefreshes++);
      // Order the subscribe message before the contributor can write.
      await scrim.collections.list("notes", { limit: 1 });
    });
    const ownerView = owner.frameLocator("#canvas-frame");
    await ownerView.getByRole("textbox", { name: "Draft note" }).fill(parked);
    await contributor.goto(home);
    const member = contributor.frameLocator("#canvas-frame");
    await member.getByText("No shared notes yet.").waitFor();
    await member.getByRole("textbox", { name: "Draft note" }).fill(savedNote);
    await member.getByRole("button", { name: "Post note" }).click();
    await expect(ownerView.getByText(savedNote, { exact: true })).toBeVisible();
    expect(await ownerFrame.evaluate(() => window.unrelatedCollectionRefreshes)).toBe(0);
    await expect(ownerView.getByRole("textbox", { name: "Draft note" })).toHaveValue(parked);

    await ownerFrame.evaluate(async () => {
      window.sharedRefreshes = 0;
      const shared = await scrim.use("storage.shared");
      shared.subscribe(() => window.sharedRefreshes++);
      await shared.set("status", "in progress");
    });
    await expect.poll(() => ownerFrame.evaluate(() => window.sharedRefreshes)).toBe(1);
    expect(await ownerFrame.evaluate(() => window.unrelatedCollectionRefreshes)).toBe(0);

    await member.getByRole("button", { name: "Share a file" }).click();
    const picker = contributor.getByRole("dialog", { name: /^Share a file with / });
    await expect(picker.getByText(/Signed-in members of this canvas can download/)).toBeVisible();
    await picker.getByLabel("Choose a file to share").setInputFiles({ name: filename, mimeType: "text/csv", buffer: survey });
    const send = picker.getByRole("button", { name: "Upload and share" });
    await expect(send).toBeEnabled();
    await contributor.screenshot({ path: info.outputPath("tracker-upload-consent.png") });
    await send.click();
    await expect(member.getByLabel("Upload status")).toHaveText(`${filename} shared`);
    await expect(ownerView.getByRole("button", { name: filename })).toBeVisible();
    await expect(ownerView.getByRole("textbox", { name: "Draft note" })).toHaveValue(parked);
    await owner.screenshot({ path: info.outputPath("tracker-live-with-draft.png") });

    const download = owner.getByRole("dialog", { name: "Download a shared file" });
    expect(await ownerFrame.evaluate(() => scrim.uploads.open("0".repeat(32)).catch(err => err.code))).toBe("upload_not_found");
    await expect(download).toBeHidden();
    await ownerView.getByRole("button", { name: filename }).click();
    await expect(download.getByText(`${filename} (${survey.byteLength} bytes).`, { exact: true })).toBeVisible();
    const downloadLink = download.getByRole("link", { name: "Download file" });
    await expect(downloadLink).toHaveAttribute("href", /\/uploads\/[a-f0-9]{32}$/);
    await owner.screenshot({ path: info.outputPath("tracker-download-consent.png") });
    await download.getByRole("button", { name: "Cancel" }).click();
    await expect(download).toBeHidden();

    // Withdraw write access without withdrawing the shared view.
    await openShare();
    await grantedRole.selectOption("viewer");
    await expect(grantedRole).toBeEnabled(); // The disabled row is replaced after the grant is saved.
    await expect(grantedRole).toHaveValue("viewer");
    await closeShare();
    const refused = member.getByRole("textbox", { name: "Draft note" });
    await refused.fill("Draft after contribution access was withdrawn");
    await member.getByRole("button", { name: "Post note" }).click();
    await expect(member.getByLabel("Note status")).toHaveText("forbidden");
    await expect(refused).toHaveValue("Draft after contribution access was withdrawn");
    await expect(member.getByText(savedNote, { exact: true })).toBeVisible();
    await expect(member.getByRole("button", { name: filename })).toBeVisible();
    await expect(ownerView.getByRole("textbox", { name: "Draft note" })).toHaveValue(parked);
  } finally {
    await contributor.context().close();
  }
});

test("permission confirmation exits canvas fullscreen before accepting input", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL(fullscreenID));
  const frame = await canvasFrame(page);
  await frame.evaluate(() => {
    const fullscreen = document.createElement("button");
    fullscreen.textContent = "Enter fullscreen";
    fullscreen.onclick = () => document.documentElement.requestFullscreen();
    document.body.append(fullscreen);
  });
  await frame.getByRole("button", { name: "Enter fullscreen" }).click();
  await expect.poll(() => page.evaluate(() => document.fullscreenElement?.id)).toBe("canvas-frame");
  const request = frame.evaluate(() => scrim.uploads.configure({ contributors: true }).catch(err => err.code));
  const dialog = page.getByRole("dialog", { name: "Change contribution settings" });
  await expect(dialog).toBeVisible();
  expect(await page.evaluate(() => document.fullscreenElement === null)).toBe(true);
  await page.keyboard.press("Escape");
  expect(await request).toBe("aborted");
  expect(await frame.evaluate(async () => (await scrim.uploads.list()).contributors)).toBe(false);
  expect(await frame.evaluate(() => scrim.uploads.upload().catch(err => err.code))).toBe("busy");
  await expect(page.getByRole("dialog")).toBeHidden();
});

test("the canvas receives readable error codes when attachment details cannot load", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL(fullscreenID));
  const frame = await canvasFrame(page);
  const url = /\/uploads\/0{32}\?details=1$/;
  const link = page.getByRole("dialog", { name: "Download a shared file" });
  const open = () => frame.evaluate(() => scrim.uploads.open("0".repeat(32)).catch(err => err.code));

  await page.route(url, route => route.abort(), { times: 1 });
  expect(await open()).toBe("unavailable");

  // Leave the request paused so the browser's real deadline aborts the fetch.
  await page.route(url, () => {}, { times: 1 });
  expect(await open()).toBe("timeout");
  await expect(link).toBeHidden();
});

test("an open upload survives a live edit and closing the system picker", async ({ hub, hubPage: page }) => {
  await page.goto(hub.canvasURL(liveID));
  await waitForLiveStream(page);
  const frame = page.frameLocator("#canvas-frame");
  await frame.getByRole("button", { name: "Share a file" }).click();
  const picker = page.getByRole("dialog", { name: /^Share a file with / });
  const input = picker.getByLabel("Choose a file to share");
  // The native OS picker is outside Playwright. Exercise its bubbling event on the real input.
  await input.dispatchEvent("cancel", { bubbles: true });
  await expect(picker).toBeVisible();
  await input.setInputFiles({ name: filename, mimeType: "text/csv", buffer: Buffer.from("marker,condition\nbridge,clear\n") });

  await page.evaluate(() => {
    window.receivedCanvasEdit = false;
    window.addEventListener("scrim-content-change", () => { window.receivedCanvasEdit = true; }, { once: true });
  });
  hub.writeFile(liveID, "index.html", tracker.replace("Trail maintenance tracker</h1>", "Updated trail tracker</h1>"));
  await expect.poll(() => page.evaluate(() => window.receivedCanvasEdit)).toBe(true);
  await expect(picker).toBeVisible();
  await expect(frame.getByRole("heading", { name: "Trail maintenance tracker" })).toBeVisible();
  await picker.getByRole("button", { name: "Upload and share" }).click();
  await expect(picker).toBeHidden();
  await expect(frame.getByRole("heading", { name: "Updated trail tracker" })).toBeVisible();
  await expect(frame.getByRole("button", { name: filename })).toBeVisible();

  const reloaded = await canvasFrame(page);
  const pending = reloaded.evaluate(() => scrim.collections.configure("notes", { contributors: true }).catch(err => err.code));
  const policy = page.getByRole("dialog", { name: "Change contribution settings" });
  await policy.getByRole("button", { name: "Cancel", exact: true }).click();
  expect(await pending).toBe("aborted");
  expect(await reloaded.evaluate(() => scrim.collections.list("notes").catch(err => err.code))).toBe("collection_not_found");
  expect(await reloaded.evaluate(() => scrim.collections.configure("notes", { contributors: true }).catch(err => err.code))).toBe("busy");
  await expect(policy).toBeHidden();
});
