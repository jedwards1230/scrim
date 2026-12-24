// Starts and stops the real servers the specs drive: a local daemon, an OIDC
// hub with a fake IdP, and a proxy that can answer 502 in front of either.
//
// Isolation (AGENTS.md, Test Isolation): every server gets its own temp data
// dir and port, and an environment built from scratch, so nothing here can
// reach a developer's ~/.scrim, stored login, or daemon on 7777.
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import net from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";

const PERSON = "person@browser.example";
const ADMIN_TOKEN = "browser-test-admin";

// Matches the server's file watcher: a reload goes out this long after the
// last write.
const WATCH_DEBOUNCE_MS = 200;

// Ports come from 10000-19999: above 7777/7788, below scripts/e2e.sh's block
// and below the ephemeral range, so a client socket can't take a server's port
// while it restarts. The pid gives each worker its own block of 100.
let nextPort = 10000 + (process.pid % 100) * 100;

async function freePort() {
  for (let tries = 0; tries < 100; tries++) {
    const port = nextPort++;
    const free = await new Promise((resolve) => {
      const probe = net.createServer();
      probe.once("error", () => resolve(false));
      probe.listen(port, "127.0.0.1", () => probe.close(() => resolve(true)));
    });
    if (free) return port;
  }
  throw new Error("no free port in this worker's block");
}

async function waitFor(what, check, timeoutMs = 10_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const result = await check();
    if (result) return result;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
}

const responds = (url) =>
  fetch(url).then(
    (resp) => resp.ok,
    () => false,
  );

// Children still running, killed if the worker dies before its teardown.
const running = new Set();
process.on("exit", () => running.forEach((child) => child.kill("SIGKILL")));

class Process {
  constructor(name, args, home) {
    this.name = name;
    this.output = "";
    this.child = spawn(path.join(process.env.SCRIM_BROWSER_BIN_DIR, name), args, {
      cwd: home,
      stdio: ["ignore", "pipe", "pipe"],
      env: {
        PATH: process.env.PATH,
        HOME: home,
        XDG_CONFIG_HOME: path.join(home, "xdg"),
        SCRIM_CREDENTIALS_FILE: path.join(home, "credentials.json"),
      },
    });
    running.add(this.child);
    for (const stream of [this.child.stdout, this.child.stderr]) {
      stream.on("data", (chunk) => (this.output += chunk));
    }
    this.exited = new Promise((resolve) => {
      this.child.once("error", (err) => {
        this.output += err;
        resolve();
      });
      this.child.once("exit", resolve);
    }).then(() => {
      this.gone = true;
      running.delete(this.child);
    });
  }

  waitUntil(check) {
    return waitFor(`${this.name} to start`, () => {
      if (this.gone) throw new Error(`${this.name} exited early:\n${this.output}`);
      return check();
    }).catch((err) => {
      throw new Error(`${err.message}\n${this.output}`);
    });
  }

  async stop() {
    this.child.kill("SIGTERM");
    const force = setTimeout(() => this.child.kill("SIGKILL"), 10_000);
    await this.exited;
    clearTimeout(force);
  }
}

class Server {
  constructor() {
    this.root = mkdtempSync(path.join(tmpdir(), "scrim-browser-"));
    this.dataDir = path.join(this.root, "data");
  }

  writeFile(id, name, content) {
    const dir = path.join(this.dataDir, "canvases", id);
    mkdirSync(dir, { recursive: true });
    writeFileSync(path.join(dir, name), content);
  }

  // settle returns once the server has announced everything written to the
  // canvas so far. Without it, the reload for a canvas's own creation arrives
  // about 200ms after a test opens it and replaces the frame under the test.
  async settle(id) {
    const abort = new AbortController();
    const timer = setTimeout(() => abort.abort(new Error(`no reload event for ${id}`)), 10_000);
    try {
      const stream = await fetch(`${this.url}/c/${id}/__events`, { headers: this.headers, signal: abort.signal });
      if (!stream.ok) throw new Error(`event stream for ${id}: HTTP ${stream.status}`);
      // The first event may already have gone out, so cause one to wait for.
      const written = Date.now();
      this.writeFile(id, "settled.txt", "settled");
      const decoder = new TextDecoder();
      for await (const chunk of stream.body) {
        // A sooner event was for the earlier writes; this one's is still due.
        if (decoder.decode(chunk).includes("event: reload") && Date.now() - written >= WATCH_DEBOUNCE_MS) return;
      }
      throw new Error(`event stream for ${id} ended early`);
    } finally {
      clearTimeout(timer);
      abort.abort();
    }
  }

  async stop() {
    await this.scrim?.stop();
    await this.idp?.stop();
    rmSync(this.root, { recursive: true, force: true });
  }
}

