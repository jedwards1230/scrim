// Runs the share dialog's shipped script against a real hub, with just enough
// of a DOM to stand in for the browser. Driven by TestShareDialog*: reads
// {base, headers, page, ops} on stdin and prints the dialog's state after each
// op. No dependencies; needs Node 18+ for the global fetch.
"use strict";
const vm = require("node:vm");

class El {
  constructor(attrs) {
    this.attrs = attrs || {};
    this.children = [];
    this.listeners = {};
    this.hidden = "hidden" in this.attrs;
    this.value = this.attrs.value || "";
    this.text = "";
  }
  get textContent() { return this.text; }
  set textContent(v) { this.text = String(v); }
  set innerHTML(v) { throw new Error("the share dialog must not build HTML from strings"); }
  insertAdjacentHTML() { throw new Error("the share dialog must not build HTML from strings"); }
  getAttribute(n) { return n in this.attrs ? this.attrs[n] : null; }
  hasAttribute(n) { return n in this.attrs; }
  setAttribute(n, v) { this.attrs[n] = String(v); }
  removeAttribute(n) { delete this.attrs[n]; }
  cloneNode(deep) {
    const copy = new El({ ...this.attrs });
    copy.hidden = this.hidden;
    copy.disabled = this.disabled;
    if (deep) copy.children = this.children.map((child) => child.cloneNode(true));
    return copy;
  }
  querySelector(sel) {
    const [, value] = /^option\[value="([^"]+)"\]$/.exec(sel);
    return this.children.find((child) => child.value === value) || null;
  }
  appendChild(c) { this.children.push(c); return c; }
  replaceChildren() { this.children = []; }
  addEventListener(t, f) { this.listeners[t] = f; }
  fire(t) { if (this.listeners[t]) this.listeners[t](); }
  showModal() {}
  select() {}
}

function parse(page) {
  const els = [];
  for (const tag of page.matchAll(/<[a-z][a-z0-9]*((?:\s+[a-z0-9-]+(?:="[^"]*")?)*)\s*>/g)) {
    const attrs = {};
    for (const a of tag[1].matchAll(/([a-z0-9-]+)(?:="([^"]*)")?/g)) attrs[a[1]] = a[2] || "";
    if ("id" in attrs || "data-share" in attrs || "data-help" in attrs) els.push(new El(attrs));
  }
  return els;
}

async function main() {
  let raw = "";
  for await (const chunk of process.stdin) raw += chunk;
  const input = JSON.parse(raw);
  const els = parse(input.page);
  const byID = (id) => els.find((e) => e.attrs.id === id) || null;
  const rolePicker = input.page.match(/<select id="grant-role"[^>]*>([\s\S]*?)<\/select>/)[1];
  for (const [, value] of rolePicker.matchAll(/<option value="([^"]+)"/g)) {
    byID("grant-role").appendChild(new El({ value }));
  }

  // html/template drops comments, so find the script by its first statement.
  const marker = input.page.indexOf('var dialog = document.getElementById("share-dialog");');
  if (marker < 0) throw new Error("no share script in the page");
  const start = input.page.lastIndexOf("(function () {", marker);
  const script = input.page.slice(start, input.page.indexOf("</script>", marker));

  let pending = 0;
  let next = {}; // how the next fetch misbehaves
  const hubFetch = async (path, init) => {
    const how = next;
    next = {};
    pending++;
    try {
      const resp = await fetch(input.base + path, { method: (init && init.method) || "GET", body: init && init.body, headers: input.headers });
      const body = await resp.text();
      if (how.delay) await new Promise((r) => setTimeout(r, how.delay));
      if (how.lose) throw new TypeError("connection lost");
      return { ok: resp.ok, status: resp.status, json: async () => JSON.parse(body) };
    } finally {
      // After the script's own handlers have run.
      setTimeout(() => { pending--; }, 5);
    }
  };
  const settle = async () => {
    do await new Promise((r) => setTimeout(r, 10)); while (pending > 0);
  };

  vm.runInNewContext(script, {
    window: { location: { origin: "https://hub.test" } },
    navigator: {},
    fetch: hubFetch,
    setTimeout, clearTimeout,
    document: {
      getElementById: byID,
      createElement: () => new El(),
      querySelectorAll: (sel) => els.filter((e) => sel.match(/\[([\w-]+)\]/)[1] in e.attrs),
    },
  });

  const states = [];
  for (const op of input.ops) {
    next = { delay: op.delay, lose: op.lose };
    if (op.open) els.find((e) => e.attrs["data-share"] === op.open).fire("click");
    if (op.kind) { byID("grant-kind").value = op.kind; byID("grant-kind").fire("change"); }
    const row = (label) => byID("grant-list").children.find((li) => li.children[0].text === label);
    if (op.role) {
      const role = op.change ? row(op.change).children[1] : byID("grant-role");
      const option = role.querySelector(`option[value="${op.role}"]`);
      if (role.disabled || !option || option.hidden || option.disabled) throw new Error("cannot select unavailable access level");
      role.value = op.role;
      role.fire("change");
    }
    if (op.add) { byID("grant-target").value = op.target || ""; byID("grant-add").fire("click"); }
    if (op.revoke) row(op.revoke).children.at(-1).fire("click");
    if (!op.nowait) await settle();
    const allowsContribution = (picker) => {
      const option = picker.querySelector('option[value="contributor"]');
      return !picker.disabled && !!option && !option.hidden && !option.disabled;
    };
    states.push({
      summary: byID("share-summary").text,
      busy: byID("share-summary").getAttribute("aria-busy") === "true",
      error: byID("share-error").hidden ? "" : byID("share-error").text,
      rows: byID("grant-section").hidden ? [] : byID("grant-list").children.map((li) => li.children[0].text),
      roles: byID("grant-list").children.map((li) => li.children[1].value || li.children[1].text),
      role_disabled: byID("grant-role").disabled,
      offer_contributor: allowsContribution(byID("grant-role")),
      contributor_rows: byID("grant-list").children
        .filter((li) => allowsContribution(li.children[1]))
        .map((li) => li.children[0].text),
      help: els.filter((e) => "data-help" in e.attrs && !e.hidden).map((e) => e.attrs["data-help"]),
      target_hidden: byID("grant-target").hidden,
      link: byID("link-output").hidden ? "" : byID("link-url").value,
    });
  }
  process.stdout.write(JSON.stringify(states));
}

main().catch((e) => { console.error(e); process.exit(1); });
