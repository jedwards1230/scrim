// Runs the canvas shell's shipped live-reload script against a fake
// EventSource and clock. Driven by TestShellReopensLiveReload: reads {page,
// steps} on stdin and prints the state after each step. No dependencies.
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
let reloads = 0;
class EventSource {
  constructor(url) { this.url = url; this.readyState = 0; this.on = {}; opened.push(this); }
  addEventListener(t, f) { this.on[t] = f; }
}
EventSource.CLOSED = 2;

vm.runInNewContext(script, {
  document: { body: { getAttribute: () => "/c/x/__events" } },
  EventSource,
  reloadFrame: () => { reloads++; },
  setTimeout: (f, ms) => { timers.push({ f, ms }); },
});

const states = input.steps.map((step) => {
  const es = opened[opened.length - 1];
  let waited = 0;
  switch (step) {
    case "open": es.readyState = 1; es.on.open(); break;
    case "drop": es.readyState = 0; es.on.error(); break; // the browser retries this one
    case "refused": es.readyState = 2; es.on.error(); break; // it never retries this one
    case "reload": es.on.reload(); break;
    case "wait": { const t = timers.shift(); waited = t.ms; t.f(); break; }
    default: throw new Error("unknown step " + step);
  }
  return { opened: opened.length, pending: timers.length, reloads, waited };
});
process.stdout.write(JSON.stringify(states));
