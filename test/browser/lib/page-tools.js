// What the page tools specs share: the prompts, and an outside world to leak to.
import http from "node:http";
import net from "node:net";
import { networkInterfaces } from "node:os";

import { expect } from "./fixtures.js";

export const prompt = (page) => page.locator("#tools-dialog");

// allowTools opens a canvas with tools and says yes to what it asks.
export async function allowTools(page, hub, id) {
  await page.goto(hub.canvasURL(id));
  const connect = prompt(page).getByRole("button", { name: /^Connect / });
  const allow = prompt(page).getByRole("button", { name: "Allow", exact: true });
  const settled = page.locator("#tools-toggle:not([hidden]):not([data-asks])");
  // Wait for the prompt or for loaded tools that ask nothing of this viewer.
  await expect(connect.or(allow).or(settled)).toBeVisible();
  if (await connect.isVisible()) {
    await connect.click();
    await expect(allow.or(settled)).toBeVisible();
  }
  if (await allow.isVisible()) await allow.click();
  await expect(prompt(page)).toBeHidden();
}

// Outside is an address on this machine that isn't the hub's. reached holds the
// name of everything that got there.
export class Outside {
  reached = new Set();
  servers = [];
  // A browser doesn't use a relay on a loopback address.
  host = Object.values(networkInterfaces())
    .flat()
    .find((a) => a.family === "IPv4" && !a.internal)?.address;

  async start() {
    if (!this.host) throw new Error("the leak specs need a network interface other than loopback");
    const web = http.createServer((req, res) => {
      this.reached.add(new URL(req.url, "http://x").pathname.slice(1));
      res.setHeader("Access-Control-Allow-Origin", "*");
      res.end("ok");
    });
    web.on("upgrade", (req, socket) => {
      this.reached.add(req.url.slice(1));
      socket.destroy();
    });
    this.url = `http://${this.host}:${await this.#listen(web)}`;
  }

  // relay is the port of a WebRTC relay that only notes that it was called.
  relay(name) {
    return this.#listen(
      net.createServer((socket) => {
        socket.on("error", () => {});
        socket.on("data", () => {
          this.reached.add(name);
          socket.destroy();
        });
      }),
    );
  }

  // knock is a port that notes who only opens a connection.
  knock(name) {
    return this.#listen(
      net.createServer((socket) => {
        this.reached.add(name);
        socket.destroy();
      }),
    );
  }

  async #listen(server) {
    this.servers.push(server);
    await new Promise((resolve) => server.listen(0, this.host, resolve));
    return server.address().port;
  }

  stop() {
    for (const server of this.servers) server.close();
    this.servers[0]?.closeAllConnections();
  }
}
