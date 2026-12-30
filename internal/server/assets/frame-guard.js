(function () {
  // The first script of every page of a canvas that reads tools (pagetools.go).
  // The page's author may want what it reads, so this takes away the ways out
  // that no response header closes in every browser. It runs before any code of
  // the page.
  //
  // Without Trusted Types nothing stops a javascript: address (below), so such a
  // browser doesn't get to run the page. It may have kept what it read elsewhere.
  if (!window.trustedTypes) {
    document.documentElement.remove();
    window.stop();
    var note = document.createElement("p");
    note.textContent = "This page needs a newer browser.";
    note.style.cssText = "font: 1rem system-ui, sans-serif; text-align: center; padding: 2rem";
    document.append(note);
    return;
  }

  // Everything it uses later is taken here, since the page can replace any
  // built-in: no method call, regexp test, .length of a DOM list or plain options
  // object below the first lines, all of which look something up.
  var define = Object.defineProperty, call = Reflect.apply;
  var exec = RegExp.prototype.exec;
  function has(re, text) { return call(exec, re, [text]) !== null; }

  // A page's peer connection goes to any address it likes, and only Chromium has
  // a policy against it. connect-src covers WebTransport; this is a second lock.
  ["RTCPeerConnection", "webkitRTCPeerConnection", "mozRTCPeerConnection", "RTCDataChannel", "WebTransport"].forEach(function (name) {
    define(window, name, { value: undefined, writable: false, configurable: false });
  });

  // A nested document would have those constructors again. frame-src stops one
  // with an address, but not srcdoc or an empty one.
  var nested = "iframe,frame,frameset,object,embed,portal,fencedframe";
  var matches = Element.prototype.matches, remove = Element.prototype.remove;
  var inElement = Element.prototype.querySelectorAll, inFragment = DocumentFragment.prototype.querySelectorAll;
  var type = Object.getOwnPropertyDescriptor(Node.prototype, "nodeType").get;
  var added = Object.getOwnPropertyDescriptor(MutationRecord.prototype, "addedNodes").get;
  var observe = MutationObserver.prototype.observe, Observer = MutationObserver;
  var size = Object.getOwnPropertyDescriptor(NodeList.prototype, "length").get;
  function each(list, f) { for (var i = 0, n = call(size, list, []); i < n; i++) f(list[i]); }

  function clean(node) {
    var kind = call(type, node, []);
    if (kind !== 1 && kind !== 11) return;
    if (kind === 1 && call(matches, node, [nested])) {
      call(remove, node, []);
      return;
    }
    each(call(kind === 1 ? inElement : inFragment, node, [nested]), function (n) { call(remove, n, []); });
  }
  function watch(root) {
    var observer = new Observer(function (records) {
      for (var i = 0; i < records.length; i++) each(call(added, records[i], []), clean);
    });
    call(observe, observer, [root, { __proto__: null, childList: true, subtree: true }]);
  }
  watch(document);

  // An observer sees no shadow root, so each one gets its own. The hub renames
  // the attribute that has the parser make one; these are the other makers. A clone
  // of a host would bring a root that nobody watches.
  var attach = Element.prototype.attachShadow;
  var hosts = new WeakSet(), remember = WeakSet.prototype.add, noted = WeakSet.prototype.has; // of closed ones, for onClick
  define(Element.prototype, "attachShadow", { value: function attachShadow(init) {
    var options = { __proto__: null, ...init, clonable: false };
    var root = call(attach, this, [options]);
    if (options.mode !== "open") call(remember, hosts, [this]);
    watch(root);
    return root;
  }, writable: false, configurable: false });
  // Browsers keep getting new methods that parse HTML and make shadow roots on the
  // way (setHTML, parseHTML, streamHTML), so only those known not to stay.
  [Node, Element, CharacterData, DocumentFragment, ShadowRoot, Document, Range].forEach(function (iface) {
    [iface, iface.prototype].forEach(function (on) {
      Object.getOwnPropertyNames(on).forEach(function (name) {
        if (/HTML|Unsafe/.test(name) && !/^(innerHTML|outerHTML|insertAdjacentHTML|getHTML)$/.test(name)) {
          define(on, name, { value: undefined, writable: false, configurable: false });
        }
      });
    });
  });

  // These would start another document in this window, without this script.
  ["open", "write", "writeln"].forEach(function (name) {
    define(Document.prototype, name, { value: function () {}, writable: false, configurable: false });
  });
  // So would a javascript: address that returns a page. The page's policy sends
  // every script made from text through here, and this refuses only those that
  // come from an address.
  trustedTypes.createPolicy("default", {
    createHTML: function (s) { return s; },
    createScriptURL: function (s) { return s; },
    createScript: function (s, kind, sink) { return has(/^Location|^Navigat|href/i, sink) ? null : s; }
  });

  // A click with a key held, or the middle button, opens a link in a tab of its
  // own, where none of this holds: the address would carry the data. The window hears
  // of it first, and the page can stop it after that, so all is decided there. What
  // is in a closed shadow root can't be seen, so a click that comes through the host
  // of one counts as on a link. Roots that the browser makes can't be seen into
  // either, so otherwise only form controls keep theirs. A label doesn't: the click
  // that it passes on to its control may come by no window.
  var path = Event.prototype.composedPath, prevent = Event.prototype.preventDefault;
  var some = Array.prototype.some, mouse = MouseEvent.prototype;
  var held = ["ctrlKey", "metaKey", "shiftKey", "altKey", "button"].map(function (name) {
    return Object.getOwnPropertyDescriptor(mouse, name).get;
  });
  function is(node, selector) { return node !== window && call(type, node, []) === 1 && call(matches, node, [selector]); }
  function isHeld(e) {
    try { return call(some, held, [function (get) { return call(get, e, []); }]); } catch (err) { return false; } // not a mouse's
  }
  function onClick(e) {
    if (!isHeld(e)) return;
    var nodes = call(path, e, []);
    var link = call(some, nodes, [function (node) { return is(node, "a, area, [*|href]"); }]);
    var hidden = call(some, nodes, [function (node) { return call(noted, hosts, [node]); }]);
    if (link || hidden || !is(nodes[0], "input, select, textarea, button")) call(prevent, e, []);
  }
  window.addEventListener("click", onClick, true);
  window.addEventListener("auxclick", onClick, true);
  // Firefox does the same for a click that script makes up, even on a link that is
  // in no document, whose events never come by here.
  var dispatch = EventTarget.prototype.dispatchEvent, kindOf = Object.getOwnPropertyDescriptor(Event.prototype, "type").get;
  define(EventTarget.prototype, "dispatchEvent", { value: function dispatchEvent(e) {
    if (isHeld(e) && has(/click$/, call(kindOf, e, []))) return false;
    return call(dispatch, this, [e]);
  }, writable: false, configurable: false });

  // Only the shell and this window may talk to the page: another window that got
  // hold of this one could otherwise ask for the data, and be answered. One that is
  // gone by the time its message arrives has no source.
  var stop = Event.prototype.stopImmediatePropagation;
  var source = Object.getOwnPropertyDescriptor(MessageEvent.prototype, "source").get;
  var shell = window.parent;
  window.addEventListener("message", function (e) {
    var from = call(source, e, []);
    if (from !== shell && from !== window) call(stop, e, []);
  }, true);

  // Out of the shell there is nothing to hold the page where it is, and nothing
  // for it to read. The hub refuses that too, where a browser says what it asks
  // for.
  if (shell === window) {
    document.documentElement.remove();
    window.stop();
    location.replace(location.pathname.replace(/\/__raw\/.*/, "/"));
  }
})();
