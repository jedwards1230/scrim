(function () {
  // scrim.connections: requests to a service the hub's operator has connected to
  // this canvas, for the canvas's signed-in owner only. Injected like
  // frame-storage.js, on a hub started with a connections file.
  //
  // The canvas holds no credential and never learns where the service is: the
  // shell sends each request to the hub, which decides whether to forward it.
  //
  //   scrim.connections.list()  -> [name, ...]
  //   scrim.connections.request(name, {method, path, query, body, etag})
  //                             -> {status, contentType, etag, retryAfter, body}
  //
  // method is "GET" (default) or "POST"; path starts with "/"; query is an object
  // of strings, numbers and booleans; body is anything JSON.stringify accepts,
  // on POST; etag is sent as If-None-Match, on GET. In the result, body is the
  // parsed JSON for application/json, an ArrayBuffer for anything else, and null
  // when there is none; retryAfter is in seconds; missing values are null.
  //
  // Any status the service answers with resolves, 404 and 409 included. Only a
  // request it never answered rejects, with an Error whose .code says why
  // (login_required, owner_only, connection_not_found, request_not_allowed,
  // busy, rate_limited, connection_error, connection_timeout, ...).
  if (window.scrim && window.scrim.connections) return;

  // Longer than the hub lets any connection take.
  var TIMEOUT_MS = 150000;
  var BRIDGE = "__SCRIM_BRIDGE_NONCE__";

  function failure(code, message) {
    var err = new Error(message);
    err.code = code;
    return err;
  }

  // The answer comes back on a port of this document's own. The frame's window
  // outlives the page in it, so an answer posted to the window could reach
  // whatever page the viewer had opened in the frame meanwhile.
  function call(msg) {
    if (window.parent === window) {
      return Promise.reject(failure("unavailable", "scrim.connections needs the canvas to be opened through its scrim page"));
    }
    return new Promise(function (resolve, reject) {
      var channel = new MessageChannel();
      var timer = setTimeout(function () {
        channel.port1.close();
        reject(failure("timeout", "connection request timed out"));
      }, TIMEOUT_MS);
      channel.port1.onmessage = function (e) {
        clearTimeout(timer);
        channel.port1.close();
        if (e.data.ok) resolve(e.data.result);
        else reject(failure(e.data.error.code, e.data.error.message));
      };
      msg.scrim = "connections";
      msg.bridge = BRIDGE;
      window.parent.postMessage(msg, "*", [channel.port2]);
    });
  }

  function request(name, opts) {
    opts = opts || {};
    var msg = { op: "request", name: name, method: opts.method || "GET", path: opts.path, query: [], etag: opts.etag };
    var query = opts.query || {};
    var keys = Object.keys(query);
    for (var i = 0; i < keys.length; i++) {
      var value = query[keys[i]];
      if (value === undefined || value === null) continue;
      if (["string", "number", "boolean"].indexOf(typeof value) < 0) {
        return Promise.reject(failure("invalid_query", "query values must be strings, numbers or booleans"));
      }
      msg.query.push([keys[i], String(value)]);
    }
    if (opts.body !== undefined) {
      try {
        msg.body = JSON.stringify(opts.body);
      } catch (e) {
        msg.body = undefined;
      }
      if (msg.body === undefined) return Promise.reject(failure("invalid_body", "body is not JSON-serializable"));
    }
    return call(msg).then(function (result) {
      if (result.body === null || result.contentType !== "application/json") return result;
      try {
        result.body = JSON.parse(new TextDecoder().decode(result.body));
      } catch (e) {
        throw failure("connection_error", "the connected service answered with malformed JSON");
      }
      return result;
    });
  }

  window.scrim = window.scrim || {};
  window.scrim.connections = Object.freeze({
    list: function () {
      return call({ op: "list" });
    },
    request: request
  });
})();
