(function () {
  // The Accounts-only collections and attachments bridge. The legacy storage
  // client runs just before this one in the same sandbox.
  var scrim = window.scrim;
  if (!scrim || !scrim.storage || window.parent === window) return;
  var BRIDGE = "__SCRIM_BRIDGE_NONCE__";
  var TIMEOUT_MS = 15000;
  var seq = 0;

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

  var dataPort;
  var dataPending = new Map();
  var watchers = { records: new Set(), uploads: new Set() };

  function dataChannel() {
    if (typeof MessageChannel === "undefined") {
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
      return scrim.capabilities().then(function (c) { return !!c["collections.shared"]; });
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

  function withSharedSubscription(handle) {
    return Object.freeze(Object.assign({}, handle, {
      subscribe: function (handler) { return subscribe("records", handler, "*"); }
    }));
  }

  var useStorage = scrim.use;
  scrim.storage = withSharedSubscription(scrim.storage);
  scrim.collections = collections;
  scrim.uploads = uploads;
  scrim.use = function (name) {
    if (name === "collections.shared") {
      return collections.available().then(function (available) {
        return available ? collections : fail("unavailable", "this capability is unavailable");
      });
    }
    if (name === "storage.shared") return useStorage(name).then(withSharedSubscription);
    return useStorage(name);
  };
})();
