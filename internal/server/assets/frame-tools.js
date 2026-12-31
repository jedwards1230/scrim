(function () {
  // scrim.use("tools"): reading from the tool servers this canvas's scrim.json
  // lists, as whoever is looking at it. Injected after the storage client, only
  // into pages of a canvas that lists tools. The page asks, the shell calls the
  // hub with the viewer's session, and only the result comes back.
  //
  //   const tools = await scrim.use("tools")
  //   tools.onStatus(server, fn)          -> a function that stops it
  //   await tools.call(server, tool, {})  -> what the tool answered
  //   await tools.save(name, data)        -> whether the viewer pressed Save
  //
  // A failed call rejects with an Error whose .code says why.
  if (!window.scrim || !scrim.use || window.parent === window) return;

  var BRIDGE = "__SCRIM_BRIDGE_NONCE__";
  var shell = window.parent;
  var doc = Math.random().toString(36).slice(2);
  var pending = {}, seq = 0;
  var statuses = null, listeners = [], opened = null;

  function failure(e) {
    var err = new Error((e && e.message) || "the call failed");
    err.code = (e && e.code) || "error";
    return err;
  }
  function send(message) {
    message.scrim = "tools";
    message.bridge = BRIDGE;
    message.doc = doc;
    shell.postMessage(message, "*");
  }

  window.addEventListener("message", function (e) {
    if (e.source !== shell) return;
    var d = e.data;
    if (!d || d.doc !== doc) return;
    if (d.scrim === "tools-status") {
      statuses = d.statuses;
      listeners.slice().forEach(function (l) {
        if (l.last !== statusOf(l.server)) tell(l);
      });
    } else if (d.scrim === "tools-result" && pending[d.id]) {
      var p = pending[d.id];
      delete pending[d.id];
      if (!d.ok) return p.reject(failure(d.error));
      try { p.resolve(JSON.parse(d.result)); } catch (err) { p.reject(failure()); }
    }
  });

  // "*" is what holds for every server when nothing works at all.
  function statusOf(server) {
    return Object.hasOwn(statuses, server) ? statuses[server] : statuses["*"] || "no_access";
  }
  function tell(l) {
    l.last = statusOf(l.server);
    try { l.fn(l.last); } catch (err) { setTimeout(function () { throw err; }); }
  }

  var tools = Object.freeze({
    onStatus: function (server, fn) {
      var l = { server: String(server), fn: fn };
      listeners.push(l);
      Promise.resolve().then(function () { if (listeners.indexOf(l) >= 0) tell(l); });
      return function () { listeners = listeners.filter(function (x) { return x !== l; }); };
    },
    call: function (server, tool, args) {
      return new Promise(function (resolve, reject) {
        var id = ++seq, body = JSON.stringify(args === undefined ? {} : args);
        pending[id] = { resolve: resolve, reject: reject };
        send({ op: "call", id: id, server: String(server), tool: String(tool), args: body });
      });
    },
    // The page can't download anything by itself. The shell shows the viewer the
    // name and size, and saves the file if they say so. It is offered at once, while
    // their click still counts, and data may be a promise of what takes longer.
    save: function (name, data) {
      return new Promise(function (resolve, reject) {
        var id = ++seq;
        pending[id] = { resolve: resolve, reject: reject };
        send({ op: "offer", id: id, name: String(name) });
        Promise.resolve(data).then(function (d) {
          if (!pending[id]) return;
          var file = d;
          try {
            if (typeof d === "string" || d instanceof ArrayBuffer || ArrayBuffer.isView(d)) file = new Blob([d]);
          } catch (err) { /* shared memory, which no Blob takes */ }
          if (!(file instanceof Blob)) throw failure({ code: "invalid_request", message: "a file is a Blob, bytes or text" });
          send({ op: "save", id: id, file: file });
        }).catch(function (err) {
          if (!pending[id]) return;
          delete pending[id];
          send({ op: "withdraw", id: id });
          reject(err);
        });
      });
    }
  });

  function open() {
    if (!opened) opened = new Promise(function (resolve, reject) {
      var id = ++seq;
      pending[id] = { resolve: function () { resolve(tools); }, reject: reject };
      send({ op: "open", id: id });
    });
    return opened;
  }

  var use = scrim.use;
  scrim.use = function (name) { return name === "tools" ? open() : use(name); };
})();
