// Runs the canvas shell's shipped live-reload script against a fake
// EventSource, clock and network. Driven by the TestShell... tests in
// shell_events_test.go: reads {page, steps} on stdin and prints the state after
// each step. No dependencies.
"use strict";
const vm = require("node:vm");

const input = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
const marker = input.page.indexOf('getAttribute("data-events-url")');
if (marker < 0) throw new Error("no live-reload script in the page");
const end = "})();";
const script = input.page.slice(
  input.page.lastIndexOf("(function () {", marker),
  input.page.indexOf(end, marker) + end.length,
);

const opened = [];
const timers = [];
const checks = []; // every frame check: { url, method, answer }
let nextTimer = 1;
let reloads = 0;
class EventSource {
  constructor(url) { this.url = url; this.readyState = 0; this.on = {}; opened.push(this); }
  addEventListener(t, f) { this.on[t] = f; }
}
EventSource.CLOSED = 2;

vm.runInNewContext(script, {
  // The page was rendered while the canvas's state was "A".
  document: { body: { getAttribute: (name) => ({ "data-events-url": "/c/x/__events", "data-events-state": "A" })[name] ?? null } },
  frame: { src: "/c/x/__raw/TOKEN/" },
  EventSource,
  fetch: (url, init) => new Promise((resolve, reject) => {
    checks.push({ url, method: init.method, answer: (status) => (status ? resolve({ status, ok: status < 300 }) : reject(new TypeError("no network"))) });
  }),
  reloadFrame: () => { reloads++; },
  setTimeout: (f, ms) => { timers.push({ f, ms, id: nextTimer }); return nextTimer++; },
  clearTimeout: (id) => { const i = timers.findIndex((t) => t.id === id); if (i >= 0) timers.splice(i, 1); },
});

const settle = () => new Promise((resolve) => setImmediate(resolve));

async function run(step) {
  const es = opened[opened.length - 1];
  const [name, value] = step.split(":");
  let waited = 0;
  switch (name) {
    case "open": es.readyState = 1; es.on.open(); break;
    case "drop": es.readyState = 0; es.on.error(); break; // the browser retries this one
    case "refused": es.readyState = 2; es.on.error(); break; // it never retries this one
    case "reload": es.on.reload(); break;
    case "state": es.on.state?.({ data: value }); break; // a script that ignores it is a script that fails its test
    case "answer": checks[checks.length - 1]?.answer(Number(value)); break; // 0: no answer at all
    case "answer-first": checks[0]?.answer(Number(value)); break;
    case "wait": { const t = timers.shift(); waited = t.ms; t.f(); break; }
    default: throw new Error("unknown step " + step);
  }
  await settle();
  return { opened: opened.length, pending: timers.length, reloads, waited, checks: checks.map((c) => c.method + " " + c.url) };
}

(async () => {
  const states = [];
  for (const step of input.steps) states.push(await run(step));
  process.stdout.write(JSON.stringify(states));
})();