export class LocalDaemon extends Server {
  async start() {
    const port = await freePort();
    this.url = `http://127.0.0.1:${port}`;
    this.scrim = new Process(
      "scrim",
      ["serve", "--dir", this.dataDir, "--port", String(port), "--no-mdns", "--idle-timeout", "0"],
      this.root,
    );
    await this.scrim.waitUntil(async () => {
      try {
        this.token = JSON.parse(readFileSync(path.join(this.dataDir, "daemon.json"), "utf8")).token;
      } catch {
        return false;
      }
      return responds(`${this.url}/api/status?t=${this.token}`);
    });
  }

  async addCanvas(id, files) {
    for (const [name, content] of Object.entries(files)) this.writeFile(id, name, content);
    await this.settle(id);
  }

  get headers() {
    return { Cookie: `scrim_token=${this.token}` };
  }

  // The URL a person is handed: it carries the token, which the daemon swaps
  // for a cookie.
  canvasURL(id) {
    return `${this.url}/c/${id}/?t=${this.token}`;
  }
}

export class Hub extends Server {
  async start(browser) {
    const idpPort = await freePort();
    this.idp = new Process(
      "fakeidp",
      ["--addr", `127.0.0.1:${idpPort}`, "--subject", "browser-person", "--email", PERSON, "--email-verified"],
      this.root,
    );
    const issuer = await this.idp.waitUntil(() => this.idp.output.match(/^http\S+$/m)?.[0]);

    this.port = await freePort();
    this.url = `http://127.0.0.1:${this.port}`;
    this.args = [
      "hub",
      ...["--data", this.dataDir, "--host", "127.0.0.1", "--port", String(this.port)],
      ...["--push-token", ADMIN_TOKEN],
      ...["--oidc-issuer", issuer, "--oidc-client-id", "scrim-hub-test"],
      ...["--oidc-client-secret", "test-client-secret"],
      ...["--oidc-redirect-url", `${this.url}/auth/callback`, "--oidc-secure-cookies=false"],
      // Fixed, so a sign-in survives a restart as it does on a real hub.
      ...["--oidc-session-secret", "browser-test-session-secret-0123456789"],
    ];
    await this.run();

    // Sign in through the browser once; specs reuse the resulting cookies.
    const context = await browser.newContext();
    const page = await context.newPage();
    await page.goto(this.url);
    await page.locator("#account-btn").waitFor();
    this.storageState = await context.storageState();
    await context.close();
  }

  async run() {
    this.scrim = new Process("scrim", this.args, this.root);
    await this.scrim.waitUntil(() => responds(`${this.url}/readyz`));
  }

  // restart stops the hub, runs whileDown, and starts it again on the same
  // port and data dir.
  async restart(whileDown = () => {}) {
    await this.scrim.stop();
    whileDown();
    await this.run();
  }

  // The canvas is handed to the signed-in person, who can't see one they
  // don't own.
  async addCanvas(id, files) {
    for (const [name, content] of Object.entries(files)) this.writeFile(id, name, content);
    const resp = await fetch(`${this.url}/api/canvases/${id}/transfer`, {
      method: "POST",
      headers: { ...this.headers, "Content-Type": "application/json" },
      body: JSON.stringify({ to: PERSON, from: "admin" }),
    });
    if (!resp.ok) throw new Error(`transfer of ${id}: HTTP ${resp.status} ${await resp.text()}`);
    await this.settle(id);
  }

  get headers() {
    return { Authorization: `Bearer ${ADMIN_TOKEN}` };
  }

  canvasURL(id) {
    return `${this.url}/c/${id}/`;
  }
}

// FlakyProxy forwards to a server until fail() is called; it then drops every
// open connection and answers 502, like an ingress whose backend is restarting.
export class FlakyProxy {
  constructor(target) {
    this.target = target;
    this.failing = false;
    this.refusedStreams = 0;
    this.server = http.createServer((req, res) => {
      if (this.failing) {
        if (req.url.includes("/__events")) this.refusedStreams++;
        res.writeHead(502).end("bad gateway");
        return;
      }
      const upstream = http.request(
        this.target + req.url,
        { method: req.method, headers: req.headers, agent: false },
        (reply) => {
          res.writeHead(reply.statusCode, reply.headers);
          res.flushHeaders();
          reply.on("error", () => res.destroy());
          reply.pipe(res);
        },
      );
      upstream.on("error", () => res.destroy());
      res.on("close", () => upstream.destroy());
      req.pipe(upstream);
    });
  }

  async start() {
    const port = await freePort();
    await new Promise((resolve) => this.server.listen(port, "127.0.0.1", resolve));
    this.url = `http://127.0.0.1:${port}`;
  }

  fail() {
    this.failing = true;
    this.server.closeAllConnections();
  }

  recover() {
    this.failing = false;
  }

  async stop() {
    this.server.closeAllConnections();
    await new Promise((resolve) => this.server.close(resolve));
  }
}
