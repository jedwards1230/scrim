(function (log, opts) {
  // localStorage for a canvas framed by a hub's shell. The frame runs on an
  // opaque origin, where the browser's own localStorage throws, so this stands
  // in for it. The hub serves this script, with the viewer's saved items as
  // log, ahead of every script of the page (see handlers_local.go).
  //
  // Reads and writes are synchronous against a copy in this page. Each change
  // is posted to the shell, which saves it with the viewer's session. Someone
  // with nowhere to save to (opts.persist false) keeps their items until they
  // close or reload the tab.
  //
  // Navigating inside the frame right after a write would load the next page
  // before the save lands. So what isn't saved yet also travels in window.name,
  // which outlives the document, and is applied on top of the hub's copy.
  var items = new Map(), used = 0, order = null;

  function put(k, v) {
    var old = items.get(k);
    var next = used + v.length + (old === undefined ? k.length : -old.length);
    if (next > opts.maxChars || (old === undefined && items.size >= opts.maxKeys)) {
      throw new DOMException("localStorage is full: " + JSON.stringify(k.slice(0, 80)) + " was not stored", "QuotaExceededError");
    }
    if (old === undefined) order = null;
    items.set(k, v);
    used = next;
  }
  function drop(k) {
    var old = items.get(k);
    if (old === undefined) return false;
    items.delete(k);
    used -= k.length + old.length;
    order = null;
    return true;
  }
  function wipe() {
    items.clear();
    used = 0;
    order = null;
  }
  function names() { return order || (order = Array.from(items.keys())); }

  // Changes the hub has not confirmed: the newest per key ([value or null when
  // removed, number]), and the number of the last clear().
  var unsaved = new Map(), cleared = 0, seq = 0;
  var gen = Math.random().toString(36).slice(2);
  // Changes not yet posted to the shell.
  var fresh = new Map(), freshClear = false, queued = false;

  // The page keeps seeing the window.name it set, whatever travels there.
  var realName = Object.getOwnPropertyDescriptor(window, "name");
  var ownName = window.name, leaving = false;
  Object.defineProperty(window, "name", {
    get: function () { return ownName; },
    set: function (v) { ownName = "" + v; carry(); },
    configurable: true,
    enumerable: true
  });

  function record(k, v) {
    seq++;
    unsaved.set(k, [v, seq]);
    fresh.set(k, v);
    queue();
  }
  function queue() {
    if (queued) return;
    queued = true;
    Promise.resolve().then(flush);
  }
  function flush() {
    queued = false;
    if (opts.persist) {
      window.parent.postMessage({ scrim: "local-set", bridge: opts.bridge, gen: gen, seq: seq, clear: freshClear, ops: Array.from(fresh) }, "*");
    }
    fresh = new Map();
    freshClear = false;
    if (leaving) carry();
  }
  function carry() {
    realName.set.call(window, leaving && (unsaved.size || cleared)
      ? JSON.stringify({ scrimLocal: 1, name: ownName, gen: gen, seq: seq, cleared: cleared, ops: Array.from(unsaved) })
      : ownName);
  }

  log.forEach(function (l) {
    if (l.length === 2) {
      items.set(l[0], l[1]);
    } else if (l.length === 1) {
      items.delete(l[0]);
    } else {
      items.clear();
    }
  });
  items.forEach(function (v, k) { used += k.length + v.length; });
  log = null;

  var carried = null;
  try { carried = JSON.parse(ownName); } catch (e) { /* the page's own name */ }
  if (carried && carried.scrimLocal === 1) {
    window.name = carried.name;
    gen = carried.gen;
    seq = carried.seq;
    cleared = carried.cleared;
    if (cleared) wipe();
    carried.ops.forEach(function (op) {
      unsaved.set(op[0], op[1]);
      drop(op[0]);
      try {
        if (op[1][0] !== null) put(op[0], op[1][0]);
      } catch (e) { /* another tab filled it meanwhile */ }
    });
    // The shell already has these. Ask how far it got, in case it answered
    // while no page was there to hear.
    if (opts.persist) window.parent.postMessage({ scrim: "local-sync", bridge: opts.bridge, gen: gen }, "*");
  }
  carried = null;

  // Chromium hands window.name to the next page before this one's pagehide, so
  // it is set when the navigation starts, and again with each change after that.
  function leave() { leaving = true; carry(); }
  window.addEventListener("beforeunload", leave);
  window.addEventListener("pagehide", leave);
  window.addEventListener("pageshow", function (e) {
    if (e.persisted) { leaving = false; carry(); }
  });
  var warned = false;
  window.addEventListener("message", function (e) {
    if (e.source !== window.parent) return;
    var d = e.data;
    if (!d || d.scrim !== "local-saved" || d.gen !== gen) return;
    if (cleared <= d.seq) cleared = 0;
    unsaved.forEach(function (op, k) { if (op[1] <= d.seq) unsaved.delete(k); });
    if (leaving) carry();
    if (d.error && !warned) {
      warned = true;
      console.warn("scrim: localStorage changes were not saved: " + d.error);
    }
  });

  var api = Object.create(window.Storage ? Storage.prototype : Object.prototype);
  var methods = {
    getItem: function getItem(key) {
      var v = items.get("" + key);
      return v === undefined ? null : v;
    },
    setItem: function setItem(key, value) {
      if (arguments.length < 2) throw new TypeError("setItem needs a key and a value");
      key = "" + key;
      value = "" + value;
      if (items.get(key) === value) return;
      put(key, value);
      record(key, value);
    },
    removeItem: function removeItem(key) {
      key = "" + key;
      if (drop(key)) record(key, null);
    },
    clear: function clear() {
      if (!items.size) return;
      wipe();
      cleared = ++seq;
      unsaved.clear();
      fresh.clear();
      freshClear = true;
      queue();
    },
    key: function key(n) {
      var k = names()[n >>> 0];
      return k === undefined ? null : k;
    }
  };
  Object.keys(methods).forEach(function (name) {
    Object.defineProperty(api, name, { value: methods[name], configurable: true, writable: true });
  });
  Object.defineProperty(api, "length", { get: function () { return items.size; }, configurable: true });

  // localStorage.theme, "theme" in localStorage, Object.keys(localStorage) and
  // delete localStorage.theme work as they do on the real thing.
  var storage = new Proxy(Object.create(api), {
    get: function (t, p) {
      if (typeof p !== "string" || p in t) return t[p];
      return items.get(p);
    },
    set: function (t, p, v) {
      if (typeof p !== "string") return Reflect.set(t, p, v);
      methods.setItem(p, v);
      return true;
    },
    has: function (t, p) { return p in t || items.has(p); },
    deleteProperty: function (t, p) {
      if (typeof p !== "string") return Reflect.deleteProperty(t, p);
      methods.removeItem(p);
      return true;
    },
    defineProperty: function (t, p, d) {
      if (typeof p !== "string") return Reflect.defineProperty(t, p, d);
      methods.setItem(p, d.value);
      return true;
    },
    ownKeys: function (t) { return names().concat(Object.getOwnPropertySymbols(t)); },
    getOwnPropertyDescriptor: function (t, p) {
      if (typeof p !== "string") return Reflect.getOwnPropertyDescriptor(t, p);
      if (!items.has(p)) return undefined;
      return { value: items.get(p), writable: true, enumerable: true, configurable: true };
    }
  });
  Object.defineProperty(window, "localStorage", { get: function () { return storage; }, configurable: true, enumerable: true });
})
