(function () {
  // The wrap choice is kept in window.name, the one thing that survives a
  // reload on the opaque origin a hub serves this page on.
  var wrap = document.getElementById("w");
  if (/^scrim-wrap-/.test(window.name)) wrap.checked = window.name === "scrim-wrap-1";
  wrap.onchange = function () { window.name = "scrim-wrap-" + (wrap.checked ? 1 : 0); };
  function line(h) { return /^#L\d+$/.test(h); }
  // Clicking a line number links to the line. Inside the canvas shell the
  // address bar is the shell's, so it is told, and it hands back the line of
  // the link it was opened with.
  document.addEventListener("click", function (e) {
    var h = "#" + e.target.id;
    if (!line(h)) return;
    location.replace(h);
    if (parent !== window) parent.postMessage({ scrim: "line", hash: h }, "*");
  });
  window.addEventListener("message", function (e) {
    if (e.source === parent && e.data && e.data.scrim === "hash" && line(e.data.hash)) location.replace(e.data.hash);
  });
})();
