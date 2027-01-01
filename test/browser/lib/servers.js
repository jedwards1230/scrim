// Starts and stops the real servers the specs drive: a local daemon, an OIDC
// hub with a fake IdP, and a proxy that can answer 502 in front of either.
//
// Isolation (AGENTS.md, Test Isolation): every server gets its own temp data
// dir and port, and an environment built from scratch, so nothing here can
// reach a developer's ~/.scrim, stored login, or daemon on 7777.
import { execFile, spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, utimesSync, writeFileSync } from "node:fs";
import http from "node:http";
import net from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { promisify } from "node:util";

const PERSON = "person@browser.example";
const ADMIN_TOKEN = "browser-test-admin";
const TOOL_CLIENT_SECRET = "tool-client:secret%/+"; // as internal/toolconn/toolconntest has it

// Ports come from 10000-19999: above 7777/7788, below scripts/e2e.sh's block
// and below the ephemeral range, so a client socket can't take a server's port
// while it restarts. Each run gets a block of 400 by its pid, and each of its
// (at most 4) concurrent workers its own 100 of those.
const workerIndex = Number(process.env.TEST_PARALLEL_INDEX);
let nextPort = 10000 + (process.ppid % 25) * 400 + (workerIndex % 4) * 100;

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

const binary = (name) => path.join(process.env.SCRIM_BROWSER_BIN_DIR, name);

const environment = (home) => ({
  PATH: process.env.PATH,
  HOME: home,
  XDG_CONFIG_HOME: path.join(home, "xdg"),
  SCRIM_CREDENTIALS_FILE: path.join(home, "credentials.json"),
});

// Children still running, killed if the worker dies before its teardown.
const running = new Set();
process.on("exit", () => running.forEach((child) => child.kill("SIGKILL")));

