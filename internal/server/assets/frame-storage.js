(function () {
  // scrim.storage (#200): persistent key/value storage for a canvas framed by
  // a hub's shell. Injected at the top of <head> -- before any canvas script
  // runs -- into HTML served under /c/{id}/__raw/{token}/ on a hub only.
  //
  // The framed canvas runs on an opaque origin, so localStorage and friends
  // throw and the canvas holds no credential. This client asks the shell (the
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

  function fail(code, message) {
    var err = new Error(message);
    err.code = code;
    return Promise.reject(err);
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
        try {
          body = JSON.stringify(value);
        } catch (e) {
          return fail("invalid_value", "value is not JSON-serializable");
        }
        if (body === undefined) return fail("invalid_value", "value is not JSON-serializable");
        // Separate operations prevent an old shell from treating a guarded
        // request as an unconditional write during a rolling upgrade.
        var op = opts && "expectedVersion" in opts ? "replace" : "set";
        return call(op, scope(opts), key, body, opts && opts.expectedVersion).then(function () {});
      },
      delete: function (key, opts) {
        var op = opts && "expectedVersion" in opts ? "remove" : "delete";
        return call(op, scope(opts), key, undefined, opts && opts.expectedVersion).then(function () {});
      },
      list: function (opts) { return call("list", scope(opts)); }
    });
  }

  function capabilities() { return call("capabilities"); }

  window.scrim = window.scrim || {};
  window.scrim.storage = storageFor();
  window.scrim.capabilities = capabilities;
  window.scrim.use = function (name) {
    if (name !== "storage.viewer" && name !== "storage.shared") return fail("unavailable", "unknown canvas capability");
    return capabilities().then(function (available) {
      if (!available[name]) return fail("unavailable", "this capability is unavailable");
      return storageFor(name.slice("storage.".length));
    });
  };
})();
