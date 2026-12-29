(function ([page, version]) {
  // The shell owns the composer and the write. This helper has no access to
  // either: it only reports a structural location after an explicit pick.
  if (parent === window) return;
  var request, outline, marked, hovered, tap, tapClickTarget, tapClickTimer;
  var selectorPattern = /^body( > [a-z][a-z0-9-]{0,47}:nth-of-type\([1-9][0-9]{0,4}\)){1,24}$/;

  function locate(node) {
    if (!(node instanceof Element) || !document.body.contains(node)) return "";
    var parts = [];
    for (; node !== document.body; node = node.parentElement) {
      var tag = node.localName;
      if (parts.length === 24 || !/^[a-z][a-z0-9-]{0,47}$/.test(tag)) return "";
      var index = 1;
      for (var p = node.previousElementSibling; p; p = p.previousElementSibling) {
        if (p.localName === tag && p.namespaceURI === node.namespaceURI) index++;
      }
      parts.push(tag + ":nth-of-type(" + index + ")");
    }
    var selector = ["body"].concat(parts.reverse()).join(" > ");
    return parts.length && selector.length <= 1536 && selectorPattern.test(selector) ? selector : "";
  }

  // The nearest element an anchor can name: an SVG foreignObject or a very
  // deep page has elements it can't, and their container is still useful.
  // Hover outlines the same element a click would pick.
  function pickable(node) {
    while (node instanceof Element && node !== document.body) {
      if (locate(node)) return node;
      node = node.parentElement;
    }
    return null;
  }

  function draw() {
    if (!marked || !marked.isConnected) {
      if (outline) outline.hidden = true;
      return;
    }
    var rect = marked.getBoundingClientRect();
    if (!outline) {
      outline = document.createElement("div");
      outline.setAttribute("aria-hidden", "true");
      outline.setAttribute("data-scrim-element-outline", "");
      outline.style.cssText = "position:fixed;z-index:2147483647;pointer-events:none;box-sizing:border-box;" +
        "outline:2px solid #6366f1;border-radius:3px;box-shadow:0 0 0 3px #fff;background:#6366f126;";
      document.documentElement.append(outline);
    }
    outline.hidden = !rect.width || !rect.height;
    Object.assign(outline.style, { left: rect.left + "px", top: rect.top + "px", width: rect.width + "px", height: rect.height + "px" });
  }

  function hover(e) {
    if (e.target === hovered) return;
    hovered = e.target;
    marked = pickable(hovered);
    draw();
  }
  function swallow(e) {
    e.preventDefault();
    e.stopImmediatePropagation();
  }
  function pick(e) {
    if (!e.isTrusted) return;
    swallow(e);
    var element = pickable(e.target);
    if (element) finish("picked", { page: page, selector: locate(element) });
    else send("unpickable");
  }
  function clearTapClick() {
    clearTimeout(tapClickTimer);
    tapClickTarget = null;
    if (!request || request.action !== "pick") {
      window.removeEventListener("click", click, true);
      window.removeEventListener("pointerdown", pointerDown, true);
    }
  }
  function pointerDown(e) {
    // A new gesture is not the previous tap's compatibility click.
    if (e.isTrusted && tapClickTarget) clearTapClick();
    if (request && request.action === "pick") swallow(e);
  }
  function click(e) {
    if (!e.isTrusted) return;
    if (tapClickTarget && e.detail && (e.target === tapClickTarget || e.target.contains(tapClickTarget))) {
      swallow(e);
      clearTapClick();
    } else if (request && request.action === "pick") {
      pick(e);
    }
  }
  // WebKit may deliver touch events without a click on non-interactive HTML.
  // Pick on touchend, not touchstart: scrolling and pinching are not picks.
  function touchStart(e) {
    tap = e.isTrusted && e.touches.length === 1 ? e.touches[0] : null;
  }
  function sameTap(touch) {
    return tap && touch.identifier === tap.identifier &&
      Math.hypot(touch.clientX - tap.clientX, touch.clientY - tap.clientY) <= 10;
  }
  function touchMove(e) {
    if (e.isTrusted && tap && !sameTap(e.touches[0])) tap = null;
  }
  function touchEnd(e) {
    if (!e.isTrusted) return;
    var picked = e.touches.length === 0 && sameTap(e.changedTouches[0]);
    tap = null;
    // Cancel the default click and also catch a late compatibility click
    // if the browser sends one anyway, even after pick() stops inspection.
    tapClickTarget = e.target;
    clearTimeout(tapClickTimer);
    tapClickTimer = setTimeout(clearTapClick, 500);
    if (picked) pick(e);
    else swallow(e);
  }
  function key(e) {
    if (!e.isTrusted || e.isComposing) return;
    if (e.key === "Escape") {
      swallow(e);
      finish("cancelled");
    } else if (e.key === "Enter" && request.action === "pick") {
      pick(e);
    }
  }

  function send(result, anchor) {
    parent.postMessage({ scrim: "element-review", id: request.id, result: result, anchor: anchor, version: version }, "*");
  }
  function finish(result, anchor) {
    send(result, anchor);
    stop();
  }
  var pickEvents = { pointermove: hover, pointerup: swallow,
    auxclick: swallow, contextmenu: swallow, focusin: hover,
    touchstart: touchStart, touchmove: touchMove, touchend: touchEnd,
    touchcancel: function () { tap = null; } };
  function stop() {
    if (!request) return;
    if (request.action === "pick") {
      Object.keys(pickEvents).forEach(function (type) { window.removeEventListener(type, pickEvents[type], true); });
    }
    window.removeEventListener("keydown", key, true);
    window.removeEventListener("scroll", draw, true);
    window.removeEventListener("resize", draw);
    if (outline) outline.remove();
    outline = marked = hovered = request = tap = null;
    if (!tapClickTarget) clearTapClick();
  }

  window.addEventListener("message", function (e) {
    var d = e.data;
    if (e.source !== parent || !d || d.scrim !== "element-review") return;
    if (d.action === "stop") {
      if (request && request.id === d.id) stop();
      return;
    }
    if (d.action !== "pick" && d.action !== "show") return;
    stop();
    request = d;
    if (d.version !== version) return finish("stale");
    if (d.action === "show") {
      if (!d.anchor || d.anchor.page !== page) return finish("wrong-page");
      var selector = d.anchor.selector;
      if (typeof selector !== "string" || selector.length > 1536 || !selectorPattern.test(selector)) return finish("missing");
      marked = document.querySelector(selector);
      if (!marked || !marked.getClientRects().length) return finish("missing");
      marked.scrollIntoView({ block: "center", inline: "nearest", behavior: "instant" });
      draw();
      send("shown");
    } else {
      Object.keys(pickEvents).forEach(function (type) {
        window.addEventListener(type, pickEvents[type], type === "touchend" ? { capture: true, passive: false } : true);
      });
      window.addEventListener("click", click, true);
      window.addEventListener("pointerdown", pointerDown, true);
      send("picking");
    }
    window.addEventListener("keydown", key, true);
    window.addEventListener("scroll", draw, true);
    window.addEventListener("resize", draw);
  });
})(__SCRIM_REVIEW_CONTEXT__);
