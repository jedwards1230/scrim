(function () {
  // Only on a hub that measures how long people are active (telemetry.go). The
  // shell can't see somebody scroll or point in here, so it is told that they
  // did: once a second at most, and never what or where.
  if (window.parent === window) return;
  var next = 0;
  ["pointermove", "wheel", "touchmove", "keydown"].forEach(function (type) {
    window.addEventListener(type, function (e) {
      if (!e.isTrusted || e.timeStamp < next) return;
      next = e.timeStamp + 1000;
      window.parent.postMessage({ scrim: "active" }, "*");
    }, { capture: true, passive: true });
  });
})();