class Process {
  constructor(name, args, home, env = {}) {
    this.name = name;
    this.output = "";
    this.child = spawn(binary(name), args, {
      cwd: home,
      stdio: ["ignore", "pipe", "pipe"],
      env: { ...environment(home), ...env },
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
  // canvases maps an id to its files ({name: content}). They are on disk before
  // the server starts: writing them later would trigger a live reload that
  // could replace the frame under a test.
  constructor(canvases) {
    this.root = mkdtempSync(path.join(tmpdir(), "scrim-browser-"));
    this.dataDir = path.join(this.root, "data");
    this.canvases = canvases;
    for (const [id, files] of Object.entries(canvases)) {
      mkdirSync(path.join(this.dataDir, "canvases", id), { recursive: true });
      for (const [name, content] of Object.entries(files)) this.writeFile(id, name, content);
    }
  }

  writeFile(id, name, content) {
    const file = path.join(this.dataDir, "canvases", id, name);
    mkdirSync(path.dirname(file), { recursive: true });
    writeFileSync(file, content);
  }

  // age makes a canvas look last changed at this time.
  age(id, when) {
    const dir = path.join(this.dataDir, "canvases", id);
    for (const name of readdirSync(dir)) utimesSync(path.join(dir, name), when, when);
    utimesSync(dir, when, when);
  }

  // runPost runs `scrim post` on a file with this content, as a person would,
  // and waits for the live reload it causes: a page opened before that went out
  // would have its frame replaced under the test.
  async runPost(id, name, content, ...args) {
    const dir = path.join(this.root, "posted", id);
    mkdirSync(dir, { recursive: true });
    writeFileSync(path.join(dir, name), content);
    await this.runCLI(["post", path.join(dir, name), "--id", id, ...args]);
    await this.reloadSent(id);
  }

  // reloadSent waits for a canvas's next reload event. The server sends it 200ms
  // after a change, so none in a second means it went out before this listened.
  async reloadSent(id) {
    const resp = await fetch(`${this.url}/c/${id}/__events`, {
      headers: this.auth(),
      signal: AbortSignal.timeout(1000),
    });
    if (!resp.ok) throw new Error(`events of ${id}: HTTP ${resp.status}`);
    try {
      for await (const chunk of resp.body) {
        if (Buffer.from(chunk).includes("event: reload")) return;
      }
    } catch (err) {
      if (err.name !== "TimeoutError") throw err;
    }
  }

  // runCLI runs scrim to its end, with input on its stdin.
  async runCLI(args, input = "") {
    const options = { cwd: this.root, env: environment(this.root), timeout: 20_000 };
    const done = promisify(execFile)(binary("scrim"), args, options);
    done.child.stdin.end(input);
    await done;
  }

  async stop() {
    await this.mcp?.stop();
    await this.proxy?.stop();
    await this.scrim?.stop();
    await this.idp?.stop();
    rmSync(this.root, { recursive: true, force: true });
  }
}

export class LocalDaemon extends Server {
  async start() {
    this.port = await freePort();
    this.url = `http://127.0.0.1:${this.port}`;
    this.scrim = new Process(
      "scrim",
      ["serve", "--dir", this.dataDir, "--port", String(this.port), "--no-mdns", "--idle-timeout", "0"],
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

  // post makes or updates a canvas from one file.
  post(id, name, content) {
    return this.runPost(id, name, content, "--dir", this.dataDir, "--port", String(this.port));
  }

  auth() {
    return { Cookie: `scrim_token=${this.token}` };
  }

  // The URL a person is handed: it carries the token, which the daemon swaps
  // for a cookie.
  canvasURL(id) {
    return `${this.url}/c/${id}/?t=${this.token}`;
  }
}

export class Hub extends Server {
  // tools lists the remote MCP servers people can connect to here, as
  // {name: [tools]}, or {name: "all"} to offer whatever is there, including
  // "write", which isn't read-only. They are all the fake provider's one server, which has the
  // read-only tools of the first. With proxied, hub.proxy stands in front and
  // knows every request. authors are the trusted page authors besides the person.
  async start(browser, roles = {}, tools = {}, proxied = false, authors = []) {
    const idpPort = await freePort();
    const [readOnly] = Object.values(tools);
    this.idp = new Process(
      "fakeidp",
      [
        ...["--addr", `127.0.0.1:${idpPort}`, "--subject", "browser-person", "--email", PERSON, "--email-verified"],
        ...(readOnly ? ["--tools", readOnly.join()] : []),
      ],
      this.root,
    );
    const issuer = await this.idp.waitUntil(() => this.idp.output.match(/^http\S+$/m)?.[0]);

    this.port = await freePort();
    this.url = `http://127.0.0.1:${this.port}`;
    if (proxied) {
      this.proxy = new FlakyProxy(this.url);
      await this.proxy.start();
      this.url = this.proxy.url;
    }
    this.args = [
      "hub",
      ...["--data", this.dataDir, "--host", "127.0.0.1", "--port", String(this.port)],
      ...["--push-token", ADMIN_TOKEN],
      ...["--oidc-issuer", issuer, "--oidc-client-id", "scrim-hub-test"],
      ...["--oidc-client-secret", "test-client-secret"],
      ...["--oidc-redirect-url", `${this.url}/auth/callback`, "--oidc-secure-cookies=false"],
      // Fixed, so a sign-in survives a restart as it does on a real hub.
      ...["--oidc-session-secret", "browser-test-session-secret-0123456789"],
      ...(readOnly ? await this.toolArgs(tools, ["person", ...authors]) : []),
    ];
    await this.run();

    // Sign in through the browser once; specs reuse the resulting cookies.
    const context = await browser.newContext();
    const page = await context.newPage();
    await page.goto(this.url);
    await page.locator("#account-btn").waitFor();
    this.storageState = await context.storageState();
    await context.close();
    for (const id of Object.keys(this.canvases)) {
      if (Object.hasOwn(roles, id)) await this.grantPerson(id, roles[id]);
      else await this.giveToPerson(id);
    }
    // Nobody is known to have written a file put on the hub's disk. With tools
    // that matters, so the person pushes theirs again.
    const pushed = readOnly ? Object.keys(this.canvases).filter((id) => !Object.hasOwn(roles, id)) : [];
    if (pushed.length) await this.login(browser);
    await Promise.all(pushed.map((id) => this.push(id, this.canvases[id])));
  }

  async toolArgs(tools, authors) {
    const [, url, issuer, control] = await this.idp.waitUntil(() => this.idp.output.match(/^tools (\S+) (\S+) (\S+)$/m));
    this.control = control;
    const write = (name, content) => {
      writeFileSync(path.join(this.root, name), content);
      return path.join(this.root, name);
    };
    const client = { issuer, client_id: "scrim-tools", client_secret_file: write("client-secret", TOOL_CLIENT_SECRET) };
    const servers = Object.entries(tools).map(([name, tools]) => ({ name, url, ...(tools === "all" ? { discover_tools: true } : { tools }), ...client }));
    return [
      ...["--tool-servers-file", write("tool-servers.json", JSON.stringify({ servers, allow_personal_servers: true }))],
      ...["--tool-secret-file", write("tool-secret", "browser-test-tool-secret-0123456789")],
      ...["--tool-page-authors", authors.map((name) => `${name}@browser.example`).join()],
    ];
  }

  // toolServer says who signs in next, at the hub and at the tool servers, and
  // whether those answer. It needs a hub with tool servers.
  async toolServer({ name = "person", down = false } = {}) {
    const [subject, email] = [name === "person" ? "browser-person" : name, `${name}@browser.example`];
    const body = JSON.stringify({ subject, email, name: name === "person" ? "" : name, down });
    const resp = await fetch(this.control, { method: "POST", body });
    if (!resp.ok) throw new Error(`tool server: HTTP ${resp.status}`);
  }

  // signIn returns a page of a browser that this person is signed in with.
  async signIn(browser, name, options = {}) {
    await this.toolServer({ name });
    const page = await (await browser.newContext(options)).newPage();
    await page.goto(this.url);
    await page.locator("#account-btn").waitFor();
    return page;
  }

  // This scanner is only for approved fixture files, not malware detection.
  enableFixtureScanner() {
    const executable = path.join(this.root, "fixture-scanner");
    writeFileSync(executable, "#!/bin/sh\n[ -f \"$1\" ]\n", { mode: 0o700 });
    this.env = { ...this.env, SCRIM_HUB_UPLOAD_SCANNER: executable };
  }

  async run() {
    this.scrim = new Process("scrim", this.args, this.root, this.env);
    await this.scrim.waitUntil(() => responds(`${this.url}/readyz`));
  }

  // restart stops the hub, runs whileDown, and starts it again on the same
  // port and data dir.
  async restart(whileDown = () => {}) {
    await this.scrim.stop();
    whileDown();
    await this.run();
  }

  auth() {
    return { Authorization: `Bearer ${ADMIN_TOKEN}` };
  }

  // Exercise the same grant/transfer routes an operator would use.
  async grantPerson(id, role) {
    await this.adminPost(id, "grants", { kind: "user", target: PERSON, role });
  }

  async giveToPerson(id) {
    await this.adminPost(id, "transfer", { to: PERSON, from: "admin" });
  }

  async adminPost(id, action, body) {
    const resp = await fetch(`${this.url}/api/canvases/${id}/${action}`, {
      method: "POST",
      headers: { ...this.auth(), "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (!resp.ok) throw new Error(`${action} for ${id}: HTTP ${resp.status} ${await resp.text()}`);
  }

  // mintToken creates a device on the Devices page and returns its token.
  async mintToken(page, name) {
    await page.goto(`${this.url}/tokens`);
    await page.locator("#mint-name").fill(name);
    await page.getByRole("button", { name: "Sign in again & create" }).click();
    return page.locator("#secret-value").inputValue();
  }

  // login signs this machine's CLI in as the person.
  async login(browser) {
    const context = await browser.newContext({ storageState: this.storageState });
    const token = await this.mintToken(await context.newPage(), "posting CLI");
    await context.close();
    await this.runCLI(["login", "--hub", this.url, "--token-stdin"], token);
  }

  // startMCP serves the MCP tools for this hub as the owner of the device token.
  async startMCP(token) {
    const port = await freePort();
    const url = `http://127.0.0.1:${port}`;
    this.mcp = new Process("scrim", ["mcp", "--hub", this.url, "--http", `127.0.0.1:${port}`], this.root, { SCRIM_PUSH_TOKEN: token });
    await this.mcp.waitUntil(() => responds(`${url}/healthz`));
    this.mcpURL = `${url}/mcp`;
    this.deviceToken = token;
  }

  // startLogin runs `scrim login` on a machine of its own and returns the
  // process and the URL it asks the person to open.
  async startLogin(name) {
    const home = mkdtempSync(path.join(this.root, "machine-"));
    const cli = new Process("scrim", ["login", "--hub", this.url, "--name", name, "--no-browser"], home);
    const url = await cli.waitUntil(() => cli.output.match(/^\s+(http\S+\/cli\/login\?\S+)$/m)?.[1]);
    return { cli, url };
  }

  // post makes or updates a canvas from one file, as the person login signed in.
  post(id, name, content) {
    return this.runPost(id, name, content, "--to", this.url);
  }

  // push replaces a canvas with these files ({name: content}), as that person.
  async push(id, files) {
    const dir = mkdtempSync(path.join(this.root, "pushed-"));
    for (const [name, content] of Object.entries(files)) {
      const file = path.join(dir, "canvases", id, name);
      mkdirSync(path.dirname(file), { recursive: true });
      writeFileSync(file, content);
    }
    await this.runCLI(["push", id, "--to", this.url, "--dir", dir]);
    await this.reloadSent(id);
  }

  canvasURL(id) {
    return `${this.url}/c/${id}/`;
  }
}

// Collector is an OpenTelemetry collector that keeps what it is sent. finish()
// stops the hub, which sends the last of it, and returns everything.
export class Collector {
  metrics = [];
  spans = [];

  async start() {
    const port = await freePort();
    this.server = http.createServer(async (req, res) => {
      let body = "";
      for await (const chunk of req) body += chunk;
      const { resourceMetrics = [], resourceSpans = [] } = JSON.parse(body);
      for (const { scopeMetrics } of resourceMetrics) this.metrics = scopeMetrics[0].metrics;
      for (const { resource, scopeSpans } of resourceSpans) {
        const from = attributes(resource)["service.name"];
        this.spans.push(...scopeSpans[0].spans.map((span) => ({ ...span, from, attributes: attributes(span) })));
      }
      res.end();
    });
    await new Promise((resolve) => this.server.listen(port, "127.0.0.1", resolve));
    this.url = `http://127.0.0.1:${port}`;
  }

  async finish(hub) {
    await hub.scrim.stop();
    const series = (name) =>
      this.metrics
        .filter((m) => m.name === name)
        .flatMap(({ sum, histogram }) => (sum ?? histogram).dataPoints)
        .filter((p) => Number(p.asDouble ?? p.count) > 0) // a new series starts with a zero
        .map((p) => ({ ...attributes(p), sum: p.asDouble ?? p.sum, count: Number(p.count) }));
    return { series, spans: this.spans };
  }

  stop() {
    this.server.closeAllConnections();
    return new Promise((resolve) => this.server.close(resolve));
  }
}

const attributes = ({ attributes = [] }) => Object.fromEntries(attributes.map(({ key, value }) => [key, value.stringValue ?? Number(value.intValue)]));

// FlakyProxy forwards to a server until fail() is called; it then drops every
// open connection and answers 502, like an ingress whose backend is restarting.
// drop() only drops them, like a browser that suspends a page in the background.
export class FlakyProxy {
  constructor(target) {
    this.target = target;
    this.failing = false;
    this.refusedStreams = 0;
    this.frameRequests = []; // the method of each request for a canvas's framed page
    this.requests = []; // the path of every request
    this.server = http.createServer((req, res) => {
      this.requests.push(req.url);
      if (this.failing) {
        if (req.url.includes("/__events")) this.refusedStreams++;
        res.writeHead(502).end("bad gateway");
        return;
      }
      if (/\/__raw\/[^/]+\/$/.test(req.url)) this.frameRequests.push(req.method);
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
    this.drop();
  }

  drop() {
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
