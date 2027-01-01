(function () {
  // scrim.storage (#200): persistent key/value storage for a canvas framed by
  // a hub's shell. Injected at the top of <head> -- before any canvas script
  // runs -- into HTML served under /c/{id}/__raw/{token}/ on a hub only.
  //
  // The framed canvas runs on an opaque origin, so the browser's storage
  // throws and the canvas holds no credential. This client asks the shell (the
  // direct parent) to make each call on the viewer's behalf; the shell checks
  // the message came from its own frame, calls the hub for THIS canvas only,
  // and posts the result back. Nothing here can name another canvas.
  //
  //   scrim.storage.get(key, {scope})        -> value, or null when unset
  //   scrim.storage.set(key, value, {scope}) -> undefined
  //   scrim.storage.delete(key, {scope})     -> undefined
  //   scrim.storage.list({scope})            -> [{key, size}, ...]
  //
  // scope is "viewer" (default: private to the signed-in viewer) or "shared"
  // (one copy everyone who can view the canvas reads; writing it needs write
  // access). Values are anything JSON.stringify accepts. Failures reject with
  // an Error whose .code says why (login_required, viewer_unavailable,
  // forbidden, quota_exceeded, value_too_large, invalid_key, rate_limited,
  // unavailable, timeout, ...).
  if (window.scrim && window.scrim.storage) return;

  var TIMEOUT_MS = 15000;
  // Filled in by the hub per frame token; the shell answers only messages that
  // carry it (see storageBridgeNonce).
  var BRIDGE = "__SCRIM_BRIDGE_NONCE__";
  var pending = {};
  var seq = 0;
  var framed = window.parent !== window;

  function error(code, message) {
    var err = new Error(message);
    err.code = code;
    return err;
  }

  function fail(code, message) { return Promise.reject(error(code, message)); }

  function json(value) {
    var body;
    try { body = JSON.stringify(value); } catch (e) { /* handled below */ }
    if (body === undefined) throw error("invalid_value", "value is not JSON-serializable");
    return body;
  }

  if (framed) {
    window.addEventListener("message", function (e) {
      // Only the shell (the direct parent) answers storage calls.
      if (e.source !== window.parent) return;
      var d = e.data;
      if (!d || d.scrim !== "storage-result" || !pending[d.id]) return;
      var p = pending[d.id];
      delete pending[d.id];
      clearTimeout(p.timer);
      if (d.ok) {
        p.resolve(d.result);
      } else {
        var err = new Error((d.error && d.error.message) || "storage request failed");
        err.code = (d.error && d.error.code) || "error";
        p.reject(err);
      }
    });
  }

  function call(op, scope, key, value, expected) {
    if (!framed) return fail("unavailable", "scrim.storage needs the canvas to be opened through its scrim page");
    if (scope === undefined) scope = "viewer";
    if (scope !== "viewer" && scope !== "shared") return fail("invalid_scope", 'scope must be "viewer" or "shared"');
    if (op !== "list" && op !== "capabilities" && (typeof key !== "string" || key === "")) return fail("invalid_key", "key must be a non-empty string");
    var id = ++seq;
    return new Promise(function (resolve, reject) {
      var timer = setTimeout(function () {
        delete pending[id];
        var err = new Error("storage request timed out");
        err.code = "timeout";
        reject(err);
      }, TIMEOUT_MS);
      pending[id] = { resolve: resolve, reject: reject, timer: timer };
      // "*" because the shell's origin is not ours to name from an opaque
      // origin; the message carries only this request.
      window.parent.postMessage({ scrim: "storage", bridge: BRIDGE, id: id, op: op, scope: scope, key: key, value: value, expected: expected }, "*");
    });
  }

  // A handle binds one scope for its lifetime. The original scrim.storage
  // remains available with its per-call scope and return values.
  function storageFor(bound) {
    function scope(opts) { return bound || (opts && opts.scope); }
    return Object.freeze({
      get: function (key, opts) { return call("get", scope(opts), key); },
      read: function (key, opts) { return call("read", scope(opts), key); },
      set: function (key, value, opts) {
        var body;
        try { body = json(value); } catch (e) { return Promise.reject(e); }
        // Separate operations prevent an old shell from treating a guarded
        // request as an unconditional write during a rolling upgrade.
        var op = opts && "expectedVersion" in opts ? "replace" : "set";
        return call(op, scope(opts), key, body, opts && opts.expectedVersion).then(function () {});
      },
      delete: function (key, opts) {
        var op = opts && "expectedVersion" in opts ? "remove" : "delete";
        return call(op, scope(opts), key, undefined, opts && opts.expectedVersion).then(function () {});
      },
      list: function (opts) { return call("list", scope(opts)); },
      subscribe: function (handler) {
        if (bound === "viewer") throw error("unavailable", "subscriptions are for shared storage only");
        return subscribe("records", handler);
      }
    });
  }

  function capabilities() { return call("capabilities"); }

  var accounts = /*__SCRIM_ACCOUNTS__*/false;
  var dataPort;
  var dataPending = new Map();
  var watchers = { records: new Set(), uploads: new Set() };

  function dataChannel() {
    if (!accounts || !framed || typeof MessageChannel === "undefined") {
      throw error("unavailable", "shared canvas data requires a Scrim Accounts hub");
    }
    if (dataPort) return dataPort;
    var channel = new MessageChannel();
    dataPort = channel.port1;
    dataPort.onmessage = function (event) {
      var d = event.data;
      if (d.change === "records" || d.change === "uploads") {
        var set = watchers[d.change];
        set.forEach(function (sub) {
          if (!d.collection || d.collection === sub.collection) {
            queueMicrotask(function () { if (set.has(sub)) sub.handler(); });
          }
        });
        return;
      }
      var p = dataPending.get(d.id);
      if (!p) return;
      if (d.waiting) {
        clearTimeout(p.timer); // the shell is waiting for the person, not the hub
      } else if (d.loaded !== undefined) {
        if (p.progress) p.progress({ loaded: d.loaded, total: d.total });
      } else if (d.error) {
        p.finish(error(d.error.code, d.error.message));
      } else {
        p.finish(null, d.result);
      }
    };
    window.parent.postMessage({ scrim: "canvas-data-connect", bridge: BRIDGE }, "*", [channel.port2]);
    ["records", "uploads"].forEach(function (kind) {
      if (watchers[kind].size) dataPort.postMessage({ op: "watch", kind: kind, enabled: true });
    });
    return dataPort;
  }

  window.addEventListener("pagehide", function () {
    if (!dataPort) return;
    dataPort.postMessage({ op: "disconnect" });
    dataPort.close();
    dataPort = null;
    dataPending.forEach(function (p) { p.finish(error("aborted", "canvas page closed")); });
  });
  window.addEventListener("pageshow", function (event) {
    if (event.persisted && (watchers.records.size || watchers.uploads.size)) dataChannel();
  });

  function subscribe(kind, handler, collection) {
    if (typeof handler !== "function") throw new TypeError("subscription handler must be a function");
    var port = dataChannel(), set = watchers[kind], sub = { handler: handler, collection: collection };
    if (!set.size) port.postMessage({ op: "watch", kind: kind, enabled: true });
    set.add(sub);
    return function () {
      if (set.delete(sub) && !set.size && dataPort) dataPort.postMessage({ op: "watch", kind: kind, enabled: false });
    };
  }

  function data(op, args, opts) {
    var port;
    try { port = dataChannel(); } catch (err) { return Promise.reject(err); }
    var signal = opts?.signal, progress = opts?.onProgress;
    if (signal != null && !(signal instanceof AbortSignal)) return fail("invalid_signal", "signal must be an AbortSignal");
    if (progress != null && typeof progress !== "function") return fail("invalid_handler", "onProgress must be a function");
    if (signal?.aborted) return fail("aborted", "file action canceled");
    var id = ++seq;
    return new Promise(function (resolve, reject) {
      function abort() {
        port.postMessage({ op: "cancel", id: id });
        finish(error("aborted", "file action canceled"));
      }
      function finish(err, result) {
        dataPending.delete(id);
        clearTimeout(timer);
        if (signal) signal.removeEventListener("abort", abort);
        if (err) reject(err);
        else resolve(result);
      }
      var timer = setTimeout(function () { finish(error("timeout", "canvas data request timed out")); }, TIMEOUT_MS);
      dataPending.set(id, { finish: finish, timer: timer, progress: progress });
      if (signal) signal.addEventListener("abort", abort, { once: true });
      try { port.postMessage(Object.assign({ op: op, id: id }, args)); } catch (err) { finish(err); }
    });
  }

  var collections = Object.freeze({
    available: function () {
      return accounts && framed ? capabilities().then(function (c) { return !!c["collections.shared"]; }) : Promise.resolve(false);
    },
    list: function (collection, opts) {
      return data("record-list", { collection: collection, after: opts?.after, limit: opts?.limit, prefix: opts?.prefix });
    },
    read: function (collection, key) { return data("record-read", { collection: collection, key: key }); },
    set: function (collection, key, value, opts) {
      var body;
      try { body = json(value); } catch (e) { return Promise.reject(e); }
      return data("record-set", { collection: collection, key: key, value: body,
        guarded: !!opts && "expectedVersion" in opts, expected: opts && opts.expectedVersion });
    },
    delete: function (collection, key, opts) {
      return data("record-delete", { collection: collection, key: key,
        guarded: !!opts && "expectedVersion" in opts, expected: opts && opts.expectedVersion });
    },
    configure: function (collection, opts) {
      return data("record-policy", { collection: collection, contributors: opts && opts.contributors });
    },
    // The stream carries invalidations, not records. Refresh only the
    // collection or view the author subscribed to; no document reload.
    subscribe: function (collection, handler) {
      if (typeof collection !== "string" || !/^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$/.test(collection)) {
        throw error("invalid_collection", "invalid collection name");
      }
      return subscribe("records", handler, collection);
    }
  });

  function uploadsList() { return data("upload-list"); }
  var uploads = Object.freeze({
    available: function () {
      return uploadsList().then(function () { return true; }, function (err) {
        if (["forbidden", "login_required", "not_found", "unavailable", "capability_disabled"].indexOf(err.code) >= 0) return false;
        throw err;
      });
    },
    list: uploadsList,
    open: function (file) { return data("upload-open", { file: file }); },
    remove: function (file) { return data("upload-remove", { file: file }); },
    configure: function (opts) { return data("upload-policy", { contributors: opts && opts.contributors }); },
    subscribe: function (handler) { return subscribe("uploads", handler); },
    // A chooser in the trusted shell, followed by explicit confirmation.
    // onProgress({loaded,total}) measures transfer, not scanning or publication.
    upload: function (opts) { return data("upload-pick", undefined, opts); }
  });

  window.scrim = window.scrim || {};
  window.scrim.storage = storageFor();
  window.scrim.collections = collections;
  window.scrim.uploads = uploads;
  window.scrim.capabilities = capabilities;
  window.scrim.use = function (name) {
    if (name !== "storage.viewer" && name !== "storage.shared" && name !== "collections.shared") return fail("unavailable", "unknown canvas capability");
    return capabilities().then(function (available) {
      if (!available[name]) return fail("unavailable", "this capability is unavailable");
      return name === "collections.shared" ? collections : storageFor(name.slice("storage.".length));
    });
  };
})();
