// Devices & access with as many tool servers as a hub may list, all connected.
// After a restart every one of them has its login renewed before it is checked.
import { expect, test } from "../lib/fixtures.js";

const names = Array.from({ length: 50 }, (_, i) => `server-${i + 1}`);
test.use({ hubTools: Object.fromEntries(names.map((name) => [name, ["search"]])) });

test("every connection is checked after a restart, a few at a time", async ({ hub, hubPage: page }) => {
  test.slow();
  const cards = page.locator("#tool-list [data-tool]");
  await page.goto(`${hub.url}/tokens`);
  await expect(cards).toHaveCount(names.length);
  for (const name of names) {
    await page.getByRole("button", { name: `Connect ${name}`, exact: true }).click();
    await expect(page.locator("#tool-connections").getByRole("status")).toHaveText(`Connected to ${name}.`);
  }

  // This page checks them too. Let it finish, or its last checks count below.
  await expect(cards.filter({ hasText: "1 read-only tool" })).toHaveCount(names.length);
  await hub.restart();
  const checks = new Set();
  let most = 0;
  const statuses = [];
  const isCheck = (request) => request.url().endsWith("/check");
  page.on("request", (request) => {
    if (isCheck(request)) most = Math.max(most, checks.add(request).size);
  });
  page.on("requestfinished", (request) => checks.delete(request));
  page.on("requestfailed", (request) => checks.delete(request));
  page.on("response", (response) => {
    if (isCheck(response.request())) statuses.push(response.status());
  });
  await page.reload();
  await expect(cards.filter({ hasText: "1 read-only tool" })).toHaveCount(names.length);
  expect(statuses).toEqual(names.map(() => 200));
  expect(most).toBeLessThanOrEqual(8); // six, and room for events that come late

  // Drawing the list again doesn't ask every server again.
  await page.getByRole("button", { name: "Disconnect server-1", exact: true }).click();
  await expect(cards.filter({ hasText: "Not connected" })).toHaveCount(1);
  await expect(cards.filter({ hasText: "1 read-only tool" })).toHaveCount(names.length - 1);
  expect(statuses).toHaveLength(names.length);
});
