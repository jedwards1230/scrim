(function () {
  // Injected into a canvas served inside the shell's sandboxed iframe
  // (/c/{id}/__raw/{token}/...). The frame runs on an opaque origin, so it
  // cannot open an EventSource back to the hub; the shell holds that
  // connection and asks the frame to reload by postMessage instead.
  if (window.parent === window) return;
  window.addEventListener("message", function (e) {
    // Only the shell (the direct parent) may ask for a reload.
    if (e.source !== window.parent) return;
    var d = e.data;
    if (d && d.scrim === "reload") location.reload();
  });
  // Tell the shell this document loaded. The shell treats a reload that is
  // never followed by "ready" as a frame that failed to load (an expired
  // frame token after a restart, say) and reloads itself to recover.
  try {
    window.parent.postMessage({ scrim: "ready" }, "*");
  } catch (e) {
    // Nothing to do: the shell's timeout handles a silent frame.
  }
})();
