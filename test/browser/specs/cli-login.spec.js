// `scrim login` through a real browser: the confirmation page's form is
// redirected to the identity provider and on to the CLI's loopback listener,
// and Chromium holds that whole chain to the page's form-action.
import { expect, test } from "../lib/fixtures.js";

for (const hubSession of [true, false]) {
  for (const idpAsks of [true, false]) {
    const who = `${hubSession ? "signed in to" : "signed out of"} the hub`;
    const idp = idpAsks ? "the provider asks first" : "the provider redirects straight back";
    test(`scrim login completes when ${who} and ${idp}`, async ({ hub, browser }) => {
      const context = await browser.newContext(hubSession ? { storageState: hub.storageState } : {});
      if (idpAsks) await context.addCookies([{ name: "fakeidp_ask", value: "1", url: hub.url }]);
      const page = await context.newPage();
      const name = `laptop ${hubSession} ${idpAsks}`;
      const { cli, url } = await hub.startLogin(name);
      try {
        await page.goto(url);
        await page.getByRole("button", { name: "Continue" }).click();
        if (idpAsks) await page.getByRole("button", { name: "Approve" }).click();
        await page.waitForURL((u) => u.origin === new URL(new URL(url).searchParams.get("redirect_uri")).origin);
        await cli.exited;
        expect(cli.output).toContain(`(device "${name}")`);
      } finally {
        await cli.stop();
        await context.close();
      }
    });
  }
}
